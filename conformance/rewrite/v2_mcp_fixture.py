#!/usr/bin/env python3
"""Compare scoped native MCP discovery, resources, and permission-gated echo with OpenCode 2.4.5."""

import argparse
from contextlib import ExitStack, contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import http.client
import json
from pathlib import Path
import sys
import tempfile
from threading import Thread
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import ROOT, sha256
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, credential, git, initialize_repository, prepare, query, request, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream
from v2_session_reads_fixture import AUTH_REQUIRED, BASIC, difference, normalize_paths
from v2_session_write_fixture import post


MCP = "/api/mcp"
RESOURCE = MCP + "/resource"
ECHO = ROOT.parents[1] / "bench" / "fixtures" / "full-install" / "mcp_echo.py"
TOOL = "fixture_echo"
CALL = "call_fixture_mcp_echo"
INPUT = {"text": "warm-location"}
TEXT = "Call the configured echo once."
STATUS = "mcp.status.changed"
RESOURCES = "mcp.resources.changed"
ASKED = "permission.asked"
REPLIED = "permission.replied"
DONE = "session.execution.succeeded"
EMPTY_RESOURCES = {"resources": [], "templates": []}
RESOURCE_ROWS = {
    "resources": [{"server": "resources", "uri": "fixture://notes", "name": "Notes", "description": "Fixture notes", "mimeType": "text/plain"}],
    "templates": [{"server": "resources", "uriTemplate": "fixture://notes/{id}", "name": "Notes template"}],
}
# Use a separate resource-only server so the benchmark's tool fixture stays unchanged.
RESOURCE_SHIM = r"""
import json
import sys

responses = {
    "initialize": {
        "protocolVersion": "2025-11-25",
        "capabilities": {"resources": {}},
        "serverInfo": {"name": "resources", "title": "Fixture resources", "version": "1.0.0"},
    },
    "resources/list": {"resources": [{
        "uri": "fixture://notes", "name": "Notes", "description": "Fixture notes", "mimeType": "text/plain",
    }]},
    "resources/templates/list": {"resourceTemplates": [{"uriTemplate": "fixture://notes/{id}", "name": "Notes template"}]},
}
for line in sys.stdin:
    request = json.loads(line)
    if "id" not in request:
        continue
    reply = {"jsonrpc": "2.0", "id": request["id"]}
    if request["method"] in responses:
        reply["result"] = responses[request["method"]]
    else:
        reply["error"] = {"code": -32601, "message": "Method not found"}
    print(json.dumps(reply), flush=True)
"""


@contextmanager
def model_provider():
    requests = {}

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def do_POST(self):
            _, scope, *_ = self.path.split("/")
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            requests.setdefault(scope, []).append(body)
            continuation = any(message["role"] == "tool" for message in body["messages"])
            delta, finish = {"content": "Echo verified."}, "stop"
            if not continuation:
                delta, finish = {"tool_calls": [{"index": 0, "id": CALL, "type": "function",
                                                 "function": {"name": TOOL, "arguments": json.dumps(INPUT)}}]}, "tool_calls"
            common = {"id": "chatcmpl-fixture", "created": 1, "model": "echo", "object": "chat.completion.chunk"}
            chunks = [
                {**common, "choices": [{"index": 0, "delta": {"role": "assistant", **delta}, "finish_reason": None}]},
                {**common, "choices": [{"index": 0, "delta": {}, "finish_reason": finish}]},
            ]
            raw = ("".join("data: " + json.dumps(chunk) + "\n\n" for chunk in chunks) + "data: [DONE]\n\n").encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

    with ThreadingHTTPServer((HOST, 0), Handler) as listener:
        worker = Thread(target=listener.serve_forever, daemon=True)
        worker.start()
        try:
            yield f"http://{HOST}:{listener.server_port}", requests
        finally:
            listener.shutdown()
            worker.join(timeout=5)


def scoped(path, directory):
    return query(path, [("location[directory]", str(directory))])


