import base64
from contextlib import ExitStack
from copy import deepcopy
from dataclasses import replace
from http.client import HTTPConnection, RemoteDisconnected
from http.server import BaseHTTPRequestHandler
import json
from pathlib import Path
import socket
import tempfile
import unittest
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit

from run_paired_model_fixtures import (
    LocalModel, LoopbackProvider, create_run_directory, digest_settings, effective_settings, freeze_plan,
    verify_local_model, verify_loopback_responses,
)
from model_pair_cases import build_case, build_profile
from model_pair_provider import (
    COMPLETIONS, INPUT_TOKENS, OUTPUT_TOKENS, InvalidRequest, MODEL_ID, ModelStep, call_id, scripted_provider, verify_stage,
)
from model_pair_session import PAGE_SIZE, SessionAPI, TurnTimeout, collect_history, wait_for_turn
from model_pair_recorder import loopback_port
from model_provider_usage import read_usage_journal, response_record


class FrozenPlanTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()

    def test_task_major_repeats_alternate_targets_and_bind_settings(self):
        tasks = ("read", "deep-mcp")
        plan = freeze_plan(self.root, tasks, "pilot", 3)
        self.assertEqual([entry["pair_id"] for entry in plan], [
            "read-01", "read-02", "read-03", "deep-mcp-01", "deep-mcp-02", "deep-mcp-03",
        ])
        self.assertEqual([entry["task_id"] for entry in plan], ["read"] * 3 + ["deep-mcp"] * 3)
        self.assertEqual([entry["order"] for entry in plan], [["stock", "candidate"], ["candidate", "stock"]] * 3)

        settings_dir = self.root / "planned-settings"
        self.assertEqual(sorted(file.name for file in settings_dir.iterdir()), ["deep-mcp.json", "read.json"])
        for task in tasks:
            with self.subTest(task=task):
                placeholder = settings_dir / task
                self.assertFalse(placeholder.exists())
                self.assertFalse((placeholder / "workspace").exists())
                settings = json.loads((settings_dir / f"{task}.json").read_bytes())
                matching = [entry for entry in plan if entry["task_id"] == task]
                self.assertEqual({entry["settings_sha256"] for entry in matching}, {digest_settings(settings)})
                self.assertEqual(len({entry["fixture_sha256"] for entry in matching}), 1)

    def test_settings_digest_ignores_paths_and_ports_but_binds_rules_and_arguments(self):
        for name in ("read", "change", "deep-mcp"):
            with self.subTest(name=name):
                evidence_a, evidence_b = self.root / "stock", self.root / "candidate"
                workspace_a, workspace_b = evidence_a / "workspace", evidence_b / "workspace"
                origin_a, origin_b = "http://127.0.0.1:42001/v1", "http://127.0.0.1:42002/v1"
                stock = build_case(name, "pilot", workspace_a, evidence_a)
                candidate = build_case(name, "pilot", workspace_b, evidence_b)
                matched = digest_settings(effective_settings(stock, workspace_a, evidence_a, origin_a))
                self.assertEqual(matched, digest_settings(effective_settings(candidate, workspace_b, evidence_b, origin_b)))

                changed_policy = replace(candidate, permissions=[{**candidate.permissions[0], "effect": "deny"}])
                changed_step = replace(candidate.steps[0], arguments={**candidate.steps[0].arguments, "extra": True})
                changed_args = replace(candidate, steps=[changed_step, *candidate.steps[1:]])
                for changed in (changed_policy, changed_args):
                    settings = effective_settings(changed, workspace_b, evidence_b, origin_b)
                    self.assertNotEqual(matched, digest_settings(settings))
        self.assertEqual(list(self.root.iterdir()), [])

    def test_frozen_settings_distinguish_relay_from_direct_mode(self):
        reference = self.root / "read"
        workspace = reference / "workspace"
        case = build_case("read", "pilot", workspace, reference)
        direct = effective_settings(case, workspace, reference, "http://127.0.0.1:42003/v1")
        relay = effective_settings(case, workspace, reference, "http://127.0.0.1:42004/v1", True)
        self.assertNotEqual(digest_settings(relay), digest_settings(direct))
        self.assertEqual(relay["daemon_config"]["providers"]["fixture"]["settings"], {
            "baseURL": "<loopback-provider>", "apiKey": "<per-attempt-key>",
        })
        plan = freeze_plan(self.root, ("read",), "pilot", 1, True)
        self.assertEqual(plan[0]["settings_sha256"], digest_settings(relay))

    def test_neutral_plan_binds_model_and_upstream_without_script_fields(self):
        provider = LoopbackProvider("http://127.0.0.1:42003/v1", "neutral-fixture")
        plan = freeze_plan(self.root, ("recovery",), "pilot", 1, loopback=provider)
        settings = json.loads((self.root / "planned-settings" / "recovery.json").read_bytes())
        self.assertNotIn("tool_steps", settings)
        self.assertNotIn("scripted_usage_per_response", settings)
        self.assertEqual(settings["provider_transport"]["upstream"], provider.url)
        self.assertEqual(settings["admitted_model"]["id"], provider.model_id)
        self.assertEqual(settings["provider_request_options"]["model"], provider.model_id)
        self.assertEqual(plan[0]["settings_sha256"], digest_settings(settings))
        attempt = self.root / "attempt"
        profile = build_profile("recovery", "pilot", attempt / "workspace", attempt)
        attempt_settings = effective_settings(profile, attempt / "workspace", attempt,
                                              "http://127.0.0.1:42004/v1", loopback=provider)
        self.assertEqual(digest_settings(attempt_settings), digest_settings(settings))
        for drift in (replace(provider, url="http://127.0.0.1:42005/v1"), replace(provider, model_id="wrong-model")):
            changed = effective_settings(profile, attempt / "workspace", attempt, "http://127.0.0.1:42004/v1", loopback=drift)
            self.assertNotEqual(digest_settings(changed), digest_settings(settings))

    def test_budget_syncs_the_new_run_entry_and_created_ancestors(self):
        output = self.root / "new" / "results"
        with patch("run_paired_model_fixtures.sync_directory") as sync:
            directory = create_run_directory(output, durable=True)
        self.assertTrue(directory.is_dir())
        self.assertEqual([call.args[0] for call in sync.call_args_list], [output, output.parent, self.root])

    def test_output_rejects_parent_repository_and_search_rules(self):
        for name in (".git", ".ignore", ".rgignore"):
            with self.subTest(name=name):
                parent = self.root / name[1:]
                parent.mkdir()
                marker = parent / name
                marker.touch()
                output = parent / "nested" / "results"
                with self.assertRaisesRegex(ValueError, "would inherit") as error:
                    create_run_directory(output)
                self.assertIn(str(marker), str(error.exception))
                self.assertFalse(output.exists())


    def test_local_model_plan_binds_digest_and_inference_limits(self):
        model = LocalModel("a" * 64, "0.40.22", 120, 300)
        provider = LoopbackProvider("http://127.0.0.1:42003/v1", "local-fixture:latest", local_model=model)
        workspace = self.root / "workspace"
        case = build_profile("recovery", "pilot", workspace, self.root)
        settings = effective_settings(case, workspace, self.root, provider.url, loopback=provider)
        self.assertEqual(settings["admitted_model"]["id"], provider.model_id)
        self.assertEqual(settings["model_snapshot"], f"{provider.model_id}@sha256:{model.manifest_sha256}")
        self.assertEqual(settings["provider_transport"]["timeout_seconds"], 120)
        self.assertEqual(settings["turn_timeout_seconds"], 300)
        self.assertEqual(settings["provider_request_options"]["max_tokens"], 4096)
        self.assertNotIn("max_completion_tokens", settings["provider_request_options"])
        configured = settings["daemon_config"]["providers"]["fixture"]["models"][provider.model_id]
        self.assertEqual(configured["compatibility"], {"maxTokensField": "max_tokens"})
        for drift in (replace(model, manifest_sha256="b" * 64), replace(model, ollama_version="new"),
                      replace(model, request_timeout=60), replace(model, turn_timeout=301)):
            changed = effective_settings(case, workspace, self.root, provider.url,
                                         loopback=replace(provider, local_model=drift))
            self.assertNotEqual(digest_settings(settings), digest_settings(changed))


