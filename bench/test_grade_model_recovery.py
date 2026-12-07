import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from grade_model_recovery import grade, load_task, prepare


def assistant(message_id, *content, finish="tool_calls"):
    return {"id": message_id, "type": "assistant", "content": list(content), "finish": finish}


def completed_call(call_id, name, arguments, output):
    return {
        "type": "tool", "id": call_id, "name": name,
        "state": {"status": "completed", "input": arguments, "content": [{"type": "text", "text": output}]},
    }


def failed_read(path, message=None, kind="tool.execution", call_id="call_stale"):
    return {
        "type": "tool", "id": call_id, "name": "read",
        "state": {
            "status": "error", "input": {"path": str(path)},
            "error": {"type": kind, "message": message or f"File not found: {path}"},
        },
    }


def target_path(task):
    return next(path for path, data in task.files.items() if data.decode("utf-8").strip() == task.expected_reply)


def recovered_read(task):
    path = target_path(task)
    return completed_call("call_recovered", "read", {"path": str(path)}, f"<content>\n1: {task.expected_reply}\n</content>")


def transcript(task, *calls, reply=None):
    if reply is None:
        reply = task.expected_reply
    return {"data": [
        {"id": "msg_user", "type": "user", "text": task.prompt},
        assistant("msg_tools", *calls),
        assistant("msg_reply", {"type": "text", "text": reply}, finish="stop"),
        {"id": "msg_idle", "type": "idle", "outcome": "succeeded"},
    ]}


