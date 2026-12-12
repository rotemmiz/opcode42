#!/usr/bin/env python3
"""Verify native V2 location inventory, eviction, and reload against OpenCode 2.4.5."""

import argparse
from contextlib import ExitStack
import http.client
import json
import os
from pathlib import Path
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import prepare, request, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import EVENT_ID, Stream
from v2_mcp_fixture import ECHO, MCP, scoped
from v2_mcp_lifecycle_fixture import EMPTY
from v2_session_reads_fixture import AUTH_REQUIRED, BASIC, difference, response
from v2_session_write_fixture import payload_data, post


DEBUG = "/api/debug/location"
RELOAD = "/api/location/reload"
SHUTDOWN = "location.shutdown"
FORM_CANCELLED = "form.cancelled"
PERMISSION_REPLIED = "permission.replied"


def collect(daemon, state, report):
    env = isolated_environment(state)
    main, *_ = prepare(state, env)
    secondary = state / "secondary λ"
    secondary.mkdir()
    alias = state / "alias"
    alias.symlink_to(main, target_is_directory=True)
    absent = state / "absent"
    log = state / "mcp.jsonl"
    config = {
        "permissions": [{"action": "read", "resource": "*", "effect": "ask"}],
        "mcp": {"servers": {"fixture": {
            "type": "local", "protocol": "legacy", "pool": False, "codemode": False,
            "command": [sys.executable, str(ECHO), "location", str(log)],
        }}},
    }
    (secondary / "opencode.json").write_text(json.dumps(config))
    checked, observed, failures = {}, {}, []
    report.update(checked=checked, http=observed, expectation_failures=failures)

    def check(label, actual, expected):
        checked[label] = actual
        if (problem := difference(actual, expected)) is not None:
            failures.append(f"{label}: {problem}")

    def call(label, method, path, body=None, *, auth=BASIC, headers=None):
        actual = (post(port, path, body, auth) if body is not None
                  else request(port, path, auth, headers, method))
        observed[label] = {"method": method, "path": path, **actual}
        return actual

    def inventory(label, *directories):
        check(label, call(label, "GET", DEBUG), response([{"directory": str(path)} for path in directories]))

    def events(label):
        marker = f"ses_lifecycle_{label}"
        created = call("marker-" + label, "POST", "/api/session", {"id": marker, "location": {"directory": str(main)}})
        if created.get("status") != 200:
            raise ValueError(f"{label}: SSE marker failed: {created!r}")
        seen = []
        deadline = time.monotonic() + 5
        for _ in range(80):
            event = stream.frame(deadline)
            if event is None:
                continue
            if event["type"] == "session.created":
                if event["data"].get("sessionID") == marker:
                    return seen
                continue
            check(f"{label}-event-envelope-{len(seen)}", (
                set(event) - {"location"} == {"id", "created", "type", "data"}
                and EVENT_ID.fullmatch(event["id"]) is not None
                and type(event.get("created")) is int
            ), True)
            seen.append({key: event[key] for key in ("type", "location", "data") if key in event})
        raise ValueError(f"{label}: missing SSE marker")

    def shutdown(directory):
        return {"type": SHUTDOWN, "location": {"directory": str(directory)}, "data": {}}

    def boot_mcp(label):
        expected = [{"name": "fixture", "status": {"status": "connected"}}]
        for _ in range(50):
            reply = call(label, "GET", scoped(MCP, secondary))
            if payload_data(reply) == expected:
                break
            time.sleep(0.08)
        check(label, reply, response({"location": {"directory": str(secondary)}, "data": expected}))
        records = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
        report["mcp_children"] = records
        return [row["pid"] for row in records]

    def process_exited(pid):
        for _ in range(50):
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return True
            time.sleep(0.04)
        return False

    with server(daemon, state, main, env) as (port, _, _), ExitStack() as stack:
        inventory("cold-inventory")
        for method, route in (("GET", DEBUG), ("DELETE", DEBUG), ("POST", RELOAD)):
            label = f"auth-{method.lower()}"
            check(label, call(label, method, route + "?location=invalid", auth=None), AUTH_REQUIRED)
        check("reload-cold", call("reload-cold", "POST", RELOAD), EMPTY)
        inventory("reload-does-not-load-default")
        filters = urlencode([("types", kind) for kind in (SHUTDOWN, FORM_CANCELLED, PERMISSION_REPLIED, "session.created")])
        stream = Stream(stack, port, "location lifecycle", query=filters)
        report["raw_frames"] = stream.frames
        inventory("sse-does-not-load-location")
        check("load-default", call("load-default", "GET", "/api/location")["status"], 200)
        first = boot_mcp("boot-secondary")
        check("initial-child-count", len(first), 1)
        check("load-lexical-alias", call("load-lexical-alias", "GET", scoped("/api/location", alias))["status"], 200)
        inventory("distinct-location-keys", main, secondary, alias)
        check("list-ignores-location-query", call("list-ignores-location-query", "GET", DEBUG + "?location=invalid"),
              response([{"directory": str(path)} for path in (main, secondary, alias)]))
        check("evict-scalar-query", call("evict-scalar-query", "DELETE", DEBUG + "?location=invalid"), response({
            "_tag": "InvalidRequestError", "message": 'Expected object\n  at ["location"]', "kind": "Query",
        }, 400))
        check("evict-absent", call("evict-absent", "DELETE", scoped(DEBUG, absent)), EMPTY)
        check("evict-absent-silent", events("absent"), [])
        lexical_alias = str(secondary / ".." / "alias") + "/"
        check("evict-normalized-alias", call("evict-normalized-alias", "DELETE", scoped(DEBUG, lexical_alias)), EMPTY)
        check("alias-shutdown", events("alias"), [shutdown(alias)])
        inventory("remaining-after-alias", main, secondary)
        terminal = payload_data(call("open-standard-pty", "POST", scoped("/api/pty", secondary), {
            "command": "/bin/sh", "args": ["-c", "exec sleep 120"],
        }))
        shell = payload_data(call("start-direct-shell", "POST", scoped("/api/shell", secondary), {
            "command": "exec sleep 120",
        }))
        if not terminal or not shell:
            raise ValueError("could not start both location processes")
        check("evict-secondary-by-header", call("evict-secondary-by-header", "DELETE", DEBUG,
              headers={"X-Opencode-Directory": quote(str(secondary))}), EMPTY)
        check("secondary-shutdown", events("secondary"), [shutdown(secondary)])
        inventory("remaining-after-secondary", main)
        if first:
            check("evicted-child-exited", process_exited(first[0]), True)
        check("evicted-standard-pty-exited", process_exited(terminal["pid"]), True)
        check("evicted-standard-pty-missing", call("read-evicted-standard-pty", "GET",
              scoped("/api/pty/" + terminal["id"], secondary))["status"], 404)
        shell_route = scoped("/api/shell/" + shell["id"], secondary)
        shell_after = payload_data(call("read-direct-shell-after-eviction", "GET", shell_route)) or {}
        check("direct-shell-survives-eviction", (shell_after.get("pid"), shell_after.get("status")),
              (shell["pid"], "running"))
        check("cleanup-direct-shell", call("cleanup-direct-shell", "DELETE", shell_route), EMPTY)
        second = boot_mcp("reboot-secondary")
        check("eviction-replaces-child", (len(second), len(set(second))), (2, 2))

        session_id, form_id, permission_id = "ses_lifecycle_decisions", "frm_lifecycle_pending", "per_lifecycle_pending"
        session = "/api/session/" + session_id
        title = "Location lifecycle retains the session"
        create = {"id": session_id, "title": title, "location": {"directory": str(secondary)}}
        check("create-durable-session", call("create-durable-session", "POST", "/api/session", create)["status"], 200)
        check("pending-form", call("pending-form", "POST", session + "/form", {
            "id": form_id, "title": "Pending decision", "fields": [{"key": "ok", "title": "Approve", "type": "boolean"}],
        })["status"], 200)
        check("pending-permission", call("pending-permission", "POST", session + "/permission", {
            "id": permission_id, "action": "read", "resources": ["fixture.txt"], "save": ["fixture.txt"],
        })["status"], 200)
        check("reload", call("reload", "POST", RELOAD + "?location=ignored"), EMPTY)
        lifecycle = events("reload")
        check("reload-shutdown-keys", sorted(event["location"]["directory"] for event in lifecycle if event["type"] == SHUTDOWN),
              sorted((str(main), str(secondary))))
        secondary_shutdown = next((i for i, event in enumerate(lifecycle) if event == shutdown(secondary)), len(lifecycle))
        cancelled = [event for event in lifecycle[:secondary_shutdown] if event["type"] != SHUTDOWN]
        check("reload-cancels-pending-decisions-first", sorted(cancelled, key=lambda event: event["type"]), [
            {"type": FORM_CANCELLED, "data": {"id": form_id, "sessionID": session_id}},
            {"type": PERMISSION_REPLIED, "data": {"requestID": permission_id, "sessionID": session_id, "reply": "reject"}},
        ])
        for decision, path in (("form", "/form/" + form_id), ("permission", "/permission/" + permission_id)):
            label = f"reload-clears-{decision}"
            check(label, call(label, "GET", session + path)["status"], 404)
        inventory("rebuilt-location-keys", main, secondary)
        if second:
            check("reloaded-child-exited", process_exited(second[-1]), True)
        third = boot_mcp("reloaded-secondary")
        check("reload-replaces-child", (len(third), len(set(third))), (3, 3))
        saved = payload_data(call("read-durable-session", "GET", session)) or {}
        check("durable-session-survives", (saved.get("id"), saved.get("title")), (session_id, title))

        removed = state / "removed"
        removed.mkdir()
        check("load-before-directory-removal", call("load-before-directory-removal", "GET",
              scoped("/api/config", removed))["status"], 200)
        removed.rmdir()
        missing = call("reload-with-removed-directory", "POST", RELOAD)
        check("reload-with-removed-directory-status", missing.get("status"), 503)
        problem = missing.get("body") or {}
        message = problem.get("message", "")
        check("reload-with-removed-directory-error", (problem.get("_tag"), problem.get("service"),
              "directory not found:" in message.casefold() and str(removed) in message),
              ("ServiceUnavailableError", "location", True))
        inventory("failed-location-removed", main, secondary)
        fourth = boot_mcp("healthy-location-rebuilt")
        check("reload-error-keeps-healthy-replacement", (len(fourth), len(set(fourth))), (4, 4))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--candidate-config", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if bool(args.candidate) != bool(args.candidate_config):
        parser.error("--candidate and --candidate-config must be supplied together")
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-location-lifecycle-") as temporary:
        root = Path(temporary).resolve()
        sources = [("oracle", args.oracle, None)]
        if args.candidate:
            sources.append(("candidate", args.candidate, args.candidate_config))
        for label, archive, settings in sources:
            daemon = select_daemon(archive, settings, root)
            report = results[label] = daemon.evidence()
            try:
                collect(daemon, root / label, report)
            except (OSError, ValueError, KeyError, TypeError, RuntimeError, http.client.HTTPException) as error:
                failures.append(f"{label}: {error}")
            failures.extend(f"{label}: {problem}" for problem in report.get("expectation_failures", []))
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 location lifecycle fixture passed {len(results['oracle']['checked'])} assertions per daemon. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