class LoopbackEvidenceTests(unittest.TestCase):
    def test_upstream_must_be_an_explicit_local_origin(self):
        self.assertEqual(loopback_port("http://127.0.0.1:42001/v1"), 42001)
        for url in ("http://localhost:42001/v1", "https://example.test/v1", "http://127.0.0.1:42001/v1?x=1",
                    "http://user@127.0.0.1:42001/v1", "http://127.0.0.1:42001/v1\n"):
            with self.subTest(url=url), self.assertRaises(ValueError):
                loopback_port(url)

    def test_local_manifest_rejects_remote_models_and_version_drift(self):
        model = LocalModel("a" * 64, "0.40.22", 120, 300)
        provider = LoopbackProvider("http://127.0.0.1:42003/v1", "local-fixture:latest", local_model=model)
        row = {"name": provider.model_id, "digest": model.manifest_sha256, "size": 1024}
        with patch("run_paired_model_fixtures.http.client.HTTPConnection") as connect:
            client = connect.return_value
            response = client.getresponse.return_value.__enter__.return_value
            response.status = 200
            response.headers.get_content_type.return_value = "application/json"

            def metadata(version, entry):
                response.read.side_effect = [json.dumps({"version": version}), json.dumps({"models": [entry]})]

            metadata(model.ollama_version, row)
            self.assertEqual(verify_local_model(provider)["manifest_sha256"], model.manifest_sha256)
            self.assertEqual([call.args for call in client.request.call_args_list],
                             [("GET", "/api/version"), ("GET", "/api/tags")])
            for version, entry, error in (("other", row, "version"),
                                          (model.ollama_version, {**row, "digest": "b" * 64}, "manifest"),
                                          (model.ollama_version, {**row, "size": 0}, "local weights"),
                                          (model.ollama_version, {**row, "remote_host": "unused"}, "local weights")):
                with self.subTest(version=version, entry=entry):
                    metadata(version, entry)
                    with self.assertRaisesRegex(RuntimeError, error):
                        verify_local_model(provider)

    def test_loopback_model_confirmation_retains_http_failure_and_rejects_other_models(self):
        with tempfile.TemporaryDirectory() as scratch:
            directory = Path(scratch)
            journal = directory / "provider-responses.jsonl"
            retry = response_record(1, 429, "application/json", b"{}", True)
            model_id = "neutral-fixture"
            body = json.dumps({"object": "chat.completion", "choices": [], "model": model_id}).encode()
            accepted = response_record(2, 200, "application/json", body, True)
            journal.write_text("\n".join(map(json.dumps, (retry, accepted))) + "\n", encoding="utf-8")
            verify_loopback_responses(directory, 2, model_id, True)
            proof = json.loads((directory / "provider-model.json").read_bytes())
            self.assertEqual(proof, {"expected_model": model_id, "matching_responses": 1})
            with self.assertRaisesRegex(RuntimeError, "different model"):
                verify_loopback_responses(directory, 2, "different-fixture", True)
            missing_model = b'{"object":"chat.completion","choices":[]}'
            journal.write_text(json.dumps(response_record(1, 200, "application/json", missing_model, True)) + "\n",
                               encoding="utf-8")
            with self.assertRaisesRegex(RuntimeError, "omitted the admitted model"):
                verify_loopback_responses(directory, 1, model_id, True)

    def test_interrupted_reply_cannot_hide_a_conflicting_model(self):
        with tempfile.TemporaryDirectory() as scratch:
            directory = Path(scratch)
            journal = directory / "provider-responses.jsonl"
            accepted_body = b'{"object":"chat.completion","choices":[],"model":"neutral-fixture"}'
            accepted = response_record(1, 200, "application/json", accepted_body, True)
            for reported_model in ("neutral-fixture", "different-fixture"):
                with self.subTest(model=reported_model):
                    chunk = {"object": "chat.completion.chunk", "choices": [], "model": reported_model}
                    partial = response_record(2, 200, "text/event-stream", f"data: {json.dumps(chunk)}\n\n".encode(), False)
                    journal.write_text("\n".join(map(json.dumps, (accepted, partial))) + "\n", encoding="utf-8")
                    if reported_model == "neutral-fixture":
                        verify_loopback_responses(directory, 2, "neutral-fixture", True)
                        proof = json.loads((directory / "provider-model.json").read_bytes())
                        self.assertEqual(proof["matching_responses"], 1)
                    else:
                        with self.assertRaisesRegex(RuntimeError, "different model"):
                            verify_loopback_responses(directory, 2, "neutral-fixture", True)