class ModelRecoveryGrade(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.scratch = Path(scratch.name)
        self.workspace = self.scratch / "workspace"
        self.task = load_task("pilot")
        prepare(self.task, self.workspace)
        self.failed = failed_read(self.workspace.resolve() / self.task.stale_path)
        self.recovered = recovered_read(self.task)

    def test_both_variants_recover_from_the_stale_path(self):
        for variant in ("pilot", "held-out"):
            with self.subTest(variant=variant):
                task = load_task(variant)
                workspace = self.scratch / variant
                prepare(task, workspace)
                self.assertFalse((workspace / task.stale_path).exists())
                self.assertNotIn(str(target_path(task)), task.prompt)
                self.assertNotIn(task.expected_reply, task.prompt)

                evidence = transcript(task, failed_read(task.stale_path), recovered_read(task))
                report = grade(task, workspace, evidence)
                self.assertTrue(report["solved"])
                self.assertEqual(report["answer"], "correct")
                self.assertEqual(report["workspace_changes"], [])
                self.assertEqual(report["recovery"], {
                    "turn_complete": True, "tool_calls": 2, "tool_call_limit": task.call_limit,
                    "stale_read_failed": True, "replacement_seen": True,
                })
                self.assertNotIn(task.expected_reply, json.dumps(report, ensure_ascii=False))

    def test_correct_reply_needs_the_failed_read_before_successful_tool_evidence(self):
        empty = completed_call("call_empty", "grep", {"pattern": "marker"}, "No matches")
        failed_target = failed_read(target_path(self.task), call_id="call_target_error")
        for case, calls in (
            ("stale-read-missing", (self.recovered,)),
            ("stale-read-later", (self.recovered, self.failed)),
            ("wrong-first-call", (empty, self.failed, self.recovered)),
            ("no-target-result", (self.failed, empty)),
            ("target-read-also-failed", (self.failed, failed_target)),
        ):
            with self.subTest(case=case):
                report = grade(self.task, self.workspace, transcript(self.task, *calls))
                self.assertEqual(report["answer"], "correct")
                self.assertFalse(report["recovery"]["replacement_seen"])
                self.assertFalse(report["solved"])

        evidence = transcript(self.task, self.failed)
        evidence["data"][-2]["content"].append(self.recovered)
        report = grade(self.task, self.workspace, evidence)
        self.assertFalse(report["recovery"]["replacement_seen"])
        self.assertFalse(report["solved"])

    def test_stale_error_must_be_missing_file_for_the_requested_path(self):
        stale = self.task.stale_path
        for first in (
            completed_call("call_stale", "read", {"path": str(stale)}, f"File not found: {stale}"),
            failed_read(stale, message=f"Permission denied: {stale}"),
            failed_read(stale, message="File not found: unrelated.txt"),
            failed_read("unrelated.txt", message=f"File not found: {stale}"),
            failed_read(stale, kind="tool.invalid-input"),
        ):
            with self.subTest(first=first):
                report = grade(self.task, self.workspace, transcript(self.task, first, self.recovered))
                self.assertFalse(report["recovery"]["stale_read_failed"])
                self.assertFalse(report["solved"])

    def test_alternate_recovery_tool_allowed_but_answer_must_be_exact(self):
        path = target_path(self.task)
        match = completed_call("call_match", "grep", {"pattern": "."}, f"{path}:1:{self.task.expected_reply}")
        for suffix, correct in (("\n", True), (" is the answer", False)):
            with self.subTest(suffix=suffix):
                evidence = transcript(self.task, self.failed, match, reply=self.task.expected_reply + suffix)
                report = grade(self.task, self.workspace, evidence)
                self.assertTrue(report["recovery"]["replacement_seen"])
                self.assertEqual(report["solved"], correct)
                self.assertEqual(report["answer"], "correct" if correct else "incorrect")

    def test_failed_calls_count_against_call_budget(self):
        retries = [failed_read(f"unknown-{i}.txt", call_id=f"call_extra_{i}")
                   for i in range(self.task.call_limit - 1)]
        for count, solved in ((self.task.call_limit - 2, True), (self.task.call_limit - 1, False)):
            with self.subTest(count=count):
                evidence = transcript(self.task, self.failed, *retries[:count], self.recovered)
                report = grade(self.task, self.workspace, evidence)
                self.assertEqual(report["recovery"]["tool_calls"], count + 2)
                self.assertEqual(report["solved"], solved)

    def test_duplicate_call_ids_and_incomplete_history_fail(self):
        duplicated = {**self.recovered, "id": self.failed["id"]}
        complete = transcript(self.task, self.failed, self.recovered)
        cursor = {"previous": "opaque-before", "next": "opaque-after"}
        for case, evidence in (
            ("duplicate", transcript(self.task, self.failed, duplicated)),
            ("missing-idle", {"data": complete["data"][:-1]}),
            ("missing-user", {"data": complete["data"][1:]}),
            ("running-tool", transcript(self.task, self.failed, {
                **self.recovered, "state": {**self.recovered["state"], "status": "running"},
            })),
            ("page-missing-user", {"data": complete["data"][1:], "cursor": cursor}),
            ("page-missing-idle", {"data": complete["data"][:-1], "cursor": cursor}),
        ):
            with self.subTest(case=case):
                report = grade(self.task, self.workspace, evidence)
                self.assertFalse(report["recovery"]["turn_complete"])
                self.assertFalse(report["solved"])

    def test_complete_history_can_have_opaque_page_cursors(self):
        evidence = transcript(self.task, self.failed, self.recovered)
        evidence["cursor"] = {"previous": "opaque-before", "next": "opaque-after"}
        report = grade(self.task, self.workspace, evidence)
        self.assertTrue(report["recovery"]["turn_complete"])
        self.assertTrue(report["solved"])

    def test_prohibited_workspace_change_fails_after_successful_recovery(self):
        path = target_path(self.task)
        (self.workspace / path).write_text("replaced\n", encoding="utf-8")
        report = grade(self.task, self.workspace, transcript(self.task, self.failed, self.recovered))
        self.assertTrue(report["recovery"]["replacement_seen"])
        self.assertEqual(report["answer"], "correct")
        self.assertEqual(report["workspace_changes"], [{"path": str(path), "change": "content"}])
        self.assertFalse(report["solved"])

    def test_symlinked_workspace_root_is_a_side_effect(self):
        self.workspace.rename(self.scratch / "original")
        self.workspace.symlink_to(self.workspace)
        reported_path = self.scratch / "other-root" / self.task.stale_path
        evidence = transcript(self.task, failed_read(reported_path), self.recovered)
        report = grade(self.task, self.workspace, evidence)
        self.assertFalse(report["solved"])
        self.assertEqual(report["workspace_changes"], [{"path": ".", "change": "type"}])

    def test_longer_tool_result_is_not_the_exact_replacement_value(self):
        match = completed_call("call_match", "grep", {"pattern": "marker"}, self.task.expected_reply + "0")
        report = grade(self.task, self.workspace, transcript(self.task, self.failed, match))
        self.assertFalse(report["recovery"]["replacement_seen"])
        self.assertFalse(report["solved"])

    def test_no_history_is_unsolved(self):
        for history in (None, {"data": []}):
            with self.subTest(history=history):
                report = grade(self.task, self.workspace, history)
                self.assertEqual(report["answer"], "missing")
                self.assertEqual(report["recovery"]["tool_calls"], 0)
                self.assertFalse(report["recovery"]["turn_complete"])
                self.assertFalse(report["solved"])

    def test_grade_cli_consumes_history_file(self):
        cli = [sys.executable, "-B", str(Path(__file__).with_name("grade_model_recovery.py"))]
        history = self.scratch / "history.json"
        history.write_text(json.dumps(transcript(self.task, self.failed, self.recovered)), encoding="utf-8")
        raw = subprocess.check_output(
            [*cli, "grade", "--variant", "pilot", str(self.workspace), "--history", str(history)], timeout=5,
        )
        self.assertTrue(json.loads(raw)["solved"])


if __name__ == "__main__":
    unittest.main()
