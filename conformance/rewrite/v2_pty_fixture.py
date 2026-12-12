#!/usr/bin/env python3
"""Pair standard PTY lifecycle, tickets, and socket replay against OpenCode V2."""

import argparse
from contextlib import ExitStack, closing
import difflib
import http.client
import json
from pathlib import Path
import re
from shlex import quote as shell_quote
import subprocess
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_event_filters import read_event
from released_process_fixture import go_tui_check, isolated_environment
from v2_bootstrap_fixture import HOST, PASSWORD, credential, prepare, server
from v2_daemon import select_daemon

API = "/api/pty"
CREATED, UPDATED, EXITED, DELETED = ("pty.created", "pty.updated", "pty.exited", "pty.deleted")
SHELL = "/bin/sh"


def route(path=API, directory=None):
    return path if directory is None else path + "?" + urlencode({"location[directory]": str(directory)})


def expect(condition, message):
    if not condition:
        raise RuntimeError(message)


def wait_file(path, expected):
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        if path.is_file() and path.read_text().strip() == expected:
            return
        time.sleep(0.02)
    raise RuntimeError(f"{path.name} did not contain {expected!r}")


def collect(daemon, state, records, check_tui_sdk):
    env = isolated_environment(state)
    env["SHELL"] = SHELL
    env["OPENCODE_CONFIG_CONTENT"] = json.dumps({"shell": SHELL})
    workspace, _, nested, alias, other, _, _ = prepare(state, env)
    names = {str(nested): "<nested>", str(alias): "<alias>", str(other): "<other>", str(workspace): "<workspace>",
             str(state): "<fixture>"}
    dynamic, live = {}, {}

    def record(name, value):
        body = value.get("body") or {}
        if isinstance(body, dict) and body.get("_tag") == "UnknownError":
            ref = body.get("ref", "")
            expect(ref.startswith("err_") and len(ref) > 4, f"{name}: invalid error reference")
            dynamic[ref] = "<error>"
        records[name] = normalize(value, {**dynamic, **names})

    with server(daemon, state, workspace, env) as (port, pid, ready), ExitStack() as stack:
        expect(ready["body"]["pid"] == pid and ready["body"]["version"] == daemon.settings["version"],
               f"fixture did not attach to the expected daemon: {ready!r}")
        connection = stack.enter_context(closing(http.client.HTTPConnection(HOST, port, timeout=8)))
        filters = urlencode([("types", kind) for kind in (CREATED, UPDATED, EXITED, DELETED)])
        connection.request("GET", "/api/event?" + filters,
                           headers={"Authorization": "Basic " + credential(), "Accept": "text/event-stream"})
        events = stack.enter_context(closing(connection.getresponse()))
        expect(events.status == 200 and read_event(events)["type"] == "server.connected", "PTY SSE did not connect")

        def call(name, method="GET", path=API, body=None, *, status=200, user="opencode", headers=None):
            result = probe(port, method, path, user, body, password=PASSWORD, extra_headers=headers)
            if name:
                record(name, result)
            expect(result["status"] == status, f"{name or path}: expected {status}, got {result!r}")
            return result

        def data(*args, **kwargs):
            return call(*args, **kwargs)["body"]["data"]

        def event(name, kind, identifier, directory=None):
            value = read_event(events)
            expect(value.get("type") == kind and "durable" not in value, f"{name}: wrong event {value!r}")
            public = str(directory) if directory is not None else str(workspace)
            expect(value["location"] == {"directory": public}, f"{name}: wrong scope {value!r}")
            key = value.get("id", "")
            expect(key.startswith("evt_") and key not in dynamic and type(value.get("created")) is int,
                   f"{name}: invalid event identity {value!r}")
            payload = value["data"]
            expect((payload.get("id") or payload["info"]["id"]) == identifier, f"{name}: event for wrong PTY")
            dynamic[key] = "<event>"
            record(name, value)
            return payload

        def create(name, body, directory=None):
            result = call(None, "POST", route(directory=directory), body)
            public = str(directory) if directory is not None else str(workspace)
            expect(result["body"]["location"] == {"directory": public}, f"{name}: wrong location {result!r}")
            info = result["body"]["data"]
            identifier = info.get("id", "")
            expect(re.fullmatch(r"pty_[a-zA-Z0-9]+", identifier) and identifier not in live,
                   f"{name}: invalid PTY ID {identifier!r}")
            live[identifier] = directory
            expect(info["status"] == "running" and info["pid"] > 1 and "exitCode" not in info,
                   f"{name}: invalid initial info {info!r}")
            expect(info["title"] == (body.get("title") or "Terminal " + identifier[-4:]),
                   f"{name}: invalid PTY title")
            expect(info["command"] == SHELL and info["args"] == [*body.get("args", []), "-l"],
                   f"{name}: invalid shell or login arguments")
            dynamic[identifier] = f"<pty-{name}>"
            if not body.get("title"):
                dynamic[info["title"]] = "Terminal <suffix>"
            record(name + "-create", result)
            expect(event(name + "-created-event", CREATED, identifier, directory)["info"] == info,
                   f"{name}: created event differs from response")
            return identifier

        def remove(name, identifier):
            directory = live.pop(identifier)
            call(name + "-delete", "DELETE", route(API + "/" + identifier, directory), status=204)
            event(name + "-deleted-event", DELETED, identifier, directory)

        def verify_tickets(identifier):
            path = API + "/" + identifier
            mint, connect = path + "/connect-token", path + "/connect"
            ticket_header = {"X-Opencode-Ticket": "1"}
            foreign = {"Origin": "https://unconfigured.invalid"}
            call("token-anonymous", "POST", mint, user=None, headers=ticket_header, status=401)
            call("token-missing-header", "POST", mint, status=403)
            call("token-wrong-header", "POST", mint, headers={"X-Opencode-Ticket": "2"}, status=403)
            call("token-origin-rejected", "POST", mint, headers={**ticket_header, **foreign}, status=403)
            call("token-invalid-id", "POST", API + "/invalid/connect-token", headers=ticket_header, status=400)
            call("token-other-location", "POST", route(mint, nested), headers=ticket_header, status=404)
            call("connect-anonymous", path=connect, user=None, status=401)
            call("connect-invalid-id", path=API + "/invalid/connect", status=400)
            call("connect-unknown-id", path=API + "/pty_missing/connect", status=404)
            call("connect-no-upgrade", path=connect, status=400)
            call("connect-origin-rejected", path=connect, headers=foreign, status=403)
            call("connect-invalid-ticket", path=connect + "?ticket=fixture-invalid", user=None, status=403)

            minted = call(None, "POST", mint, headers=ticket_header)
            ticket = minted["body"]["data"]["ticket"]
            expect(isinstance(ticket, str) and ticket, "standard PTY ticket is missing")
            expect(minted["body"]["data"]["expires_in"] == 60, "standard PTY ticket lifetime changed")
            expect(minted["body"]["location"] == {"directory": str(workspace)}, "standard PTY ticket has wrong location")
            minted["body"]["data"]["ticket"] = "<ticket>"
            record("token-minted", minted)
            query = {"ticket": ticket}
            call("connect-ticket-other-location", path=connect + "?" + urlencode({**query, "location[directory]": str(nested)}),
                 user=None, status=403)
            ticket_url = connect + "?" + urlencode(query)
            call("connect-ticket-no-upgrade", path=ticket_url, user=None, status=400)
            call("connect-ticket-reuse", path=ticket_url, user=None, status=403)

        try:
            expect(data("initial-list") == [], "fresh daemon had a PTY")
            call("anonymous-list", user=None, status=401)
            call("missing-location", path=route(directory="missing"), status=404)
            call("relative-location", path=route(directory=nested.name))
            call("header-location", headers={"X-Opencode-Directory": quote(str(nested))})
            for label, payload in (
                ("invalid-command", {"command": None}), ("invalid-title", {"title": None}),
                ("invalid-args", {"args": ["-c", 3]}), ("invalid-environment", {"env": {"TEST": 8}}),
                ("null-environment", {"env": None}),
            ):
                call(label, "POST", API, payload, status=400)
            call("missing-executable", "POST", API, {"command": "opcode42-fixture-missing-executable"}, status=500)
            call("invalid-id", path=API + "/invalid", status=400)
            call("missing-location-before-invalid-id", path=route(API + "/invalid", "missing"), status=404)

            identifier = create("default", {"title": ""})
            verify_tickets(identifier)
            remove("default", identifier)
            call("repeat-delete", "DELETE", API + "/" + identifier, status=404)

            command = ("printf '%s:%s\\n' \"$TERM\" \"$OPENCODE_TERMINAL\" > environment; stty size > initial; "
                       "while [ ! -f release ]; do sleep 0.02; done; stty size > final; exit 7")
            identifier = create("natural", {
                "command": SHELL, "args": ["-c", command], "cwd": nested.name, "title": "Oracle terminal",
                "env": {"TERM": "unknown", "OPENCODE_TERMINAL": "fixture"}, "ignored": True,
            })
            path = API + "/" + identifier
            call("wrong-scope-get", path=route(path, nested), status=404)
            call("wrong-scope-delete", "DELETE", route(path, other), status=404)
            expect([item["id"] for item in data("running-list")] == [identifier], "running PTY missing from list")
            call("running-get", path=path)
            wait_file(nested / "environment", "xterm-256color:1")
            wait_file(nested / "initial", "24 80")
            record("child-initial-viewport", {"rows": 24, "cols": 80})
            record("child-terminal-environment", {"TERM": "xterm-256color", "OPENCODE_TERMINAL": "1"})
            for label, size in (
                ("zero", {"rows": 0, "cols": 80}), ("float", {"rows": 1.5, "cols": 80}),
                ("missing", {"cols": 80}), ("null", {"rows": None, "cols": 80}),
                ("unsafe-integer", {"rows": 9007199254740992, "cols": 80}),
            ):
                call("invalid-size-" + label, "PUT", path, {"size": size}, status=400)
            for name, body in (
                ("size-low-bits", {"size": {"rows": 65537, "cols": 93}}),
                ("resize", {"size": {"rows": 31, "cols": 93}, "title": "Resized terminal"}),
                ("empty-title-update", {"title": ""}), ("noop-update", {}),
            ):
                updated = data(name, "PUT", path, body)
                expect(event(name + "-event", UPDATED, identifier)["info"] == updated, name + ": wrong update event")
            (nested / "release").touch()
            expect(event("natural-exited-event", EXITED, identifier)["exitCode"] == 7, "incorrect child exit code")
            wait_file(nested / "final", "31 93")
            record("child-resized-viewport", {"rows": 31, "cols": 93})
            retained = data("finished-get", path=path)
            expect(retained["status"] == "exited" and retained["exitCode"] == 7 and retained["title"] == "Resized terminal",
                   "PTY info lost the completed state")
            expect(data("finished-list") == [retained], "completed PTY missing from list")
            after = data("update-after-exit", "PUT", path, {"title": "Renamed after exit"})
            expect(event("update-after-exit-event", UPDATED, identifier)["info"] == after, "exited update differs")
            remove("natural", identifier)
            call("removed-get", path=path, status=404)

            identifier = create("alias", {"command": SHELL, "args": ["-c", "sleep 30"]}, alias)
            call("alias-does-not-share-target", path=route(API + "/" + identifier, nested), status=404)
            call("alias-owns", path=route(API + "/" + identifier, alias))
            remove("alias", identifier)
            identifier = create("relative", {"command": SHELL, "args": ["-c", "sleep 30"]}, nested.name)
            call("relative-owns", path=route(API + "/" + identifier, nested.name))
            call("relative-does-not-share-absolute", path=route(API + "/" + identifier, nested), status=404)
            remove("relative", identifier)

            working = state / "fallback-cwd"
            identifier = create("home-fallback", {
                "command": SHELL, "args": ["-c", "pwd > " + shell_quote(str(working)) + "; kill -TERM $$"],
                "cwd": "missing",
            })
            expect(event("home-fallback-exit", EXITED, identifier)["exitCode"] == 1, "incorrect signal exit status")
            wait_file(working, str(state))
            record("fallback-process-cwd", {"cwd": str(state)})
            settled = data("home-fallback-get", path=API + "/" + identifier)
            expect(settled["cwd"] == "missing" and settled["exitCode"] == 1, "requested cwd or signal status changed")
            remove("home-fallback", identifier)
            expect(data("last-list") == [], "fixture left a retained PTY")
        finally:
            for identifier, directory in live.items():
                probe(port, "DELETE", route(API + "/" + identifier, directory), "opencode", password=PASSWORD)

        if check_tui_sdk:
            go_tui_check("TestNativePTYAgainstReleasedServer", port, nested, PASSWORD)
            record("tui-ticket-socket-and-replay", {"passed": True, "operations": ["pty.connect.token", "pty.connect"]})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path)
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--candidate-config", type=Path)
    parser.add_argument("--check-tui-sdk", action="store_true", help="also run the Go TUI socket check against each daemon")
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    if bool(args.candidate) != bool(args.candidate_config):
        parser.error("--candidate and --candidate-config must be supplied together")
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-pty-") as temp:
        root = Path(temp).resolve()
        sources = [("oracle", args.oracle, None)]
        if args.candidate:
            sources.append(("candidate", args.candidate, args.candidate_config))
        for label, binary, config in sources:
            daemon = select_daemon(binary, config, root)
            records = {}
            results[label] = {**daemon.evidence(), "observations": records}
            try:
                collect(daemon, root / label, records, args.check_tui_sdk)
            except (RuntimeError, KeyError, OSError, ValueError, http.client.HTTPException, subprocess.SubprocessError) as err:
                failures.append(f"{label}: {err}")
    if "candidate" in results and not failures:
        left, right = (results[label]["observations"] for label in ("oracle", "candidate"))
        for name in sorted(left.keys() | right.keys()):
            if left.get(name) != right.get(name):
                oracle, candidate = (json.dumps(record.get(name), indent=2, sort_keys=True).splitlines()
                                     for record in (left, right))
                diff = difflib.unified_diff(oracle, candidate, fromfile="oracle", tofile="candidate", lineterm="")
                failures.append(name + ":\n" + "\n".join(diff))
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, indent=2, ensure_ascii=False) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"PTY fixture passed {len(results['oracle']['observations'])} observations. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