class FakeSessionAPI:
    def __init__(self, *pages):
        self.pages = list(pages)
        self.paths = []

    def call(self, method, path):
        if method != "GET" or not self.pages:
            raise AssertionError(f"unexpected history request: {method} {path}")
        self.paths.append(path)
        return self.pages.pop(0)


def rows(start, size):
    return [{"id": f"msg_{number}"} for number in range(start, start + size)]


class HistoryPaginationTests(unittest.TestCase):
    route = "/api/session/ses_fixture"

    def test_opaque_continuations_keep_limit_until_empty_boundary(self):
        cursor = "opaque+/= λ"
        first = {"data": rows(0, PAGE_SIZE), "cursor": {"next": cursor}}
        short = {"data": rows(PAGE_SIZE, 2), "cursor": {"next": "next-after-short"}}
        last = {"data": rows(PAGE_SIZE + 2, 1), "cursor": {"next": "last-boundary"}}
        empty = {"data": [], "cursor": {"next": "unused"}}
        api = FakeSessionAPI(first, short, last, empty)
        history, pages = collect_history(api, self.route)
        self.assertEqual(history, {"data": first["data"] + short["data"] + last["data"]})
        self.assertEqual(pages, [first, short, last, empty])
        self.assertEqual(len(api.paths), 4)
        self.assertTrue(all(urlsplit(url).path == f"{self.route}/message" for url in api.paths))
        self.assertEqual(parse_qs(urlsplit(api.paths[0]).query), {"order": ["asc"], "limit": [str(PAGE_SIZE)]})
        self.assertEqual(parse_qs(urlsplit(api.paths[1]).query), {"cursor": [cursor], "limit": [str(PAGE_SIZE)]})
        self.assertEqual(parse_qs(urlsplit(api.paths[2]).query),
                         {"cursor": ["next-after-short"], "limit": [str(PAGE_SIZE)]})

    def test_empty_first_page_or_missing_cursor_finishes(self):
        for page in ({"data": [], "cursor": {"next": "opaque-boundary"}}, {"data": rows(0, 2)}):
            with self.subTest(page=page):
                api = FakeSessionAPI(page)
                self.assertEqual(collect_history(api, self.route), ({"data": page["data"]}, [page]))
                self.assertEqual(len(api.paths), 1)

    def test_repeated_rows_and_repeated_cursors_are_rejected(self):
        first = {"data": rows(0, PAGE_SIZE), "cursor": {"next": "first-cursor"}}
        duplicate = {"data": rows(PAGE_SIZE - 1, 1)}
        with self.assertRaisesRegex(RuntimeError, "repeated history message IDs"):
            collect_history(FakeSessionAPI(first, duplicate), self.route)

        repeated_cursor = {"data": rows(PAGE_SIZE, PAGE_SIZE), "cursor": {"next": "first-cursor"}}
        with self.assertRaisesRegex(RuntimeError, "repeated a history cursor"):
            collect_history(FakeSessionAPI(first, repeated_cursor), self.route)


