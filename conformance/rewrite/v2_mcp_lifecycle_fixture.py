#!/usr/bin/env python3
"""Compare native V2 MCP mutation routes with the pinned OpenCode release."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, closing
import http.client
import json
from pathlib import Path
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from capture import sha256
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, git, initialize_repository, prepare, request, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import EVENT_ID, Stream
from v2_mcp_fixture import ECHO, MCP, RESOURCES, STATUS, scoped
from v2_session_reads_fixture import AUTH_REQUIRED, BASIC, difference, response
from v2_session_write_fixture import post
from v2_skill_mcp_fixture import retained_mcp_skills


EXPERIMENTAL = "/api/experimental/mcp/"
EMPTY = {"status": 204, "media_type": None}
# Delay only the handshake, leaving the actual MCP server unchanged.
DELAYED_ECHO = "import runpy,sys,time; time.sleep(0.65); sys.argv=sys.argv[1:]; runpy.run_path(sys.argv[0], run_name='__main__')"


def send(port, path, method, payload=None, auth=BASIC):
    if payload is None:
        return request(port, path, auth, method=method)
    headers = {"Accept": "application/json", "Content-Type": "application/json"}
    if auth is not None:
        headers["Authorization"] = auth
    wire = payload if isinstance(payload, str) else json.dumps(payload)
    with closing(http.client.HTTPConnection(HOST, port, timeout=12)) as conn:
        conn.request(method, path, wire, headers)
        reply = conn.getresponse()
        result = {"status": reply.status,
                  "media_type": reply.headers.get_content_type() if reply.getheader("Content-Type") else None}
        if challenge := reply.getheader("WWW-Authenticate"):
            result["www_authenticate"] = challenge
        if raw := reply.read():
            if reply.status == 401:
                result["wire_body"] = raw.decode()
            result["body"] = json.loads(raw) if result["media_type"] == "application/json" else raw.decode()
        return result


def collect(daemon, state, report):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    target = state / "MCP scope λ"
    initialize_repository(target, env)
    git(target, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", "MCP lifecycle scope")
    relative = target / "child cwd + λ"
    relative.mkdir()
    logs = {name: state / f"{name}.jsonl" for name in ("configured", "replacement", "dynamic")}

    def config(name, *, disabled=False, delay=False):
        command = [sys.executable, *(["-c", DELAYED_ECHO] if delay else []), str(ECHO), name, str(logs[name])]
        spec = {"type": "local", "protocol": "legacy", "pool": False, "codemode": False, "command": command}
        if delay:
            spec["cwd"] = relative.name
        if disabled:
            spec["disabled"] = True
        return spec

    config_file = target / "opencode.json"
    original = json.dumps({"mcp": {"servers": {"configured": config("configured")}}})
    config_file.write_text(original)
    checked, observed, failures = {}, {}, []
    report.update(checked=checked, http=observed, expectation_failures=failures, child_logs={})

    def check(label, actual, expected):
        checked[label] = actual
        if (problem := difference(actual, expected)) is not None:
            failures.append(f"{label}: {problem}")

    retained = state / "MCP retained skill λ"
    initialize_repository(retained, env)
    skill_outage, skill_restart = retained_mcp_skills(retained, check)

    def call(label, method, name, body=None, *, path=None, auth=BASIC):
        route = path or scoped(EXPERIMENTAL + name, target)
        result = send(port, route, method, body, auth)
        observed[label] = {"method": method, "path": route, "payload": body, **result}
        return result

    def inventory(label, **states):
        expected = [{"name": name, "status": {"status": status}} for name, status in sorted(states.items())]
        for attempt in range(50):
            actual = request(port, scoped(MCP, target), BASIC)
            observed[f"{label}-{attempt}"] = actual
            if actual.get("body", {}).get("data") == expected:
                break
            time.sleep(0.06)
        check(label, actual, response({"location": {"directory": str(target)}, "data": expected}))

    def events(label, name, *expected):
        marker = "ses_mcp_lifecycle_" + label.replace("-", "_")
        sent = post(port, "/api/session", {"id": marker, "title": marker, "location": {"directory": str(target)}})
        if sent.get("status") != 200:
            raise ValueError(f"{label}: could not send SSE marker: {sent!r}")
        seen = []
        deadline = time.monotonic() + 8
        for _ in range(60):
            if (event := stream.frame(deadline)) is None:
                continue
            if event["type"] == "session.created" and event.get("data", {}).get("sessionID") == marker:
                check(label + "-events", seen, list(expected))
                return
            check(f"{label}-envelope-{len(seen)}", (
                set(event) == {"id", "created", "type", "location", "data"}
                and EVENT_ID.fullmatch(event.get("id", "")) is not None
                and type(event.get("created")) is int
                and event.get("location") == {"directory": str(target)}
                and event.get("data") == {"server": name}
            ), True)
            seen.append(event["type"])
        raise ValueError(f"{label}: no SSE marker")

    def children(label, **counts):
        for name, count in counts.items():
            rows = [json.loads(line) for line in logs[name].read_text().splitlines()] if logs[name].exists() else []
            report["child_logs"][name] = rows
            cwd = str(relative if name == "dynamic" else target)
            check(label + "-" + name, [(row["method"], row["cwd"]) for row in rows], [("initialize", cwd)] * count)
            check(label + "-" + name + "-unique-pids", len({row["pid"] for row in rows}), count)

    def put(label, name, spec, **extra):
        check(label, call(label, "PUT", name, {"config": spec, **extra}), EMPTY)

    def missing(name):
        return response({"_tag": "McpServerNotFoundError", "server": name,
                         "message": f"MCP server not found: {name}"}, 404)

    with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
        filters = urlencode([("types", kind) for kind in (STATUS, RESOURCES, "session.created")])
        stream = Stream(stack, port, "MCP lifecycle", query=filters)
        report["raw_frames"] = stream.frames
        inventory("configured-at-start", configured="connected")
        events("configured-at-start", "configured", STATUS, RESOURCES, STATUS)
        absent = state / "missing"
        absent_route = scoped(EXPERIMENTAL + "dynamic", absent)
        check("auth-before-location-and-payload", call("auth", "PUT", "", "{", path=absent_route, auth=None), AUTH_REQUIRED)
        check("missing-location", call("location", "DELETE", "", path=absent_route), response({
            "_tag": "LocationNotFoundError", "location": {"directory": str(absent)}, "message": f"Location not found: {absent}",
        }, 404))
        for method, suffix in (("DELETE", ""), ("POST", "/connect"), ("POST", "/disconnect")):
            label = "missing" + (suffix or "/delete")
            check(label, call(label, method, "missing" + suffix), missing("missing"))
        for label, body, message in (
            ("missing-config", {}, 'Missing key\n  at ["config"]'),
            ("invalid-json", "{", "Expected a valid JSON body"),
            ("invalid-command", {"config": {"type": "local", "command": [1]}}, 'Expected string\n  at ["config"]["command"][0]'),
        ):
            check(label, call(label, "PUT", "dynamic", body),
                  response({"_tag": "InvalidRequestError", "message": message, "kind": "Payload"}, 400))
        events("invalid-requests", None)
        literal = "%2F"
        encoded = quote(literal, safe="")
        put("encoded-name", encoded, config("dynamic", disabled=True))
        inventory("encoded-name-settled", **{literal: "disabled", "configured": "connected"})
        events("encoded-name", literal, STATUS)
        check("encoded-name-delete", call("encoded-name-delete", "DELETE", encoded), EMPTY)
        events("encoded-name-delete", literal, STATUS)

        dynamic = config("dynamic", delay=True)
        with ThreadPoolExecutor(max_workers=1) as worker:
            mutation = worker.submit(call, "put", "PUT", "dynamic",
                                     {"config": {**dynamic, "ignored": True}, "ignored": True})
            saw_pending = False
            for attempt in range(50):
                seen = request(port, scoped(MCP, target), BASIC)
                observed[f"pending-{attempt}"] = seen
                if any(row["name"] == "dynamic" and row["status"]["status"] == "pending"
                       for row in seen.get("body", {}).get("data", [])):
                    saw_pending = not mutation.done()
                    break
                if mutation.done():
                    break
                time.sleep(0.025)
            check("put-observed-pending-before-response", saw_pending, True)
            check("put", mutation.result(), EMPTY)
        inventory("put-settled", configured="connected", dynamic="connected")
        events("put", "dynamic", STATUS, RESOURCES, STATUS)
        check("other-scope-empty", request(port, scoped(MCP, workspace), BASIC),
              response({"location": {"directory": str(workspace)}, "data": []}))
        put("identical", "dynamic", dynamic)
        events("identical", "dynamic")
        children("identical", configured=1, dynamic=1)

        for label, suffix, status, sequence in (
            ("disconnect", "disconnect", "disabled", (RESOURCES, STATUS)),
            ("disconnect-again", "disconnect", "disabled", (STATUS,)),
            ("connect", "connect", "connected", (STATUS, RESOURCES, STATUS)),
            ("connect-again", "connect", "connected", (RESOURCES, STATUS, RESOURCES, STATUS)),
        ):
            check(label, call(label, "POST", "dynamic/" + suffix), EMPTY)
            inventory(label + "-settled", configured="connected", dynamic=status)
            events(label, "dynamic", *sequence)
        children("reconnect", dynamic=3)

        put("replace", "configured", config("replacement", disabled=True))
        inventory("replace-settled", configured="disabled", dynamic="connected")
        events("replace", "configured", RESOURCES, STATUS)
        children("disabled-replacement", configured=1, replacement=0)
        check("connect-replacement", call("connect-replacement", "POST", "configured/connect"), EMPTY)
        events("connect-replacement", "configured", STATUS, RESOURCES, STATUS)
        children("connected-replacement", configured=1, replacement=1)
        check("delete", call("delete", "DELETE", "configured"), EMPTY)
        inventory("delete-settled", dynamic="connected")
        events("delete", "configured", RESOURCES, STATUS)
        check("delete-again", call("delete-again", "DELETE", "configured"), missing("configured"))
        check("file-before-restart", config_file.read_text(), original)
        skill_outage(port)

    with server(daemon, state, workspace, env) as (port, _, _):
        inventory("after-restart", configured="connected")
        children("after-restart", configured=2, replacement=1, dynamic=3)
        check("file-after-restart", config_file.read_text(), original)
        skill_restart(port)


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
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-mcp-lifecycle-") as temporary:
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
    args.output.write_text(json.dumps({**results, "echo_sha256": sha256(ECHO), "failures": failures},
                                     ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 MCP lifecycle fixture passed {len(results['oracle']['checked'])} paired assertions. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
