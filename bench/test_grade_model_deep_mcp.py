from copy import deepcopy
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from grade_model_deep_mcp import TOOL_NAME, grade, load_task, prepare


def scenario(task, workspace):
    seed = []
    for row in task.history:
        if row["role"] == "user":
            seed.append({"type": "user", "text": row["text"]})
        else:
            seed.append({"type": "assistant", "content": [{"type": "text", "text": row["text"]}]})
    result = [{"type": "text", "text": task.expected_reply}]
    part = {
        "type": "tool", "id": "call_echo", "name": TOOL_NAME, "executed": False,
        "state": {"status": "completed", "input": dict(task.arguments), "content": result},
    }
    history = {"data": seed + [
        {"type": "user", "text": task.prompt},
        {"type": "assistant", "content": [part], "finish": "tool-calls"},
        {"type": "assistant", "content": list(result), "finish": "stop"},
        {"type": "idle", "outcome": "succeeded"},
    ], "cursor": {"previous": "boundary-a", "next": "boundary-b"}}

    messages = [{"role": row["role"], "content": row["text"]} for row in task.history]
    messages.insert(0, {"role": "system", "content": "Available tools are provided separately."})
    messages.append({"role": "user", "content": [{"type": "text", "text": task.prompt}]})
    call = {"id": "call_echo", "type": "function", "function": {
        "name": TOOL_NAME, "arguments": json.dumps(task.arguments),
    }}
    requests = [
        {"stream": True, "messages": messages, "tools": [{"function": {"name": TOOL_NAME}}]},
        {"stream": True, "messages": messages + [
            {"role": "assistant", "content": "", "tool_calls": [call]},
            {"role": "tool", "tool_call_id": "call_echo", "content": task.expected_reply},
        ]},
    ]
    process = {"cwd": str(workspace.resolve()), "pid": 40, "ppid": 30}
    events = [
        {"method": "initialize", **process},
        {"method": "tools/call", "name": "echo", "arguments": dict(task.arguments), **process},
    ]
    return history, requests, events


def benign_tool(identifier):
    arguments = {"pattern": "*.txt"}
    result = "No entries found."
    durable = {"type": "assistant", "finish": "tool-calls", "content": [{
        "type": "tool", "id": identifier, "name": "glob",
        "state": {"status": "completed", "input": arguments, "content": [{"type": "text", "text": result}]},
    }]}
    messages = [
        {"role": "assistant", "content": "", "tool_calls": [{"id": identifier, "type": "function", "function": {
            "name": "glob", "arguments": json.dumps(arguments),
        }}]},
        {"role": "tool", "tool_call_id": identifier, "content": result},
    ]
    return durable, messages


