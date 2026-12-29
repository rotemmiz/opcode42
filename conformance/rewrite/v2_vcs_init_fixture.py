#!/usr/bin/env python3
"""Pair V2 repository initialization, scope refresh, and plugin errors."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream


INIT = "/api/vcs/init"
LOCATION = "/api/location"
PLUGIN = Path(__file__).resolve().parent / "fixtures" / "plugin-vcs-init"
EVENTS = ("worktree.resolved", "location.shutdown", "worktree.updated", "session.created")


def exercise(daemon, state, report, plugin_host):
    env = isolated_environment(state / "home")
    env.update(GIT_CONFIG_NOSYSTEM="1", GIT_AUTHOR_NAME="VCS Fixture", GIT_AUTHOR_EMAIL="vcs@example.invalid",
               GIT_COMMITTER_NAME="VCS Fixture", GIT_COMMITTER_EMAIL="vcs@example.invalid")
    if daemon.source == "candidate-executable":
        env["OPCODE42_V2_PLUGIN_HOST"] = str(plugin_host)
    (Path(env["HOME"]) / ".gitconfig").write_text("[init]\n\tdefaultBranch = main\n")
    main = state / "main"
    main.mkdir()
    observed = report["checks"] = {}

    def directory(name):
        place = state / name
        place.mkdir()
        return place

    def call(method, route, place=None, *, params=(), body=None, authenticated=True):
        query = ([("location[directory]", str(place))] if place else []) + list(params)
        if query:
            route += "?" + urlencode(query)
        try:
            return probe(port, method, route, USER if authenticated else None, body, password=PASSWORD)
        except TimeoutError as error:
            raise RuntimeError(f"{method} {route} timed out") from error

    def expect(label, actual, status, body=None):
        require(actual["status"] == status and (body is None or actual.get("body") == body), f"{label}: {actual!r}")
        observed[label] = normalize(actual, {str(state): "<fixture>"})

    def flush(label):
        marker = "ses_vcs_init_" + label
        result = call("POST", "/api/session", body={"id": marker})
        require(result["status"] == 200, f"SSE marker {label}: {result!r}")
        seen = []
        deadline = time.monotonic() + 8
        for _ in range(36):
            event = stream.frame(deadline)
            if not event:
                continue
            if event["type"] == "session.created":
                if event["data"]["sessionID"] == marker:
                    return seen
                continue
            seen.append({key: value for key, value in event.items() if key not in ("id", "created")})
        raise RuntimeError(f"Missing SSE marker for {label}")

    def initialize(kind, place, params, branch):
        project_id = call("GET", LOCATION, place)["body"]["project"]["id"]
        flush(kind + "_before")
        expect(kind + "-init", call("POST", INIT, place, params=params), 204)
        provider = "hg" if kind == "hg" else "git"
        require((place / ("." + provider)).is_dir(), f"{kind} initialization left no marker")
        events = flush(kind + "_init")
        location = {"directory": str(place)}
        expected = [
            {"type": "worktree.resolved", "location": location,
             "data": {"projectID": project_id, "directory": str(place), "previous": "global"},
             "durable": {"aggregateID": project_id, "seq": 0, "version": 1}},
            {"type": "location.shutdown", "location": location, "data": {}},
            {"type": "worktree.updated", "location": location, "data": {"projectID": project_id}},
        ]
        require(events == expected, f"{kind} initialization events: {events!r}")
        observed[kind + "-events"] = normalize(events, {str(state): "<fixture>", project_id: "<project>"})
        branch_info = {"current": branch, **({"default": "default"} if provider == "hg" else {})}

        def provider_info():
            result = call("GET", "/api/vcs", place)
            return result if result.get("body", {}).get("data", {}).get("provider") else None

        expect(kind + "-provider", until(provider_info, kind + " provider after initialization"), 200,
               {"location": location, "data": {"provider": provider, "branch": branch_info}})
        require(call("GET", LOCATION, place)["body"]["project"]["id"] == project_id, "Initialization changed the project ID")
        rows = call("GET", "/api/project")["body"]
        require(any(row["id"] == project_id and row["canonical"] == str(place) and row.get("vcs") == provider for row in rows),
                f"{kind} initialization was missing from the project catalog")
        (place / "tracked.txt").write_text("first revision\n")
        run = [[provider, "add", "tracked.txt"], [provider, "commit", "-m", "first"]]
        if provider == "hg":
            run[-1] += ["-u", "VCS Fixture"]
        for command in run:
            subprocess.run(command, cwd=place, env=env, check=True, capture_output=True)
        require(call("GET", LOCATION, place)["body"]["project"]["id"] == project_id, "A live location changed project identity")
        expect(kind + "-evict", call("DELETE", "/api/debug/location", place), 204)
        require(call("GET", LOCATION, place)["body"]["project"]["id"] != project_id, "Reopened location did not discover the first revision")
        expect(kind + "-conflict", call("POST", INIT, place, params=[("provider", "missing")]), 409,
               {"_tag": "ConflictError", "message": "Project already has version control", "resource": str(place)})

    with server(daemon, state, main, env) as (port, _, _), ExitStack() as stack:
        stream = Stream(stack, port, "VCS initialization", query=urlencode([("types", event) for event in EVENTS]))
        absent = state / "absent"
        expect("anonymous", call("POST", INIT, absent, authenticated=False), 401)
        expect("missing-location", call("POST", INIT, absent), 404,
               {"_tag": "LocationNotFoundError", "message": f"Location not found: {absent}", "location": {"directory": str(absent)}})
        plain = directory("invalid-provider")
        unknown = {"_tag": "InvalidRequestError", "message": "Unknown VCS provider", "field": "provider"}
        for name, provider in (("empty", ""), ("unknown", "missing")):
            expect(name, call("POST", INIT, plain, params=[("provider", provider)]), 400, unknown)
        expect("duplicate", call("POST", INIT, plain, params=[("provider", "missing"), ("provider", "git")]), 400,
               {"_tag": "InvalidRequestError", "message": 'Expected string\n  at ["provider"]', "kind": "Query"})
        require(not any((plain / suffix).exists() for suffix in (".git", ".hg")), "Rejected requests changed the workspace")
        initialize("git", directory("git"), [], "main")
        initialize("hg", directory("hg"), [("provider", "hg")], "default")

        configured = directory("plugin")
        (configured / "opencode.json").write_text(json.dumps({"plugins": [{"package": str(PLUGIN)}]}))
        call("GET", "/api/skill", configured)

        def plugin_active():
            rows = call("GET", "/api/plugin", configured)["body"]["data"]
            return any(row.get("id") == "opcode42-vcs-init-fixture" and row["state"]["status"] == "active" for row in rows)

        until(plugin_active, "VCS plugin activation")
        expect("without-init", call("POST", INIT, configured, params=[("provider", "without-init")]), 501,
               {"_tag": "VcsInitNotSupportedError", "message": "VCS provider does not support initialization", "providerID": "without-init"})
        for provider in ("broken-init", "without-marker"):
            expect(provider, call("POST", INIT, configured, params=[("provider", provider)]), 503,
                   {"_tag": "ServiceUnavailableError", "message": "VCS initialization failed", "service": provider})
        initialize("plugin", configured, [("provider", "fixture-git")], "from-plugin")

        if daemon.source == "candidate-executable":
            # Two provider requests through separate aliases must not create both markers.
            root = directory("parallel")
            alias = state / "parallel-alias"
            alias.symlink_to(root, target_is_directory=True)
            with ThreadPoolExecutor(max_workers=2) as workers:
                calls = [workers.submit(call, "POST", INIT, place, params=[("provider", provider)])
                         for place, provider in ((root, "git"), (alias, "hg"))]
                statuses = sorted(result.result()["status"] for result in calls)
            markers = sum((root / marker).is_dir() for marker in (".git", ".hg"))
            require(statuses == [204, 409] and markers == 1, f"Concurrent initialization: {statuses!r}, markers={markers}")
            report["serialized_aliases"] = True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--candidate-config", type=Path, required=True)
    parser.add_argument("--plugin-host", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if not shutil.which("hg"):
        parser.error("hg must be available for the Mercurial case")
    report, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-vcs-init-") as temporary:
        root = Path(temporary).resolve()
        for label, binary, config in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            daemon = select_daemon(binary, config, root)
            state = root / label
            state.mkdir()
            report[label] = daemon.evidence()
            try:
                exercise(daemon, state, report[label], args.plugin_host.resolve())
            except (OSError, RuntimeError, ValueError, KeyError, subprocess.SubprocessError) as error:
                failures.append(f"{label}: {error}")
    if not failures:
        oracle, candidate = (report[label]["checks"] for label in ("oracle", "candidate"))
        failures.extend(label for label in oracle.keys() | candidate.keys() if oracle.get(label) != candidate.get(label))
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": failures}, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 repository initialization passed {len(oracle)} paired checks. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
