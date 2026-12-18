#!/usr/bin/env python3
"""Compare native V2 config PATCH, scoped read, flags, and reload with OpenCode 2.4.5."""

import argparse
from contextlib import ExitStack
import http.client
import json
from pathlib import Path
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import sha256
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import credential, git, initialize_repository, prepare, request, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import EVENT_ID, Stream
from v2_mcp_fixture import ECHO, MCP, STATUS, scoped
from v2_mcp_lifecycle_fixture import EMPTY, send
from v2_session_reads_fixture import AUTH_REQUIRED, BASIC, difference, response
from v2_session_write_fixture import post


PATCH = "/api/experimental/config"
CONFIG = "/api/config"
FLAGS = "/api/experimental/flag"
CODE_MODE = "full_codemode"
UPDATED = "config.updated"
ARRAY = ["keep.md", "also-keep.md"]
COMMENT = "retain unrelated nested config"
TITLE = {"model": "fixture/old", "instructions": "keep sibling"}
SUMMARY = {"model": "fixture/summarizer"}


def collect(daemon, state, report):
    checked, observed, failures = {}, {}, []
    report.update(checked=checked, http=observed, expectation_failures=failures)

    def check(label, actual, expected):
        checked[label] = actual
        if (problem := difference(actual, expected)) is not None:
            failures.append(f"{label}: {problem}")

    def call(port, label, method, path, payload=None, auth=BASIC):
        reply = send(port, path, method, payload, auth)
        observed[label] = {"method": method, "path": path, "payload": payload, **reply}
        return reply

    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    other = state / "other λ"
    initialize_repository(other, env)
    git(other, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", "config fixture other")
    global_dir = Path(env["XDG_CONFIG_HOME"]) / "opencode"
    global_dir.mkdir(parents=True)
    lower = global_dir / "opencode.json"
    legacy = global_dir / "config.json"
    local = other / "opencode.json"
    untouched = {lower: '{"shell":"/bin/sh"}\n', legacy: '{"instructions":["legacy.md"]}\n',
                 local: '{"instructions":["local.md"]}\n'}
    for path, content in untouched.items():
        path.write_text(content)
    target = global_dir / "opencode.jsonc"
    original = {"shell": "/bin/sh", "instructions": ARRAY, "agents": {"title": TITLE, "summary": SUMMARY}}
    target.write_text(json.dumps(original, indent=2).replace('    "summary"', f'    // {COMMENT}\n    "summary"') + "\n")
    echo_log = state / "echo.jsonl"
    disabled = {"servers": {"fixture": {"type": "local", "protocol": "legacy", "pool": False, "codemode": False,
                "command": [sys.executable, str(ECHO), "disabled", str(echo_log)], "disabled": True}}}

    def patch(label, body, directory=workspace, *, auth=BASIC, path=None):
        return call(port, label, "PATCH", path or scoped(PATCH, directory), body, auth)

    def flag(label, enabled, directory=workspace, *, path=None):
        reply = call(port, label, "GET", path or scoped(FLAGS, directory))
        check(label, reply, response({"location": {"directory": str(directory)}, "data": {CODE_MODE: enabled}}))

    def disk(label, expected):
        raw = target.read_text()
        report.setdefault("jsonc", {})[label] = raw
        check(label + "-retains-comment", f"// {COMMENT}" in raw, True)
        parsed = json.loads("\n".join(line for line in raw.splitlines() if not line.lstrip().startswith("//")))
        check(label + "-disk", parsed, expected)
        check(label + "-other-files", [path.read_text() for path in untouched], list(untouched.values()))

    def document(label, directory, *, shell=None, model=None):
        reply = call(port, label, "GET", scoped(CONFIG, directory))
        docs = reply.get("body", [])
        actual = next((entry.get("info") for entry in docs if entry.get("path") == str(target)), {})
        check(label + "-status", reply.get("status"), 200)
        title_model = {"model": model} if model is not None else {}
        expected = {"instructions": ARRAY, "agents": {"title": title_model,
                    "summary": {"model": {"providerID": "fixture", "model": "summarizer"}}}}
        if shell is not None:
            expected["shell"] = shell
        # The MCP entry is checked independently through the MCP inventory route.
        check(label + "-global-document", {key: value for key, value in actual.items() if key != "mcp"}, expected)

    pending_scope_events = {}

    def mark(label, directory, expected):
        scope = str(directory)
        marker = "ses_config_fixture_" + label.replace("-", "_")
        created = post(port, "/api/session", {"id": marker, "title": marker, "location": {"directory": str(directory)}})
        if created.get("status") != 200:
            raise ValueError(f"{label}: could not send event marker: {created!r}")
        seen = []

        def append_event(event):
            check(f"{label}-envelope-{len(seen)}", (
                set(event) == {"id", "created", "type", "location", "data"}
                and EVENT_ID.fullmatch(event.get("id", "")) is not None
                and type(event.get("created")) is int
            ), True)
            seen.append((event["type"], event.get("data")))

        for event in pending_scope_events.pop(scope, []):
            append_event(event)
        deadline = time.monotonic() + 8
        for _ in range(80):
            if (event := stream.frame(deadline)) is None:
                continue
            if event["type"] == "session.created":
                if event.get("data", {}).get("sessionID") == marker:
                    check(label + "-selected-events", seen, expected)
                    return
                continue
            owner = (event.get("location") or {}).get("directory")
            if owner != scope:
                if owner in (str(workspace), str(other)):
                    pending_scope_events.setdefault(owner, []).append(event)
                continue
            append_event(event)
        raise ValueError(f"{label}: no event marker")

    def inventory(label, directory, expected):
        endpoint = scoped(MCP, directory)
        for _ in range(50):
            reply = request(port, endpoint, BASIC)
            if reply.get("body", {}).get("data") == expected:
                break
            time.sleep(0.05)
        observed[label] = reply
        check(label, reply, response({"location": {"directory": str(directory)}, "data": expected}))

    old_model = {"providerID": "fixture", "model": "old"}
    new_model = {"providerID": "fixture", "model": "new", "variant": "fast"}
    merged = {**original, "shell": "/bin/bash", "agents": {"title": {**TITLE, "model": "fixture/new#fast"}, "summary": SUMMARY}}
    removed = {"instructions": ARRAY, "agents": {"title": {"instructions": "keep sibling"}, "summary": SUMMARY}}
    disabled_row = [{"name": "fixture", "status": {"status": "disabled"}}]
    updated = (UPDATED, {})
    with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
        query = urlencode([("types", event) for event in (UPDATED, STATUS, "session.created")])
        stream = Stream(stack, port, "config PATCH", query=query)
        report["raw_frames"] = stream.frames
        for label, directory in (("main", workspace), ("other", other)):
            document("before-" + label, directory, shell="/bin/sh", model=old_model)
            inventory("empty-mcp-" + label, directory, [])

        missing = state / "missing"
        check("auth-precedes-location", patch("auth", "{", missing, auth=None), AUTH_REQUIRED)
        check("wrong-auth", patch("wrong-auth", {}, auth="Basic " + credential(password="wrong")), AUTH_REQUIRED)
        flag("flags-release-default", False, path=FLAGS)
        check("flags-auth", call(port, "flags-auth", "GET", scoped(FLAGS, missing), auth=None), AUTH_REQUIRED)
        check("flags-invalid-query", call(port, "flags-invalid-query", "GET", FLAGS + "?location=invalid"), response({
            "_tag": "InvalidRequestError", "message": 'Expected object\n  at ["location"]', "kind": "Query",
        }, 400))
        for label, directory in (("missing-location", missing), ("relative-location", "relative")):
            expected = response({
                "_tag": "LocationNotFoundError", "location": {"directory": str(directory)},
                "message": f"Location not found: {directory}",
            }, 404)
            check(label, patch(label, "{", directory), expected)
            check("flags-" + label, call(port, "flags-" + label, "GET", scoped(FLAGS, directory)), expected)
        for label, payload, message in (
            ("missing-body", None, "Expected Config.Patch"),
            ("invalid-json", "{", "Expected a valid JSON body"),
            ("shell-array", {"shell": []}, 'Expected string | null\n  at ["shell"]'),
            ("title-null", {"agents": {"title": None}}, 'Expected object\n  at ["agents"]["title"]'),
            ("invalid-model", {"agents": {"title": {"model": "bad"}}},
             'Expected a string matching the RegExp ^[^/#]+\\/[^#]+(?:#[^#]+)?$\n  at ["agents"]["title"]["model"]'),
        ):
            check(label, patch(label, payload), response({
                "_tag": "InvalidRequestError", "message": message, "kind": "Payload",
            }, 400))
        mark("invalid", workspace, [])

        change = {"shell": "/bin/bash", "agents": {"title": {"model": "fixture/new#fast"}}}
        check("merge", patch("merge", {**change, "instructions": [], "mcp": {"servers": {}}}, other), EMPTY)
        document("selected-immediate", other, shell="/bin/bash", model=new_model)
        disk("merged", merged)
        mark("merge", other, [updated])
        previous = target.read_bytes()
        check("repeat-selected", patch("repeat-selected", change, other), EMPTY)
        check("repeat-selected-bytes", target.read_bytes() == previous, True)
        mark("repeat-selected", other, [])
        # A watcher may refresh this scope before the explicit patch below.
        # Collect the update from either path once and require identical disk bytes.
        check("refresh-stale-scope", patch("refresh-stale-scope", change), EMPTY)
        document("refreshed-stale-scope", workspace, shell="/bin/bash", model=new_model)
        check("refresh-stale-bytes", target.read_bytes() == previous, True)
        mark("refresh-stale-scope", workspace, [updated])

        check("unknown-only", patch("unknown-only", {"mcp": [], "agents": {"title": {"instructions": "ignore"}}}), EMPTY)
        check("unknown-only-bytes", target.read_bytes() == previous, True)
        mark("unknown-only", workspace, [])
        unset = {"shell": None, "agents": {"title": {"model": None}}}
        check("unset", patch("unset", unset), EMPTY)
        document("unset-immediate", workspace)
        disk("unset", removed)
        mark("unset", workspace, [updated])
        check("unset-again", patch("unset-again", unset), EMPTY)
        mark("unset-again", workspace, [])

        raw = target.read_text()
        target.write_text(raw[:1] + '"mcp":' + json.dumps(disabled) + "," + raw[1:])
        check("apply-config-refresh", patch("apply-config-refresh", {"shell": "/bin/bash"}, path=PATCH + "?location=ignored"), EMPTY)
        inventory("mcp-refresh-selected", workspace, disabled_row)
        inventory("mcp-refresh-other", other, disabled_row)
        mark("mcp-refresh-main", workspace, [updated, (STATUS, {"server": "fixture"})])
        check("disabled-child-did-not-start", echo_log.exists(), False)
        disk("after-config-refresh", {**removed, "shell": "/bin/bash", "mcp": disabled})

    with server(daemon, state, workspace, env) as (port, _, _):
        document("restart-config", workspace, shell="/bin/bash")
        inventory("restart-mcp", workspace, disabled_row)
        check("disabled-child-did-not-start-after-restart", echo_log.exists(), False)
        mcp_mutation = "/api/experimental/mcp/"
        check("runtime-tombstone", call(port, "runtime-tombstone", "DELETE",
              scoped(mcp_mutation + "fixture", workspace)), EMPTY)
        spec = disabled["servers"]["fixture"]
        check("runtime-override", call(port, "runtime-override", "PUT",
              scoped(mcp_mutation + "runtime", workspace), {"config": spec}), EMPTY)
        target.write_text(json.dumps({**removed, "shell": "/bin/sh",
            "mcp": {"servers": {"fixture": spec, "from-disk": spec}}}))
        inventory("file-watch-keeps-runtime-state", workspace, [
            {"name": name, "status": {"status": "disabled"}} for name in ("from-disk", "runtime")
        ])
        document("file-watch-config", workspace, shell="/bin/sh")
        check("file-watch-launches-no-child", echo_log.exists(), False)

        target.write_text(json.dumps({"experimental": {CODE_MODE: True, "media_blob": True}}))
        local.write_text(json.dumps({"experimental": {"media_blob": False}}))
        check("reload-flag-main", patch("reload-flag-main", {}), EMPTY)
        check("reload-flag-other", patch("reload-flag-other", {}, other), EMPTY)
        flag("flags-global-explicit", True)
        flag("flags-project-block-replaces-global", False, other)

        target.write_text(json.dumps({"experimental": {"all_flags": True, "media_blob": True}}))
        check("reload-flag-wildcard", patch("reload-flag-wildcard", {}), EMPTY)
        check("reload-other-wildcard", patch("reload-other-wildcard", {}, other), EMPTY)
        flag("flags-global-wildcard", True)
        flag("flags-global-wildcard-with-project-block", True, other)
        local.write_text(json.dumps({"experimental": {CODE_MODE: False}}))
        check("reload-flag-project-disabled", patch("reload-flag-project-disabled", {}, other), EMPTY)
        flag("flags-project-disabled", False, other)

    for label, overrides, expected in (
        ("flags-env-wildcard", "all", True),
        ("flags-env-explicit-disable", f"all, {CODE_MODE}, -{CODE_MODE}", False),
        ("flags-env-last-enable", f"-{CODE_MODE}, {CODE_MODE}", True),
    ):
        with server(daemon, state, workspace, {**env, "OPENCODE_FLAGS": overrides}) as (port, _, _):
            flag(label + "-main", expected)
            flag(label + "-other", expected, other)

    for existing_json in (True, False):
        label = "existing-json" if existing_json else "new-jsonc"
        home = state / label
        settings = isolated_environment(home)
        checkout, *_ = prepare(home, settings)
        configured_dir = home / "explicit config dir"
        configured_dir.mkdir()
        settings["OPENCODE_CONFIG_DIR"] = str(configured_dir)
        explicit_file = home / "explicit config.json"
        explicit_file.write_text('{"instructions":["external.md"]}\n')
        settings["OPENCODE_CONFIG"] = str(explicit_file)
        path = configured_dir / ("opencode.json" if existing_json else "opencode.jsonc")
        expected = {"instructions": ARRAY} if existing_json else {}
        if existing_json:
            path.write_text(json.dumps(expected))
        with server(daemon, home, checkout, settings) as (port, _, _):
            check(label, call(port, label, "PATCH", PATCH, {"shell": "/bin/bash"}), EMPTY)
            check(label + "-target", json.loads(path.read_text()), {**expected, "shell": "/bin/bash"})
            check(label + "-explicit-file", explicit_file.read_text(), '{"instructions":["external.md"]}\n')

    def rule(action, resource, effect):
        return {"action": action, "resource": resource, "effect": effect}

    source = workspace / "opencode.jsonc"
    original = """{
      // The order of the wildcard and its exceptions is part of the policy.
      "tools": {"bash": false, "task": true},
      "permission": {"bash": {"*": "deny", "printf allowed*": "allow", "printf override*": "allow"}, "write": "ask"},
      "permissions": [{"action": "shell", "resource": "printf override*", "effect": "deny"}]
    }\n"""
    source.write_text(original)
    with server(daemon, state, workspace, env) as (port, _, _):
        reply = call(port, "legacy-permissions", "GET", CONFIG)
        entries = reply.get("body", [])
        info = next((entry.get("info") for entry in entries if entry.get("path") == str(source)), {})
        rules = [
            rule("shell", "*", "deny"), rule("subagent", "*", "allow"), rule("shell", "*", "deny"),
            rule("shell", "printf allowed*", "allow"), rule("shell", "printf override*", "allow"),
            rule("edit", "*", "ask"), rule("shell", "printf override*", "deny"),
        ]
        check("legacy-permissions-ordered", info.get("permissions"), rules)
        endpoint = scoped("/api/agent/build", workspace)
        for _ in range(50):
            reply = request(port, endpoint, BASIC)
            resolved = reply.get("body", {}).get("data", {}).get("permissions", [])
            if rules[0] in resolved:
                break
            time.sleep(0.05)
        observed["legacy-permissions-agent"] = reply
        check("legacy-permissions-agent", [item for item in resolved if item in rules], rules)
    check("legacy-permissions-source-unchanged", source.read_text(), original)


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
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-config-") as temporary:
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
    print(f"V2 config fixture passed {len(results['oracle']['checked'])} paired assertions. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