def collect(daemon, state, report):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    locations = {"allow": state / "MCP allow λ", "ask": state / "MCP ask λ"}
    denied = state / "MCP policy deny λ"
    configured_locations = {**locations, "denied": denied}
    for label, directory in configured_locations.items():
        initialize_repository(directory, env)
        git(directory, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", f"MCP {label}")
    logs = {label: state / (label + "-echo.jsonl") for label in configured_locations}
    shim = state / "resource-shim.py"
    shim.write_text(RESOURCE_SHIM)
    observations, checked, events, failures = {}, {}, [], []
    report.update(observations=observations, checked=checked, events=events, expectation_failures=failures)

    def call(label, path, payload=None, *, authorization=BASIC, status=200, write=False):
        actual = post(port, path, payload, authorization) if write else request(port, path, authorization)
        observations[label] = {"path": path, "method": "POST" if write else "GET", "payload": payload, **actual}
        if actual.get("status") != status:
            raise ValueError(f"{label}: expected HTTP {status}, got {actual!r}")
        return actual

    def check(label, actual, expected):
        checked[label] = actual
        if (problem := difference(actual, expected)) is not None:
            failures.append(f"{label}: {problem}")

    def scoped_body(label, response, directory, expected):
        check(label, normalize_paths(response.get("body"), state),
              normalize_paths({"location": {"directory": str(directory)}, "data": expected}, state))

    def drain(predicate):
        deadline = time.monotonic() + 10
        for _ in range(150):
            event = stream.frame(deadline)
            if event is None:
                continue
            events.append(event)
            if predicate(event):
                return event
        raise ValueError("expected MCP event did not arrive")

    def catalog(label, directory, expected):
        wanted = {row["name"] for row in expected}
        for attempt in range(50):
            response = call(f"{label}-poll-{attempt}", scoped(MCP, directory))
            rows = response["body"]["data"]
            if {row["name"] for row in rows} == wanted and all(row["status"]["status"] != "pending" for row in rows):
                scoped_body(label, response, directory, expected)
                return
            time.sleep(0.05)
        raise ValueError(f"{label}: catalog failed to settle: {response!r}")

    def start_turn(label, directory, permission):
        session = "ses_mcp_fixture_" + label
        path = "/api/session/" + session
        call(label + "-session", "/api/session", {"id": session, "title": label, "location": {"directory": str(directory)},
             "model": {"providerID": "fixture", "id": "echo"},
             "permissions": [{"action": TOOL, "resource": "*", "effect": permission}]}, write=True)
        call(label + "-prompt", path + "/prompt", {"id": "msg_mcp_fixture_" + label, "text": TEXT}, write=True)
        return session, path

    def turn(label, directory):
        session, path = start_turn(label, directory, label)
        related = lambda event: event.get("data", {}).get("sessionID") == session
        if label == "ask":
            event = drain(lambda item: related(item) and item["type"] in (ASKED, "session.execution.failed", DONE))
            if event["type"] != ASKED:
                raise ValueError(f"Expected the MCP call to ask for permission, got {event!r}")
            asked = event["data"]
            expected = {"id": asked["id"], "sessionID": session, "action": TOOL, "resources": ["*"], "save": ["*"],
                        "metadata": {"input": INPUT}, "source": {"type": "tool", "messageID": asked["source"]["messageID"], "id": CALL}}
            check("permission-asked", {**asked, "id": "<request>", "source": {**asked["source"], "messageID": "<assistant>"}},
                  {**expected, "id": "<request>", "source": {**expected["source"], "messageID": "<assistant>"}})
            check("permission-asked-envelope", {"scoped": event.get("location") == {"directory": str(directory)},
                                                 "volatile": "durable" not in event}, {"scoped": True, "volatile": True})
            pending = call("permission-list", scoped("/api/permission/request", directory))["body"]
            check("permission-list", pending == {"location": {"directory": str(directory)}, "data": [expected]}, True)
            call("permission-reply", path + "/permission/" + asked["id"] + "/reply", {"decision": "once"}, write=True, status=204)
        call(label + "-wait", f"/api/experimental/session/{session}/wait", write=True, status=204)
        finished = drain(lambda event: related(event) and event["type"].startswith("session.execution.") and
                         event["type"] not in ("session.execution.started",))
        check(label + "-outcome", finished["type"], DONE)
        decisions = [event for event in events if related(event) and event["type"] in (ASKED, REPLIED)]
        check(label + "-permission-order", [event["type"] for event in decisions], [ASKED, REPLIED] if label == "ask" else [])
        if label == "ask" and len(decisions) == 2:
            replied = decisions[-1]
            check("permission-replied", {"linked": replied["data"].get("requestID") == asked["id"],
                                         "reply": replied["data"].get("reply"), "volatile": "durable" not in replied,
                                         "scoped": replied.get("location") == {"directory": str(directory)}},
                  {"linked": True, "reply": "once", "volatile": True, "scoped": True})
        process = [json.loads(line) for line in logs[label].read_text().splitlines()]
        report.setdefault("mcp_jsonl", {})[label] = process
        cwd = directory / "legacy-cwd" if label == "ask" else directory
        check(label + "-one-scoped-child", [(row["method"], row["cwd"] == str(cwd), row["pid"] == process[0]["pid"]) for row in process],
              [("initialize", True, True), ("tools/call", True, True)])
        check(label + "-input", [row.get("arguments") for row in process if row["method"] == "tools/call"], [INPUT])
        results = [message for response in provider_requests[label] for message in response["messages"] if message["role"] == "tool"]
        expected_result = [{"role": "tool", "tool_call_id": CALL, "content": label + ":" + INPUT["text"]}]
        check(label + "-provider-result", results, expected_result)

    def reload_turn(directory):
        session, path = start_turn("reload", directory, "ask")
        related = lambda event: event.get("data", {}).get("sessionID") == session
        asked = drain(lambda event: related(event) and event["type"] == ASKED)
        child_log = logs["ask"]
        before = len(child_log.read_text().splitlines())
        call("reload-while-waiting-for-permission", "/api/location/reload", write=True, status=204)
        call("reload-turn-wait", f"/api/experimental/session/{session}/wait", write=True, status=204)
        finished = drain(lambda event: related(event) and event["type"] in (DONE, "session.execution.failed"))
        check("reload-turn-outcome", finished["type"], DONE)
        scoped_shutdown = lambda event: event["type"] == "location.shutdown" and event.get("location") == {"directory": str(directory)}
        shutdown = next((event for event in events if scoped_shutdown(event)), None) or drain(scoped_shutdown)
        shutdown_index = events.index(shutdown)
        rejected = [event for event in events[:shutdown_index] if event["type"] == REPLIED and related(event)]
        check("reload-rejects-before-shutdown", [(event.get("location"), event["data"]["requestID"], event["data"]["reply"])
              for event in rejected], [(None, asked["data"]["id"], "reject")])
        tool_fault = {"type": "aborted", "message": "Interaction cancelled because the location shut down"}
        step_fault = {"type": "aborted", "message": "Step interrupted"}
        check("reload-tool-failure", [event["data"]["error"] for event in events
              if related(event) and event["type"] == "session.tool.failed"], [tool_fault])
        check("reload-step-failure", [(event["data"]["error"], event["data"].get("rawFinish")) for event in events
              if related(event) and event["type"] == "session.step.failed"], [(step_fault, "tool_calls")])
        history = call("reload-turn-history", path + "/message?order=asc")["body"]["data"]
        steps = [row for row in history if row["type"] == "assistant"]
        check("reload-turn-durable-steps", [(row["finish"], row.get("error")) for row in steps],
              [("error", step_fault), ("stop", None)])
        check("reload-turn-durable-tool", [part["state"].get("error") for row in steps[:1]
              for part in row["content"] if part["type"] == "tool"], [tool_fault])
        children = [json.loads(line) for line in child_log.read_text().splitlines()]
        check("reload-turn-replaces-child-without-dispatch", [(row["method"], row["pid"] != children[0]["pid"])
              for row in children[before:]], [("initialize", True)])

    with model_provider() as (origin, provider_requests):
        report["provider_requests"] = provider_requests
        for label, directory in configured_locations.items():
            python = str(Path(sys.executable).resolve())
            local = {"type": "local", "protocol": "legacy", "pool": False, "codemode": False}
            servers = {"fixture": {**local, "command": [python, str(ECHO), label, str(logs[label])]}}
            if label == "ask":
                servers["disabled"] = {**local, "disabled": True, "command": [str(state / "never-executed")]}
            if label != "allow":
                servers["resources"] = {**local, "command": [python, str(shim)]}
            config = {
                "model": "fixture/echo",
                "providers": {"fixture": {
                    "package": "@opencode/ai/providers/openai-compatible",
                    "settings": {"baseURL": origin + "/" + label + "/v1", "apiKey": "fixture"},
                    "models": {"echo": {"name": "Echo", "capabilities": {"tools": True, "input": ["text"], "output": ["text"]},
                                       "limit": {"context": 32768, "output": 4096}}},
                }},
                "mcp": {"servers": servers},
            }
            if label == "denied":
                config["policies"] = [{"action": "mcp.use", "resource": "fixture", "effect": "deny"}]
            if label == "ask":
                (directory / "legacy-cwd").mkdir()
                native_provider = config.pop("providers")["fixture"]
                config["provider"] = {"fixture": {
                    "npm": "@ai-sdk/openai-compatible", "options": native_provider["settings"],
                    "models": {"echo": {"name": "Echo", "tool_call": True,
                                        "limit": native_provider["models"]["echo"]["limit"]}},
                }}
                config["experimental"] = {"mcp_timeout": 12000}
                config["policies"] = [{"action": "mcp.use", "resource": "remote", "effect": "deny"}]
                config["mcp"] = {
                    "fixture": {"type": "local", "command": servers["fixture"]["command"], "cwd": "legacy-cwd",
                                "enabled": True, "timeout": 6000, "codemode": False},
                    "disabled": {"type": "local", "enabled": False, "command": [str(state / "never-executed")]},
                    "remote": {"type": "remote", "url": "http://127.0.0.1:1/mcp", "enabled": False,
                               "oauth": {"clientId": "fixture-client", "client_secret": "fixture-secret",
                                         "callbackPort": 19093, "scope": "fixture"}},
                    "resources": {"type": "local", "enabled": False, "command": [str(state / "never-executed")]},
                    "servers": {"resources": servers["resources"]},
                }
            (directory / "opencode.json").write_text(json.dumps(config))
        ask_config = locations["ask"] / "opencode.json"
        ask_original = ask_config.read_bytes()
        with server(daemon, state, workspace, env) as (port, _pid, _ready), ExitStack() as stack:
            types = (STATUS, RESOURCES, ASKED, REPLIED, DONE, "session.execution.failed", "location.shutdown",
                     "session.tool.failed", "session.step.failed")
            stream = Stream(stack, port, "native MCP", query=urlencode([("types", kind) for kind in types]))
            report["raw_frames"] = stream.frames
            scoped_body("empty-inventory", call("empty-inventory", MCP), workspace, [])
            scoped_body("empty-resources", call("empty-resources", RESOURCE), workspace, EMPTY_RESOURCES)
            missing = state / "Missing location λ"
            invalid = {"_tag": "InvalidRequestError", "kind": "Query", "message": 'Expected object\n  at ["location"]'}
            for label, path in (("inventory", MCP), ("resources", RESOURCE)):
                for suffix, auth in (("anonymous", None), ("wrong-auth", "Basic " + credential(password="wrong"))):
                    name = label + "-" + suffix
                    check(name, call(name, scoped(path, missing), authorization=auth, status=401), AUTH_REQUIRED)
                response = call(label + "-missing", scoped(path, missing), status=404)
                expected = {"_tag": "LocationNotFoundError", "location": {"directory": str(missing)}, "message": f"Location not found: {missing}"}
                check(label + "-missing", response.get("body") == expected, True)
                name = label + "-invalid-query"
                check(name, call(name, path + "?location=relative", status=400).get("body"), invalid)
            echo_connected = {"name": "fixture", "status": {"status": "connected"}}
            for label, directory in locations.items():
                statuses = [echo_connected] if label == "allow" else [
                    {"name": "disabled", "status": {"status": "disabled"}}, echo_connected,
                    {"name": "resources", "status": {"status": "connected"}, "title": "Fixture resources"},
                ]
                catalog(label + "-inventory", directory, statuses)
                event = drain(lambda event: event["type"] == STATUS and event["data"]["server"] == "fixture"
                              and event.get("location", {}).get("directory") == str(directory))
                check(label + "-status-event", {"data": event["data"], "volatile": "durable" not in event},
                      {"data": {"server": "fixture"}, "volatile": True})
                scoped_body(label + "-resources", call(label + "-resources", scoped(RESOURCE, directory)), directory,
                            RESOURCE_ROWS if label == "ask" else EMPTY_RESOURCES)
                turn(label, directory)
            resource_event = next((event for event in events if event["type"] == RESOURCES and event["data"] == {"server": "resources"}
                                   and event.get("location", {}).get("directory") == str(locations["ask"])), None)
            check("resource-event", resource_event is not None and "durable" not in resource_event, True)
            check("distinct-echo-processes", len({rows[0]["pid"] for rows in report["mcp_jsonl"].values()}), 2)
            reload_turn(locations["ask"])
            # A connected control server proves this scope finished loading.
            catalog("managed-deny-inventory", denied, [
                {"name": "resources", "status": {"status": "connected"}, "title": "Fixture resources"},
            ])
            records = call("legacy-config", scoped("/api/config", locations["ask"]))["body"]
            migrated = next(row["info"]["mcp"] for row in records if row.get("path") == str(ask_config))
            check("legacy-config-timeout", migrated.get("timeout"), {"catalog": 12000, "execution": 12000})
            normalized, original = migrated.get("servers", {}), json.loads(ask_original)["mcp"]
            check("legacy-local-settings", normalized.get("fixture"), {
                "type": "local", "command": original["fixture"]["command"], "cwd": "legacy-cwd", "disabled": False, "codemode": False,
                "timeout": {phase: 6000 for phase in ("startup", "catalog", "execution")},
            })
            check("legacy-remote-settings", normalized.get("remote"), {
                "type": "remote", "url": "http://127.0.0.1:1/mcp", "disabled": True,
                "oauth": {"client_id": "fixture-client", "client_secret": "fixture-secret",
                          "callback_port": 19093, "scope": "fixture"},
            })
            check("native-server-wins", normalized.get("resources"), original["servers"]["resources"])

            main = locations["allow"]
            configured = json.loads((main / "opencode.json").read_text())["mcp"]["servers"]["fixture"]
            for label, entry, expected in (
                ("without-type", {"disabled": True, "codemode": False}, echo_connected),
                ("without-command", {"type": "local", "disabled": True}, echo_connected),
                ("disabled-override", {**configured, "disabled": True}, {"name": "fixture", "status": {"status": "disabled"}}),
            ):
                directory = main / label
                directory.mkdir()
                overlay = directory / "opencode.json"
                overlay.write_text(json.dumps({"mcp": {"servers": {"fixture": entry}}}))
                catalog("layered-" + label, directory, [expected])
                documents = call("layered-config-" + label, scoped("/api/config", directory))["body"]
                info = next((row.get("info", {}) for row in documents if row.get("path") == str(overlay)), {})
                check("layered-config-" + label, "mcp" in info, label == "disabled-override")
        check("managed-deny-no-child-log", not logs["denied"].exists(), True)
        check("legacy-source-unchanged", ask_config.read_bytes() == ask_original, True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--candidate-config", type=Path)
    parser.add_argument("--stock-control", action="store_true")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.stock_control:
        if args.candidate or args.candidate_config:
            parser.error("--stock-control cannot be combined with a candidate")
    elif not args.candidate or not args.candidate_config:
        parser.error("--candidate and --candidate-config are required without --stock-control")
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-mcp-") as temporary:
        root = Path(temporary).resolve()
        oracle = select_daemon(args.oracle, None, root)
        candidate = oracle if args.stock_control else select_daemon(args.candidate, args.candidate_config, root)
        for label, daemon in (("oracle", oracle), ("candidate", candidate)):
            report = results[label] = daemon.evidence()
            try:
                collect(daemon, root / label, report)
            except (OSError, ValueError, KeyError, TypeError, http.client.HTTPException) as error:
                failures.append(f"{label}: {error}")
            failures.extend(f"{label}: {problem}" for problem in report.get("expectation_failures", []))
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "echo_sha256": sha256(ECHO), "failures": failures,
        "comparison": "Both sides verify the same settled scoped wire state and permission behavior. Poll counts, IDs, paths and other runtime details remain in raw evidence.",
    }, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 MCP fixture passed {len(results['oracle']['checked'])} paired assertions. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