class WaitForTurnTests(unittest.TestCase):
    def test_local_turn_deadline_reaches_the_wait_request(self):
        with patch.object(SessionAPI, "call") as call:
            wait_for_turn(SessionAPI(42001, "fixture-password"), "ses_fixture", 300)
        call.assert_called_once_with("POST", "/api/experimental/session/ses_fixture/wait", status=204, timeout=300)

    def test_native_socket_timeout_keeps_timeout_status(self):
        class TimedOutAPI:
            def call(self, method, route, **options):
                raise socket.timeout("control wait deadline")

        with self.assertRaises(TurnTimeout):
            wait_for_turn(TimedOutAPI(), "ses_fixture")


class ProviderStageTests(unittest.TestCase):
    def setUp(self):
        self.prefix = [("user", "Read the fixture"), ("assistant", "Ready"), ("user", "Begin")]
        self.steps = [ModelStep("read", {"path": path}, self.verify_receipt(receipt))
                      for path, receipt in (("a.txt", "first"), ("b.txt", "second"))]
        self.initial = {
            "model": MODEL_ID, "stream": True,
            "messages": [{"role": "system", "content": "Fixture"}]
            + [{"role": role, "content": text} for role, text in self.prefix],
            "tools": [{"type": "function", "function": {"name": "read", "parameters": {
                "type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"],
                "additionalProperties": False,
            }}}],
        }
        self.continuation = deepcopy(self.initial)
        for index, (step, contents) in enumerate(zip(self.steps, ("first", "second"))):
            identifier = call_id(index)
            self.continuation["messages"].extend([
                {"role": "assistant", "content": "", "tool_calls": [
                    {"id": identifier, "type": "function", "function": {
                        "name": step.name, "arguments": json.dumps(step.arguments),
                    }},
                ]},
                {"role": "tool", "tool_call_id": identifier, "content": [{"type": "text", "text": contents}]},
            ])

    @staticmethod
    def verify_receipt(expected):
        def verify(actual):
            if actual != expected:
                raise ValueError("tampered tool receipt")
        return verify

    def test_initial_and_verified_continuation_stages(self):
        self.assertEqual(verify_stage(self.initial, self.prefix, self.steps, 0), 0)
        self.assertEqual(verify_stage(self.continuation, self.prefix, self.steps, 2), 2)
        self.assertEqual(verify_stage(self.initial, self.prefix, self.steps, 2), 0)

    def test_rejects_tampered_tool_text_and_reordered_tool_result(self):
        tampered = deepcopy(self.continuation)
        tampered["messages"][-1]["content"][0]["text"] = "wrong"
        with self.assertRaisesRegex(ValueError, "tampered tool receipt"):
            verify_stage(tampered, self.prefix, self.steps, 2)

        messages = self.continuation["messages"]
        messages[-3], messages[-1] = messages[-1], messages[-3]
        with self.assertRaisesRegex(InvalidRequest, "tool result ID or order"):
            verify_stage(self.continuation, self.prefix, self.steps, 2)

    def test_rejects_incompatible_advertised_tool_schema(self):
        self.initial["tools"][0]["function"]["parameters"]["properties"]["path"]["type"] = "integer"
        with self.assertRaisesRegex(InvalidRequest, "advertised type"):
            verify_stage(self.initial, self.prefix, self.steps, 0)


