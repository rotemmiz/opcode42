#!/usr/bin/env python3
"""Compare direct shell HTTP and SSE behavior against pinned OpenCode V2."""

import argparse
from contextlib import ExitStack, closing
import difflib
import http.client
import json
from pathlib import Path
import re
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_event_filters import read_event
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, PASSWORD, credential, prepare, server
from v2_daemon import select_daemon

API = "/api/shell"
CREATED, EXITED, DELETED = "shell.created", "shell.exited", "shell.deleted"
SHELL = "/bin/sh"


def route(path, directory=None, **query):
    if directory is not None:
        query["location[directory]"] = str(directory)
    return path + ("?" + urlencode(query) if query else "")


def expect(condition, message):
    if not condition:
        raise RuntimeError(message)


def collect(daemon, state, records):
    env = isolated_environment(state)
    env["SHELL"] = SHELL
    env["OPENCODE_CONFIG_CONTENT"] = json.dumps({"shell": SHELL})
    workspace, _, nested, alias, other, _, _ = prepare(state, env)
    paths = {str(nested): "<nested>", str(alias): "<alias>", str(other): "<other>", str(workspace): "<workspace>"}
    dynamic = {}
    live = {}

    def stable(value):
        if isinstance(value, dict):
            return {key: "<timestamp>" if key in ("started", "completed") and type(item) is int else stable(item)
                    for key, item in value.items()}
        if isinstance(value, list):
            return [stable(item) for item in value]
        return value

    def record(name, value):
        records[name] = stable(normalize(value, {**dynamic, **paths, str(state): "<fixture>"}))

    with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
        connection = stack.enter_context(closing(http.client.HTTPConnection(HOST, port, timeout=6)))
        query = urlencode([("types", kind) for kind in (CREATED, EXITED, DELETED)])
        connection.request("GET", "/api/event?" + query,
                           headers={"Authorization": "Basic " + credential(), "Accept": "text/event-stream"})
        events = stack.enter_context(closing(connection.getresponse()))
        expect(events.status == 200 and read_event(events)["type"] == "server.connected", "shell SSE did not connect")
        seen_events = set()

        def call(name, method="GET", path=API, body=None, *, status=200, user="opencode", headers=None, raw=False):
            result = probe(port, method, path, user, body, password=PASSWORD, extra_headers=headers)
            if name:
                record(name, result)
            expect(result["status"] == status, f"{name or path}: expected {status}, got {result!r}")
            return result if raw else result.get("body", {}).get("data")

        def event(name, kind, identifier):
            value = read_event(events)
            expect(value.get("type") == kind and "durable" not in value, f"{name}: wrong event {value!r}")
            key = value.get("id", "")
            expect(key.startswith("evt_") and key not in seen_events and type(value.get("created")) is int,
                   f"{name}: invalid SSE event identity {value!r}")
            seen_events.add(key)
            payload = value["data"]
            expect((payload.get("id") or payload["info"]["id"]) == identifier, f"{name}: event for wrong shell")
            dynamic[key] = "<event>"
            record(name, value)
            return payload

        def create(name, command, directory=None, **options):
            supplied_dir = str(directory) if directory is not None else str(workspace)
            start = route(API, directory)
            result = call(None, "POST", start, {"command": command, **options}, raw=True)
            location, info = result["body"]["location"], result["body"]["data"]
            expect(location == {"directory": supplied_dir}, f"{name}: unexpected response scope {location}")
            identifier = info.get("id", "")
            expect(re.fullmatch(r"sh_[0-9a-zA-Z]+", identifier) and len(identifier) > 3 and identifier not in live,
                   f"{name}: invalid shell ID {identifier!r}")
            live[identifier] = directory
            file = Path(info["file"])
            expect(file.is_absolute() and file.is_relative_to(state) and file.name == identifier + ".out",
                   f"{name}: invalid retained output path {file}")
            expect(info["status"] == "running" and info["shell"] == SHELL and info["pid"] > 1,
                   f"{name}: invalid started process info {info!r}")
            expect(type(info["time"]["started"]) is int and info["time"]["started"] > 0,
                   f"{name}: invalid start time")
            dynamic[str(file)], dynamic[identifier] = "<output-file>", f"<shell-{name}>"
            record(name + "-start", result)
            created = event(name + "-created-event", CREATED, identifier)
            expect(created["info"] == info, f"{name}: shell.created snapshot differs from admission")
            return identifier

        def remove(name, identifier):
            path = route(API + "/" + identifier, live.pop(identifier))
            call(name + "-remove", "DELETE", path, status=204)

        try:
            expect(call("initial-list") == [], "fresh daemon retained shell commands")
            call("anonymous-list", user=None, status=401)
            call("missing-location", path=route(API, "missing"), status=404)
            call("relative-location", path=route(API, nested.name))
            call("location-header", headers={"X-Opencode-Directory": quote(str(nested))})
            for label, body in (
                ("missing-command", {}), ("invalid-command", {"command": None}),
                ("invalid-cwd", {"command": "true", "cwd": None}),
                ("fractional-timeout", {"command": "true", "timeout": 1.5}),
                ("invalid-timeout-type", {"command": "true", "timeout": "1"}),
                ("negative-timeout", {"command": "true", "timeout": -1}),
                ("oversized-timeout", {"command": "true", "timeout": 9007199254740992}),
                ("invalid-metadata", {"command": "true", "metadata": []}),
            ):
                call(label, "POST", API, body, status=400)
            call("missing-cwd", "POST", API, {"command": "true", "cwd": "missing"}, status=503)
            call("relative-default-cwd", "POST", route(API, nested.name), {"command": "true"}, status=503)
            call("invalid-id", path=API + "/bad", status=400)
            call("missing-location-before-invalid-id", path=route(API + "/bad", "missing"), status=404)

            identifier = create("nonzero", "printf 'aλb'; printf c >&2; while [ ! -f release ]; do sleep 0.02; done; printf d; exit 7",
                                cwd=nested.name, metadata={"case": "nonzero", "nested": {"entry": True}}, unknown="ignored")
            path = API + "/" + identifier
            expect([row["id"] for row in call("owner-running-list")] == [identifier], "running shell missing from list")
            expect(call("other-running-list", path=route(API, other)) == [], "shell leaked across locations")
            call("nested-cwd-does-not-own-shell", path=route(path, nested), status=404)
            call("other-scope-get", path=route(path, other), status=404)
            call("other-scope-delete", "DELETE", route(path, other), status=204)
            call("running-info", path=path)
            deadline = time.monotonic() + 5
            while call(None, path=path + "/output")["output"] != "aλbc":
                expect(time.monotonic() < deadline, "held shell did not emit combined output")
                time.sleep(0.02)
            call("output-start", path=path + "/output")
            call("output-before-partial-rune", path=route(path + "/output", limit=2))
            call("output-complete-rune", path=route(path + "/output", cursor=1, limit=1))
            call("output-interior-cursor", path=route(path + "/output", cursor=2, limit=1))
            call("output-zero-limit", path=route(path + "/output", cursor=2, limit=0))
            call("output-past-end", path=route(path + "/output", cursor=10000))
            for query in ("cursor=", "cursor=0x2", "cursor=1.", "cursor=+1", "cursor=1.5",
                          "cursor=-1", "cursor=9007199254740992", "cursor=1&cursor=2", "limit=1&limit=2"):
                call("invalid-output-" + query, path=path + "/output?" + query, status=400)
            call("output-decimal-exponent", path=route(path + "/output", cursor="1e0", limit="+2"))
            call("missing-location-before-invalid-cursor", path=route(path + "/output", "missing", cursor="1.5"), status=404)
            (nested / "release").touch()
            expect(event("nonzero-exited-event", EXITED, identifier)["exit"] == 7, "nonzero exit was not retained")
            settled = call("completed-info", path=path)
            expect(settled["status"] == "exited" and settled["exit"] == 7 and
                   settled["time"]["completed"] >= settled["time"]["started"], f"invalid completed info {settled!r}")
            expect(call("completed-running-list") == [], "completed shell remains in running list")
            expect(call("output-after-exit", path=route(path + "/output", cursor=3))["output"] == "bcd",
                   "retained output did not resume")
            remove("nonzero", identifier)
            event("nonzero-deleted-event", DELETED, identifier)
            expect(not Path(settled["file"]).exists(), "DELETE retained the output file")
            call("repeat-delete", "DELETE", path, status=204)
            call("deleted-get", path=path, status=404)
            call("deleted-output", path=path + "/output", status=404)

            identifier = create("killed", "sleep 30", alias)
            path = API + "/" + identifier
            call("alias-is-distinct-from-target", path=route(path, nested), status=404)
            call("alias-own-get", path=route(path, alias))
            remove("killed", identifier)
            expect(event("killed-exited-event", EXITED, identifier)["status"] == "killed", "DELETE did not kill the shell")
            event("killed-deleted-event", DELETED, identifier)

            identifier = create("relative", "sleep 30", nested.name, cwd=str(nested))
            path = API + "/" + identifier
            call("relative-scope-owner", path=route(path, nested.name))
            call("relative-scope-is-distinct-from-target", path=route(path, nested), status=404)
            remove("relative", identifier)
            event("relative-exited-event", EXITED, identifier)
            event("relative-deleted-event", DELETED, identifier)

            identifier = create("timeout", "printf 'partial'; sleep 30", timeout=1000)
            path = API + "/" + identifier
            expect(event("timeout-exited-event", EXITED, identifier)["status"] == "timeout", "hard timeout did not end shell")
            timed_out = call("timeout-info", path=path)
            expect(timed_out["status"] == "timeout" and timed_out["signal"] == "SIGTERM", f"invalid timeout info {timed_out}")
            expect(call("timeout-retained-output", path=path + "/output")["output"] == "partial", "timeout lost output")
            remove("timeout", identifier)
            event("timeout-deleted-event", DELETED, identifier)
            expect(call("final-list") == [], "fixture retained running shells")
        finally:
            for identifier, directory in live.items():
                probe(port, "DELETE", route(API + "/" + identifier, directory), "opencode", password=PASSWORD)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path)
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--candidate-config", type=Path)
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    if bool(args.candidate) != bool(args.candidate_config):
        parser.error("--candidate and --candidate-config must be supplied together")
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-shell-") as temp:
        root = Path(temp).resolve()
        sources = [("oracle", args.oracle, None)]
        if args.candidate:
            sources.append(("candidate", args.candidate, args.candidate_config))
        for label, binary, config in sources:
            daemon = select_daemon(binary, config, root)
            records = {}
            results[label] = {**daemon.evidence(), "observations": records}
            try:
                collect(daemon, root / label, records)
            except (RuntimeError, KeyError, OSError, ValueError, http.client.HTTPException) as err:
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
    print(f"Shell fixture passed {len(results['oracle']['observations'])} observations. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
