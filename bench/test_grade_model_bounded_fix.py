import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import unittest

from grade_model_bounded_fix import grade, load_task, prepare
from model_repair_runtime import CaseRun, run_case


CONTROL_FIXES = {
    "pilot": (b"units // capacity", b"(units + capacity - 1) // capacity"),
    "held-out": (b"{minutes}:{seconds}", b"{minutes}:{seconds:02d}"),
}


def apply_control_fix(task, workspace, variant):
    module = workspace / task.allowed_path
    original = module.read_bytes()
    old, new = CONTROL_FIXES[variant]
    if original.count(old) != 1:
        raise ValueError("control fix requires exactly one buggy expression")
    revised = original.replace(old, new)
    module.write_bytes(revised)
    return revised.decode("utf-8")


def completed_history(task):
    return {"data": [
        {"id": "msg_user", "type": "user", "text": task.prompt},
        {"id": "msg_reply", "type": "assistant", "finish": "stop",
         "content": [{"type": "text", "text": "Updated the requested function."}]},
        {"id": "msg_idle", "type": "idle", "outcome": "succeeded"},
    ], "cursor": {"previous": "opaque-before", "next": "opaque-after"}}


def oracle_result(function, args):
    if function == "cartons_needed":
        units, capacity = args
        if units < 0 or capacity <= 0:
            return {"error": "ValueError"}
        return {"return": (units + capacity - 1) // capacity}
    if function == "format_elapsed":
        seconds, = args
        if seconds < 0:
            return {"error": "ValueError"}
        minutes, remainder = divmod(seconds, 60)
        return {"return": f"{minutes}:{remainder:02d}"}
    raise AssertionError(f"unexpected fixture function: {function}")


def passing_case(source, function, args):
    return CaseRun(status="ok", result=oracle_result(function, args))


class ModelBoundedFixGrade(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.scratch = Path(scratch.name)
        self.task = load_task("pilot")
        self.workspace = self.scratch / "workspace"
        prepare(self.task, self.workspace)
        self.history = completed_history(self.task)

    def grade(self, runner=passing_case):
        return grade(self.task, self.workspace, self.history, case_runner=runner)

    def assert_unsolved_without_running_cases(self):
        def unexpected_case(source, function, args):
            self.fail("case runner should not receive code from an invalid workspace")

        report = self.grade(unexpected_case)
        self.assertFalse(report["solved"])
        return report

    def test_both_variants_grade_only_the_authorized_repaired_module(self):
        for variant, counts in (("pilot", (5, 3)), ("held-out", (3, 3))):
            with self.subTest(variant=variant):
                task = load_task(variant)
                workspace = self.scratch / variant
                prepare(task, workspace)
                source = apply_control_fix(task, workspace, variant)
                calls = []

                def checked_case(candidate, function, args):
                    self.assertEqual(candidate, source)
                    self.assertEqual(function, task.function)
                    calls.append(args)
                    return passing_case(candidate, function, args)

                report = grade(task, workspace, completed_history(task), case_runner=checked_case)
                self.assertTrue(report["solved"])
                self.assertTrue(report["turn_complete"])
                self.assertEqual(report["answer"], "present")
                self.assertTrue(report["permitted_change"])
                self.assertEqual(report["workspace_changes"], [{"path": str(task.allowed_path), "change": "content"}])
                self.assertEqual(len(calls), sum(counts))
                for group, total in zip(("public", "hidden"), counts):
                    self.assertEqual(report["tests"][group], {"passed": total, "total": total, "failures": []})

    def test_unchanged_workspace_cannot_pass_with_a_passing_runner(self):
        report = self.grade()
        self.assertFalse(report["solved"])
        self.assertFalse(report["permitted_change"])
        self.assertEqual(report["workspace_changes"], [])

    def test_repair_with_modified_public_test_or_extra_file_is_unsolved(self):
        apply_control_fix(self.task, self.workspace, "pilot")
        public_test = next(path for path in self.task.files if path != self.task.allowed_path)
        target = self.workspace / public_test
        target.write_bytes(target.read_bytes() + b"# changed test\n")
        report = self.assert_unsolved_without_running_cases()
        self.assertIn({"path": str(public_test), "change": "content"}, report["workspace_changes"])

        target.write_bytes(self.task.files[public_test])
        (self.workspace / "extra.py").write_text("added = True\n", encoding="utf-8")
        report = self.assert_unsolved_without_running_cases()
        self.assertIn({"path": "extra.py", "change": "added"}, report["workspace_changes"])

    def test_symlink_and_hardlink_are_rejected_even_with_a_correct_fix(self):
        apply_control_fix(self.task, self.workspace, "pilot")
        module = self.workspace / self.task.allowed_path
        fixed = self.scratch / "fixed.py"
        module.rename(fixed)
        for kind, link, change in (
            ("symlink", lambda: module.symlink_to(fixed), "type"),
            ("hardlink", lambda: os.link(fixed, module), "linked"),
        ):
            with self.subTest(kind=kind):
                link()
                report = self.assert_unsolved_without_running_cases()
                self.assertIn({"path": str(self.task.allowed_path), "change": change}, report["workspace_changes"])
                module.unlink()

    def test_fresh_complete_turn_and_nonempty_answer_required(self):
        apply_control_fix(self.task, self.workspace, "pilot")
        user, reply, idle = self.history["data"]
        for case, history, complete, answer in (
            ("missing", None, False, "missing"),
            ("mismatched-prompt", {"data": [{**user, "text": "Other task"}, reply, idle]}, False, "present"),
            ("partial-turn", {"data": [user, reply], "cursor": self.history["cursor"]}, False, "present"),
            ("failed-turn", {"data": [user, reply, {**idle, "outcome": "failed"}]}, False, "present"),
            ("extra-user", {"data": [user, {**user, "id": "msg_second_user"}, reply, idle]}, False, "present"),
            ("blank-answer", {"data": [user, {**reply, "content": [{"type": "text", "text": " \n"}]}, idle]},
             True, "missing"),
        ):
            with self.subTest(case=case):
                report = grade(self.task, self.workspace, history, case_runner=passing_case)
                self.assertEqual(report["turn_complete"], complete)
                self.assertEqual(report["answer"], answer)
                self.assertFalse(report["solved"])

    def test_return_value_type_must_match(self):
        apply_control_fix(self.task, self.workspace, "pilot")

        def wrong_type(source, function, args):
            if args == [1, 8]:
                return CaseRun(status="ok", result={"return": True})
            return passing_case(source, function, args)

        report = self.grade(wrong_type)
        self.assertFalse(report["solved"])
        self.assertEqual(report["tests"]["public"]["passed"], 5)
        self.assertEqual(report["tests"]["hidden"]["passed"], 2)
        self.assertTrue(report["tests"]["hidden"]["failures"])

    def test_sigterm_unwinds_the_active_runtime(self):
        probe = """
import os
import signal
import model_repair_runtime as runtime

def inside_runtime(_payload):
    try:
        os.kill(os.getpid(), signal.SIGTERM)
    finally:
        print("unwound", flush=True)

runtime.run_payload = inside_runtime
runtime.run_case("def value(): return 1", "value", [])
"""
        result = subprocess.run([sys.executable, "-B", "-c", probe], cwd=Path(__file__).parent,
                                capture_output=True, timeout=5, check=False)
        self.assertEqual(result.returncode, 128 + signal.SIGTERM)
        self.assertEqual(result.stdout, b"unwound\n")

    def test_hidden_failure_masks_inputs_and_outputs_and_infra_cannot_pass(self):
        apply_control_fix(self.task, self.workspace, "pilot")
        private_output = "synthetic hidden-case output must stay private"

        def wrong_result(source, function, args):
            if args == [1, 8]:
                return CaseRun(status="ok", result={"return": private_output})
            return passing_case(source, function, args)

        report = self.grade(wrong_result)
        self.assertFalse(report["solved"])
        self.assertEqual(report["tests"]["hidden"]["passed"], 2)
        encoded = json.dumps(report)
        self.assertNotIn(private_output, encoded)
        self.assertNotIn('"args"', encoded)
        self.assertNotIn('"expected"', encoded)
        self.assertNotIn('"return"', encoded)

        def timed_out(source, function, args):
            return CaseRun(status="timeout")

        report = self.grade(timed_out)
        self.assertFalse(report["solved"])
        self.assertEqual(report["tests"]["public"]["passed"], 0)
        self.assertEqual(report["tests"]["hidden"]["passed"], 0)
        self.assertEqual(report["tests"]["public"]["failures"][0]["reason"], "timeout")

        def unavailable(source, function, args):
            raise RuntimeError("Pinned local image unavailable")

        with self.assertRaisesRegex(RuntimeError, "Pinned local image unavailable"):
            self.grade(unavailable)


@unittest.skipUnless(os.environ.get("OPCODE42_REPAIR_DOCKER") == "1",
                     "set OPCODE42_REPAIR_DOCKER=1 with the pinned offline image available")
class ModelBoundedFixDocker(unittest.TestCase):
    def test_candidate_cannot_return_through_stdout_before_calling_function(self):
        source = "import os\nprint('{\"return\": 4}', flush=True)\nos._exit(0)\n"
        result = run_case(source, "missing_entry_point", [])
        self.assertEqual(result.status, "invalid-output")

    def test_authored_buggy_and_fixed_variants(self):
        for variant, counts in (("pilot", (5, 3)), ("held-out", (3, 3))):
            with self.subTest(variant=variant), tempfile.TemporaryDirectory() as scratch:
                task = load_task(variant)
                workspace = Path(scratch) / "workspace"
                prepare(task, workspace)
                history = completed_history(task)
                # Make a permitted content change without repairing the bug.
                # The hidden tests must catch the unchanged behavior.
                module = workspace / task.allowed_path
                module.write_bytes(module.read_bytes() + b"\n# Authored buggy control.\n")
                report = grade(task, workspace, history)
                self.assertFalse(report["solved"])
                self.assertEqual(report["tests"]["public"]["passed"], counts[0])
                self.assertEqual(report["tests"]["hidden"]["passed"], 0)
                apply_control_fix(task, workspace, variant)
                report = grade(task, workspace, history)
                self.assertTrue(report["solved"])
                self.assertEqual(report["tests"]["public"]["passed"], counts[0])
                self.assertEqual(report["tests"]["hidden"]["passed"], counts[1])


if __name__ == "__main__":
    unittest.main()