class ProviderWireJournalTests(unittest.TestCase):
    def test_rejection_and_success_journal_match_exact_http_response_bytes(self):
        with tempfile.TemporaryDirectory() as scratch, ExitStack() as stack:
            evidence = Path(scratch)
            try:
                trace = stack.enter_context(scripted_provider("Begin", [], [], "Done", evidence))
            except PermissionError:
                self.skipTest("loopback sockets are unavailable in this sandbox")
            address = urlsplit(trace.base_url)
            self.assertEqual(address.hostname, "127.0.0.1")
            wire = []
            for model in ("wrong-model", MODEL_ID):
                request = {"model": model, "stream": True, "messages": [{"role": "user", "content": "Begin"}]}
                connection = HTTPConnection(address.hostname, address.port, timeout=3)
                try:
                    connection.request("POST", COMPLETIONS, json.dumps(request), {"Content-Type": "application/json"})
                    response = connection.getresponse()
                    wire.append((response.status, response.getheader("Content-Type"), response.read()))
                finally:
                    connection.close()
            stack.close()

            self.assertEqual(trace.round_trips, 2)
            self.assertTrue(trace.completed)
            self.assertEqual(len(trace.errors), 1)
            self.assertEqual([(status, media) for status, media, _ in wire], [
                (400, "application/json"), (200, "text/event-stream"),
            ])
            journal = (evidence / "provider-responses.jsonl").read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(journal), len(wire))
            for index, (line, response) in enumerate(zip(journal, wire), 1):
                record = json.loads(line)
                self.assertEqual(record["request"], index)
                self.assertIs(record["body_complete"], True)
                self.assertEqual((record["status"], record["content_type"], base64.b64decode(record["body_base64"])),
                                 response)

            report = read_usage_journal(journal, trace.round_trips)
            self.assertEqual(report["round_trips"], 2)
            self.assertEqual([receipt["outcome"] for receipt in report["receipts"]], ["http_failure", "completed"])
            self.assertEqual(report["coverage"]["provider_total"], 1)
            self.assertEqual(report["observed_subtotal"]["provider_total"], INPUT_TOKENS + OUTPUT_TOKENS)
            self.assertIsNone(report["usage"]["provider_total"])

    def test_failed_header_dispatch_records_interruption_before_rejection_status(self):
        with tempfile.TemporaryDirectory() as scratch, ExitStack() as stack:
            evidence = Path(scratch)
            try:
                trace = stack.enter_context(scripted_provider("Begin", [], [], "Done", evidence))
            except PermissionError:
                self.skipTest("loopback sockets are unavailable in this sandbox")
            address = urlsplit(trace.base_url)
            self.assertEqual(address.hostname, "127.0.0.1")
            request = {"model": "wrong-model", "stream": True, "messages": [{"role": "user", "content": "Begin"}]}
            connection = HTTPConnection(address.hostname, address.port, timeout=3)
            try:
                with patch.object(BaseHTTPRequestHandler, "end_headers", side_effect=BrokenPipeError) as send_headers:
                    connection.request("POST", COMPLETIONS, json.dumps(request), {"Content-Type": "application/json"})
                    with self.assertRaises(RemoteDisconnected):
                        connection.getresponse()
                    send_headers.assert_called_once()
            finally:
                connection.close()
            stack.close()

            self.assertEqual(trace.round_trips, 1)
            self.assertTrue(any("rejected" in error for error in trace.errors))
            journal = (evidence / "provider-responses.jsonl").read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(journal), 1)
            record = json.loads(journal[0])
            self.assertIsNone(record["status"])
            self.assertIsNone(record["content_type"])
            self.assertIs(record["body_complete"], False)
            self.assertEqual(base64.b64decode(record["body_base64"]), b"")
            receipt, = read_usage_journal(journal, trace.round_trips)["receipts"]
            self.assertEqual(receipt["outcome"], "interrupted")

    def test_journal_rejects_omitted_and_duplicated_entries(self):
        first, second = [json.dumps(response_record(index, 400, "application/json", b"{}", True))
                         for index in (1, 2)]
        with self.assertRaisesRegex(ValueError, "missing request receipts"):
            read_usage_journal([first], 2)
        with self.assertRaisesRegex(ValueError, "unexpected request index"):
            read_usage_journal([first, first], 2)
        with self.assertRaisesRegex(ValueError, "unexpected request index"):
            read_usage_journal([second], 2)


if __name__ == "__main__":
    unittest.main()