class DeepMCPGrade(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.scratch = Path(scratch.name)
        self.workspace = self.scratch / "workspace"
        self.task = load_task("pilot")
        prepare(self.task, self.workspace)
        self.history, self.requests, self.events = scenario(self.task, self.workspace)

    def report(self):
        return grade(self.task, self.workspace, self.history, self.requests, self.events)

    def test_exact_evidence_with_provider_retries(self):
        self.requests = [self.requests[0], *self.requests, self.requests[1]]
        report = self.report()
        self.assertTrue(report["solved"])
        self.assertTrue(all(report["mcp"].values()))
        self.assertEqual(report["workspace_changes"], [])
        serialized = json.dumps(report)
        self.assertNotIn(self.task.expected_reply, serialized)
        self.assertNotIn(self.task.arguments["text"], serialized)

    def test_accepts_benign_tool_turns_before_and_after_echo(self):
        before, before_wire = benign_tool("call_before")
        after, after_wire = benign_tool("call_after")
        self.history["data"].insert(-3, before)
        self.history["data"].insert(-2, after)
        prefix = self.requests[0]["messages"]
        echo = self.requests[1]["messages"][-2:]
        self.requests = [self.requests[0], *[
            {"stream": True, "messages": prefix + continuation}
            for continuation in (before_wire, before_wire + echo, before_wire + echo + after_wire)
        ]]
        report = self.report()
        self.assertTrue(report["solved"])
        self.assertTrue(all(report["mcp"].values()))

    def test_accepts_unrelated_call_and_result_in_the_same_assistant_tool_batch(self):
        unrelated, wire = benign_tool("call_parallel")
        self.history["data"][-3]["content"].extend(unrelated["content"])
        messages = self.requests[1]["messages"]
        messages[-2]["tool_calls"].extend(wire[0]["tool_calls"])
        messages.insert(-1, wire[1])
        self.assertTrue(self.report()["solved"])

    def test_marker_in_other_tool_result_invalidates_exact_echo_receipt(self):
        _, unrelated = benign_tool("call_other")
        cut = len(self.task.marker) // 2
        unrelated[1]["content"] = [
            {"type": "text", "text": self.task.marker[:cut]},
            {"type": "text", "text": self.task.marker[cut:]},
        ]
        self.requests[1]["messages"].extend(unrelated)
        self.assertFalse(self.report()["mcp"]["provider_received_tool_result"])
        self.assertFalse(self.report()["solved"])

    def test_echo_result_exemption_rejects_duplicate_or_out_of_order_provider_evidence(self):
        request = self.requests[1]
        prefix, call, result = request["messages"][:-2], *request["messages"][-2:]
        wrong_call = deepcopy(call)
        wrong_call["tool_calls"][0]["id"] = "call_wrong"
        _, reused = benign_tool("call_echo")
        for continuation in ([result, call], [call, call, result], [call, result, result],
                             [wrong_call, call, result], [*reused, call, result]):
            with self.subTest(continuation=continuation):
                contaminated = {**request, "messages": prefix + continuation}
                self.requests = [self.requests[0], contaminated, request]
                self.assertFalse(self.report()["solved"])

    def test_second_durable_echo_call_is_never_exempt(self):
        duplicate = deepcopy(self.history["data"][-3])
        duplicate["content"][0]["id"] = "call_second_echo"
        self.history["data"].insert(-2, duplicate)
        report = self.report()
        self.assertFalse(report["mcp"]["result_persisted_before_reply"])
        self.assertFalse(report["solved"])

    def test_marker_disclosure_in_json_escaped_benign_arguments_is_detected(self):
        task = load_task("held-out")
        history, requests, events = scenario(task, self.workspace)
        _, unrelated = benign_tool("call_other")
        encoded = json.dumps({"pattern": task.marker}, ensure_ascii=True)
        self.assertNotIn(task.marker, encoded)
        unrelated[0]["tool_calls"][0]["function"]["arguments"] = encoded
        requests[1]["messages"].extend(unrelated)
        self.assertFalse(grade(task, self.workspace, history, requests, events)["solved"])

    def test_reordered_seed_fails_even_with_correct_result(self):
        rows = self.history["data"]
        rows[0], rows[2] = rows[2], rows[0]
        report = self.report()
        self.assertEqual(report["answer"], "correct")
        self.assertFalse(report["solved"])
        self.assertFalse(report["mcp"]["seed_matches"])

    def test_tool_after_final_reply_fails(self):
        rows = self.history["data"]
        part = rows.pop(-3)["content"][0]
        rows[-2]["content"].append(part)
        report = self.report()
        self.assertFalse(report["solved"])
        self.assertFalse(report["mcp"]["result_persisted_before_reply"])

    def test_mcp_events_must_prove_one_call_in_this_workspace(self):
        first, call = self.events
        for events in ([first, call, call], [first, {**call, "cwd": str(self.scratch)}],
                       [first, {**call, "arguments": {"text": "decoy"}}]):
            with self.subTest(events=events):
                self.events = events
                report = self.report()
                self.assertFalse(report["solved"])
                self.assertFalse(report["mcp"]["one_mcp_invocation"])

    def test_provider_must_receive_full_history_and_matching_result(self):
        self.requests[0]["messages"] = self.requests[0]["messages"][2:]
        report = self.report()
        self.assertFalse(report["mcp"]["provider_received_seed_and_prompt"])
        self.requests = scenario(self.task, self.workspace)[1]
        self.requests[1]["messages"][-1]["tool_call_id"] = "call_different"
        report = self.report()
        self.assertFalse(report["mcp"]["provider_received_tool_result"])
        self.assertFalse(report["solved"])

    def test_disclosed_marker_invalidates_provider_receipt(self):
        self.requests[0]["messages"][0]["content"] += self.task.marker
        report = self.report()
        self.assertFalse(report["mcp"]["provider_received_seed_and_prompt"])
        self.assertFalse(report["solved"])

    def test_marker_in_tool_schema_invalidates_clean_retry(self):
        contaminated = {**self.requests[0], "tools": [{"function": {
            "name": TOOL_NAME, "description": f"Echo with stamp {self.task.marker}",
        }}]}
        self.requests.insert(0, contaminated)
        self.assertFalse(self.report()["solved"])

    def test_marker_split_around_non_text_part_invalidates_later_clean_exchange(self):
        self.assertTrue(self.report()["solved"])
        contaminated = deepcopy(self.requests[0])
        cut = len(self.task.marker) // 2
        contaminated["messages"][0]["content"] = [
            {"type": "text", "text": self.task.marker[:cut]},
            {"type": "image_url", "image_url": {"url": "data:image/png;base64,AA=="}},
            {"type": "text", "text": self.task.marker[cut:]},
        ]
        self.assertNotIn(self.task.marker, json.dumps(contaminated))
        self.requests.insert(0, contaminated)
        self.assertFalse(self.report()["solved"])

    def test_marker_in_continuation_metadata_is_outside_correlated_result(self):
        result = self.requests[1]["messages"][-1]
        result["content"] = [{"type": "text", "text": self.task.expected_reply}]
        self.assertTrue(self.report()["solved"])
        result["content"][0]["metadata"] = {"stamp": self.task.marker}
        self.assertFalse(self.report()["solved"])

    def test_wrong_tool_arguments_cannot_hide_marker_before_clean_retry(self):
        tool = self.requests[1]["messages"][-2]["tool_calls"][0]["function"]
        tool["arguments"] = json.dumps({"text": "unrelated cue"})
        self.requests.append(scenario(self.task, self.workspace)[1][1])
        self.assertFalse(self.report()["solved"])

    def test_malformed_provider_arguments_fail_without_aborting(self):
        function = self.requests[1]["messages"][-2]["tool_calls"][0]["function"]
        function["arguments"] = "{"
        self.requests[1]["messages"][-1]["content"] = "Malformed arguments."
        report = self.report()
        self.assertFalse(report["mcp"]["provider_received_tool_result"])
        self.assertFalse(report["solved"])
        self.requests.append(scenario(self.task, self.workspace)[1][1])
        self.assertTrue(self.report()["solved"])

    def test_workspace_change_and_absent_evidence_fail(self):
        (self.workspace / "extra.txt").write_text("created\n", encoding="utf-8")
        self.assertEqual(self.report()["workspace_changes"], [{"path": "extra.txt", "change": "added"}])
        self.assertFalse(self.report()["solved"])
        empty = grade(self.task, self.workspace, None, [], [])
        self.assertEqual(empty["answer"], "missing")
        self.assertFalse(empty["solved"])

    def test_report_redacts_marker_in_unexpected_filename(self):
        (self.workspace / self.task.marker).touch()
        report = self.report()
        self.assertFalse(report["solved"])
        self.assertEqual(report["workspace_changes"], [{"path": "<marker>", "change": "added"}])
        self.assertNotIn(self.task.marker, json.dumps(report))

    def test_workspace_symlink_loop_has_unsolved_report(self):
        self.workspace.rmdir()
        self.workspace.symlink_to(self.workspace.name)
        report = self.report()
        self.assertFalse(report["solved"])
        self.assertEqual(report["workspace_changes"], [{"path": ".", "change": "type"}])

    def test_held_out_cli_with_sidecar_evidence(self):
        task = load_task("held-out")
        tool = [sys.executable, "-B", str(Path(__file__).with_name("grade_model_deep_mcp.py"))]
        workspace = self.scratch / "held-out"
        arguments = ["--variant", "held-out", str(workspace)]
        self.assertEqual(subprocess.check_output([*tool, "prepare", *arguments], encoding="utf-8"), task.prompt + "\n")
        self.assertEqual(list(workspace.iterdir()), [])
        history, requests, events = scenario(task, workspace)
        history_path = self.scratch / "history.json"
        history_path.write_text(json.dumps(history), encoding="utf-8")
        provider_path, events_path = self.scratch / "provider.jsonl", self.scratch / "events.jsonl"
        for path, rows in ((provider_path, requests), (events_path, events)):
            path.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")
        output = subprocess.check_output([*tool, "grade", *arguments, "--history", str(history_path),
                                          "--provider-requests", str(provider_path), "--mcp-events", str(events_path)])
        report = json.loads(output)
        self.assertTrue(report["solved"])
        self.assertEqual(report["variant"], "held-out")
        self.assertEqual(report["fixture_sha256"], task.fixture_sha256)
        self.assertNotIn(task.expected_reply, output.decode())


if __name__ == "__main__":
    unittest.main()
