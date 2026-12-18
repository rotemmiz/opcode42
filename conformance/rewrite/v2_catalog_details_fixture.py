#!/usr/bin/env python3
"""Compare native V2 catalog details and skills with OpenCode 2.4.5."""

import argparse
import hashlib
import http.client
import json
from pathlib import Path
import re
import shutil
import sys
import tempfile
import time
from urllib.parse import quote

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import git, initialize_repository, prepare, request, server
from v2_daemon import select_daemon
from v2_mcp_fixture import scoped
from v2_session_reads_fixture import AUTH_REQUIRED, BASIC, difference, response
from v2_session_write_fixture import post
from v2_skill_mcp_fixture import check_mcp_skills
from v2_skill_remote_fixture import check_remote_skills


SHELL = "/api/config/shell"
PACKAGE = "@opencode/ai/providers/openai-compatible"
SETTINGS = {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "dummy-local-key", "timeout": 1250}
AGENT_REQUEST = {"headers": {"x-agent": "fixture"}, "body": {"configured": True}}
EMPTY_REQUEST = {"settings": {}, "headers": {}, "body": {}}
SKILL = "/api/skill"
SKILL_FILE = "/api/experimental/skill"


def rule(action, resource, effect):
    return {"action": action, "resource": resource, "effect": effect}


BASE_RULES = [rule("*", "*", "allow"), rule("read", "*.env", "ask"),
              rule("read", "*.env.*", "ask"), rule("read", "*.env.example", "allow")]
END_RULES = [rule("browser", "*", "deny"), rule("skill", "browser", "deny")]


def unix_shells(search_path):
    try:
        shell_file = Path("/etc/shells").read_text()
    except OSError:
        shell_file = ""
    paths = dict.fromkeys(line for line in shell_file.split("\n") if line.strip() and not line.startswith("#"))
    if not shell_file:
        paths = ("/bin/bash", "/bin/zsh", "/bin/sh")
    rows = []
    for file in paths:
        found = Path(file).is_file() if Path(file).is_absolute() else shutil.which(file, path=search_path)
        if not found:
            continue
        if re.search(r"^[A-Za-z]:[\\/]|\\|\.exe$", file, re.I):
            name = Path(file.replace("\\", "/")).stem.lower()
        else:
            name = Path(file).name.lower()
        rows.append({"path": file, "name": name if shutil.which(name, path=search_path) else file,
                     "acceptable": name not in ("fish", "nu")})
    return rows


def check_skills(port, directory, check):
    def write(path, content):
        file = directory / path
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(content)
        return str(file)

    def skill(ident, path, content, **fields):
        return {"id": ident, "name": ident, "path": str(path), "content": content, **fields}

    def configure_sources(sources):
        staging = Path(write("opencode.next", json.dumps({"skills": sources})))
        staging.replace(directory / "opencode.json")

    def json_catalog(rows):
        return response({"location": {"directory": str(directory)}, "data": rows})

    def local_catalog(reply):
        if reply.get("status") != 200:
            return reply
        body = reply["body"]
        rows = [row for row in body["data"] if not row["path"].startswith("skill://")]
        return {**reply, "body": {**body, "data": rows}}

    def wait_for_catalog(label, rows):
        expected = json_catalog(rows)
        deadline = time.monotonic() + 8
        while True:
            reply = local_catalog(request(port, listed, BASIC))
            if difference(reply, expected) is None or time.monotonic() >= deadline:
                check(label, listed, expected, actual=reply)
                return
            time.sleep(0.08)

    def builtin_rows():
        return [row for row in request(port, listed, BASIC)["body"]["data"]
                if row["path"].startswith("skill://")]

    def check_file(label, skill_id, file, expected):
        check(label, scoped(f"{SKILL_FILE}/{quote(skill_id, safe='')}/file/{file}", directory), expected)

    def file_body(content):
        return {"status": 200, "media_type": "application/octet-stream", "body": content}

    manifest = ".opencode/skills/demo/SKILL.md"
    content = "\n  Default plural\n"
    write(".claude/skills/demo/SKILL.md", "Legacy duplicate ID\n")
    demo = skill("demo", write(manifest, "---\nname: Duplicate\nmetadata: {opencode/autoinvoke: off}\n---\n" + content),
                 content, name="Duplicate", autoinvoke=False)
    write(".opencode/skills/demo/nested/SKILL.md", "Ignored under a manifest\n")
    write(".opencode/skills/demo/extra.txt", "Local ancillary file\n")
    write(".opencode/skills/.hidden/SKILL.md", "Ignored dot directory\n")
    soft = skill("soft", write(".opencode/skill/soft/SKILL.md", "---\nname: Duplicate\n---\nSingular\n"),
                 "Singular\n", name="Duplicate")
    loose = skill("single λ", write(".opencode/skills/single λ.md", "Standalone\n"), "Standalone\n")
    manual = skill("manual", write("extras/manual.md", "---\ndisable-model-invocation: true\n---\nManual\n"),
                   "Manual\n", autoinvoke=False)
    alternate = skill("alternate", write("second/alternate.md", "Second source\n"), "Second source\n")
    configure_sources([])
    listed = scoped(SKILL, directory)
    defaults = [demo, soft, loose]

    invalid_location = response({
        "_tag": "InvalidRequestError", "message": 'Expected object\n  at ["location"]', "kind": "Query",
    }, 400)
    missing = directory / "missing skill location"
    missing_location = response({
        "_tag": "LocationNotFoundError", "location": {"directory": str(missing)},
        "message": f"Location not found: {missing}",
    }, 404)
    for label, endpoint in (("skill", SKILL), ("skill-file", f"{SKILL_FILE}/demo/file/SKILL.md")):
        check(label + "-auth-first", scoped(endpoint, missing), AUTH_REQUIRED, None)
        check(label + "-scalar-location", endpoint + "?location=invalid", invalid_location)
        check(label + "-missing-location", scoped(endpoint, missing), missing_location)
    check("skill-cold", listed, json_catalog([]))
    wait_for_catalog("skill-defaults", defaults)
    builtin_ids = ["opencode", "report", "browser"]
    deadline = time.monotonic() + 8
    while True:
        rows = builtin_rows()
        ids = [row["id"] for row in rows]
        if ids == builtin_ids or time.monotonic() >= deadline:
            check("skill-builtin-order", listed, response(builtin_ids), actual=response(ids))
            break
        time.sleep(0.08)
    builtins = []
    for row in rows:
        ident, body = row["id"], row["content"]
        check_file("skill-builtin-file-" + ident, ident, "SKILL.md", file_body(body))
        if ident == "report":
            body, heading, snapshot = body.partition("\n\n## Runtime Diagnostics Snapshot\n")
            version = request(port, "/api/info", BASIC)["body"]["version"]
            snapshot_lines = snapshot.splitlines()
            diagnostics = bool(heading) and any(
                line in snapshot_lines for line in (f"- opencode version: {version}", f"- server version: {version}")
            ) and all(any(line.startswith(prefix) for line in snapshot_lines)
                      for prefix in ("- OS: ", "- Terminal: ", "- Shell: "))
            check("skill-report-runtime-diagnostics", listed, response(True), actual=response(diagnostics))
        builtins.append({**row, "content": hashlib.sha256(body.encode()).hexdigest()})
    check_file("skill-release-extra-file", "opencode", "api.md", response({
        "_tag": "FileNotFoundError", "path": "api.md", "message": "File not found: api.md",
    }, 404))
    configure_sources(["extras"])
    wait_for_catalog("skill-source-added", [*defaults, manual])

    check_file("skill-manifest", "demo", "SKILL.md", file_body(content))
    check_file("skill-standalone-manifest", "single λ", "SKILL.md", file_body("Standalone\n"))
    check_file("skill-missing", "missing", "SKILL.md", response({
        "_tag": "SkillNotFoundError", "skill": "missing", "message": "Skill not found: missing",
    }, 404))
    for label, file in (("skill-unregistered-file", "extra.txt"), ("skill-empty-file", "")):
        check_file(label, "demo", file, response({
            "_tag": "FileNotFoundError", "path": file, "message": "File not found: " + file,
        }, 404))

    edited = skill("demo", write(manifest, "Edited\n"), "Edited\n")
    defaults[0] = edited
    wait_for_catalog("skill-edited", [*defaults, manual])
    check_file("skill-edited-manifest", "demo", "SKILL.md", file_body("Edited\n"))
    configure_sources(["second"])
    wait_for_catalog("skill-source-replaced", [*defaults, alternate])
    evicted = request(port, scoped("/api/debug/location", directory), BASIC, method="DELETE")
    check("skill-evicted", "/api/debug/location", {"status": 204, "media_type": None}, actual=evicted)
    check("skill-cold-after-eviction", listed, json_catalog([]))
    wait_for_catalog("skill-rewarmed", [*defaults, alternate])
    override_path = write(".opencode/skills/opencode/SKILL.md", "Local OpenCode instructions\n")
    override = skill("opencode", override_path, "Local OpenCode instructions\n")
    wait_for_catalog("skill-local-overrides-builtin", [override, *defaults, alternate])
    check_file("skill-overridden-manifest", "opencode", "SKILL.md", file_body(override["content"]))
    Path(override_path).parent.rename(directory / "removed skill")
    wait_for_catalog("skill-local-override-removed", [*defaults, alternate])
    check("skill-builtin-restored", listed, response(builtin_ids),
          actual=response([row["id"] for row in builtin_rows()]))
    return builtins


def collect(daemon, state, report):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    other = state / "other λ"
    initialize_repository(other, env)
    git(other, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", "Catalog detail fixture")
    shell_dir = state / "shell variants"
    shell_dir.mkdir()
    configured_shell, env_shell = shell_dir / "fish", shell_dir / "nu"
    for shell in (configured_shell, env_shell):
        shell.write_text("#!/bin/sh\nexit 91\n")
        shell.chmod(0o755)
    env["SHELL"] = str(env_shell)
    agent_fields = {"description": "Offline catalog agent", "mode": "subagent", "hidden": True,
                    "system": "Use the fixture.", "color": "#abcdef", "steps": 3}
    agent_rule = rule("read", "*", "allow")
    legacy = {"model": "offline/echo", "variant": "focused", "prompt": "Review the fixture.", "color": "primary",
              "temperature": 0.25, "options": {"fixtureOption": True}, "maxSteps": 4, "hidden": True,
              "tools": {"read": False, "grep": False, "write": True},
              "permission": {"read": {"README.md": "allow"}, "edit": "deny",
                             "bash": {"*": "deny", "printf permitted*": "allow"}}}
    legacy_rules = [rule("read", "README.md", "allow"), rule("grep", "*", "deny"), rule("edit", "*", "deny"),
                    rule("shell", "*", "deny"), rule("shell", "printf permitted*", "allow")]
    provider = {"name": "Offline catalog", "package": PACKAGE, "settings": SETTINGS,
                "headers": {"x-fixture": "local"}, "body": {"custom": True}}
    models = {"echo": {"name": "Echo", "capabilities": {"tools": True, "input": ["text"], "output": ["text"]},
                       "limit": {"context": 32768, "output": 4096}}}
    other_provider = {**provider, "name": "Other catalog",
                      "settings": {**SETTINGS, "baseURL": "http://127.0.0.1:1/other"}}
    legacy_vision = {"name": "Legacy vision", "tool_call": True,
                     "modalities": {"input": ["text", "image"], "output": ["text"]}}
    legacy_provider = {"name": "Legacy catalog", "npm": "@ai-sdk/openai-compatible", "options": SETTINGS,
                       "models": {"legacy-vision": legacy_vision, "legacy-text": {"name": "Legacy text", "tool_call": False}}}
    for directory, config in (
        (workspace, {"shell": str(configured_shell), "agents": {
            "local": {**agent_fields, "model": "offline/echo#fast", "request": AGENT_REQUEST, "permissions": [agent_rule]},
            "Scope Agent λ": {"description": "Unicode"}, "disabled": {"disabled": True},
            "native-wins": {"disabled": False, "description": "Native wins"},
            "legacy-mode": "invalid native entry",
        }, "agent": {"reviewer": legacy, "native-wins": {"disable": True, "permission": "deny"},
                     "legacy-invalid": {"permission": {"edit": []}}},
            "mode": {"legacy-mode": {"mode": "subagent", "description": "Legacy mode"}},
            "small_model": "offline/echo", "policies": [rule("provider.use", "restricted", "deny")], "providers": {
            "offline": {**provider, "models": models},
            "restricted": {**provider, "name": "Restricted"},
            "restricted-alias": {"canonical": "restricted"},
            "alias": {"canonical": "offline", "name": "Alias", "env": ["DUMMY_CATALOG_KEY"]},
            "nested-base": {**provider, "settings": {**SETTINGS, "nested": {"x": 1, "y": 2}},
                            "body": {"nested": {"x": 1, "y": 2}}},
            "unnamed-alias": {"canonical": "nested-base", "settings": {"nested": {"x": None, "z": [3]}},
                              "body": {"nested": {"x": None, "z": [3]}},
                              "headers": {"X-Fixture": "overlaid"}},
            "incomplete": {"name": "No package"}
        }, "provider": {"legacy-catalog": legacy_provider,
                        "offline": {**legacy_provider, "models": {"echo": {"tool_call": False}}}}}),
        (other, {"shell": "/bin/sh", "agents": {"local": {"description": "Different checkout"}},
                 "policies": [rule("integration.use", "openai", "deny")],
                 "providers": {"offline": {**other_provider, "models": models},
                               "openai-alias": {"canonical": "openai"}}}),
    ):
        (directory / "opencode.json").write_text(json.dumps(config))
    source = workspace / "opencode.json"
    source_bytes = source.read_bytes()

    checked, observed, failures = {}, {}, []
    report.update(checked=checked, http=observed, expectation_failures=failures)

    def check(label, path, expected, auth=BASIC, *, actual=None):
        if actual is None:
            actual = request(port, path, auth)
        observed[label] = {"path": path, **actual}
        checked[label] = actual
        if (problem := difference(actual, expected)) is not None:
            failures.append(f"{label}: {problem}")

    def detail(directory, data):
        return response({"location": {"directory": str(directory)}, "data": data})

    def item(kind, ident):
        return f"/api/{kind}/{quote(ident, safe='')}"

    def unknown(kind, ident):
        title = kind.title()
        return response({"_tag": title + "NotFoundError", kind + "ID": ident,
                         "message": f"{title} not found: {ident}"}, 404)

    def agent(ident, **fields):
        return {"id": ident, "name": ident, "request": EMPTY_REQUEST, "mode": "primary",
                "hidden": False, "permissions": BASE_RULES + END_RULES, **fields}

    with server(daemon, state, workspace, env) as (port, _, _):
        shells = response(unix_shells(env["PATH"]))
        check("shell", SHELL, shells)
        check("shell-other", scoped(SHELL, other), shells)
        check("shell-scalar-location-ignored", SHELL + "?location=invalid", shells)
        for name, endpoint in (("shell", SHELL), ("agent", item("agent", "missing")), ("provider", item("provider", "missing"))):
            absent = state / "absent"
            check(name + "-auth-first", scoped(endpoint, absent), AUTH_REQUIRED, None)
            for label, directory in (("missing-location", absent), ("relative-location", "relative")):
                check(name + "-" + label, scoped(endpoint, directory), response({
                    "_tag": "LocationNotFoundError", "location": {"directory": str(directory)},
                    "message": f"Location not found: {directory}",
                }, 404))
            if name != "shell":
                check(name + "-scalar-location", endpoint + "?location=invalid", response({
                    "_tag": "InvalidRequestError", "message": 'Expected object\n  at ["location"]', "kind": "Query",
                }, 400))
                check(name + "-missing-location-first", scoped(endpoint, absent) + "&location=invalid", response({
                    "_tag": "LocationNotFoundError", "location": {"directory": str(absent)},
                    "message": f"Location not found: {absent}",
                }, 404))
                check(name + "-decoded-missing-id", item(name, "missing/id"), unknown(name, "missing/id"))
                check(name + "-literal-percent-in-id", item(name, "missing%2Fid"), unknown(name, "missing%2Fid"))
                malformed = f"/api/{name}/bad%FF"
                check(name + "-invalid-utf8-id", malformed, {"status": 404, "media_type": None})

        check("agent-custom", item("agent", "local") + "?ignored=true", detail(workspace, agent(
            "local", model={"id": "echo", "providerID": "offline", "variant": "fast"},
            request={**EMPTY_REQUEST, **AGENT_REQUEST}, permissions=BASE_RULES + [agent_rule] + END_RULES, **agent_fields
        )))
        check("agent-other", scoped(item("agent", "local"), other),
              detail(other, agent("local", description="Different checkout")))
        check("agent-unicode", item("agent", "Scope Agent λ"),
              detail(workspace, agent("Scope Agent λ", description="Unicode")))
        check("agent-disabled", item("agent", "disabled"), unknown("agent", "disabled"))
        legacy_request = {"body": {"fixtureOption": True, "temperature": 0.25}}
        legacy_model = {"providerID": "offline", "model": "echo", "variant": "focused"}
        config_reply = request(port, scoped("/api/config", workspace), BASIC)
        info = next(row["info"] for row in config_reply["body"] if row.get("path") == str(source))
        check("legacy-agent-config", "/api/config", {"reviewer": {
            "model": legacy_model, "request": legacy_request, "system": legacy["prompt"], "hidden": True,
            "color": "#aaaaaa", "steps": 4, "permissions": legacy_rules,
        }, "title": {"model": {"providerID": "offline", "model": "echo"}}}, actual={
            name: info.get("agents", {}).get(name) for name in ("reviewer", "title")
        })
        check("legacy-agent-effective", item("agent", "reviewer"), detail(workspace, agent(
            "reviewer", model={"id": "echo", "providerID": "offline", "variant": "focused"},
            request={**EMPTY_REQUEST, **legacy_request}, system=legacy["prompt"], hidden=True, color="#aaaaaa", steps=4,
            permissions=BASE_RULES + legacy_rules + END_RULES,
        )))
        check("native-agent-wins", item("agent", "native-wins"), detail(workspace, agent("native-wins", description="Native wins")))
        check("legacy-mode-primary", item("agent", "legacy-mode"), detail(workspace, agent("legacy-mode", description="Legacy mode")))
        check("invalid-legacy-agent", item("agent", "legacy-invalid"), unknown("agent", "legacy-invalid"))
        check("agent-built-in", item("agent", "build"), detail(workspace, agent(
            "build", name="Build", description="The default agent. Executes tools based on configured permissions.",
            permissions=BASE_RULES + [rule("question", "*", "allow")] + END_RULES
        )))
        check("provider-custom", item("provider", "offline"),
              detail(workspace, {"id": "offline", "activation": "enabled", **provider}))
        check("provider-other", scoped(item("provider", "offline"), other),
              detail(other, {"id": "offline", "activation": "enabled", **other_provider}))
        check("provider-alias", item("provider", "alias"),
              detail(workspace, {**provider, "id": "alias", "canonical": "offline", "activation": "enabled", "name": "Alias"}))
        nested = {"x": None, "y": 2, "z": [3]}
        check("provider-alias-nested-overlay", item("provider", "unnamed-alias"), detail(workspace, {
            **provider, "id": "unnamed-alias", "canonical": "nested-base", "activation": "enabled",
            "settings": {**SETTINGS, "nested": nested}, "body": {"nested": nested},
            "headers": {"X-Fixture": "overlaid"},
        }))
        check("provider-incomplete", item("provider", "incomplete"),
              detail(workspace, {"id": "incomplete", "name": "No package", "activation": "enabled", "package": ""}))
        check("provider-policy-denied", item("provider", "restricted"), unknown("provider", "restricted"))
        check("provider-policy-distinct-alias", item("provider", "restricted-alias"), detail(workspace, {
            **provider, "id": "restricted-alias", "activation": "enabled", "canonical": "restricted", "name": "Restricted",
        }))
        openai = {
            "id": "openai", "integrationID": "openai", "name": "OpenAI", "activation": "auto",
            "package": "@opencode/ai/providers/openai/responses",
            "settings": {"transport": "websocket", "baseURL": "https://api.openai.com/v1"},
        }
        check("provider-unactivated", item("provider", "openai"), detail(workspace, openai))
        catalog = request(port, scoped("/api/model", workspace), BASIC)["body"]["data"]
        caps = {(row["providerID"], row["id"]): row["capabilities"] for row in catalog}
        for label, provider_id, model_id, expected in (
            ("legacy-vision", "legacy-catalog", "legacy-vision", {"tools": True, **legacy_vision["modalities"]}),
            ("legacy-text", "legacy-catalog", "legacy-text", {"tools": False}),
            ("legacy-provider-native-wins", "offline", "echo", {"tools": True}),
        ):
            capability = caps.get((provider_id, model_id), {})
            check(label, "/api/model", expected, actual={key: capability.get(key) for key in expected})
        check("provider-integration-policy-denied", scoped(item("provider", "openai"), other), unknown("provider", "openai"))
        check("provider-integration-distinct-alias", scoped(item("provider", "openai-alias"), other), detail(other, {
            "id": "openai-alias", "canonical": "openai", "name": openai["name"], "activation": "enabled",
            "package": openai["package"], "settings": openai["settings"],
        }))

        # Exercise shell selection after the catalog reads have loaded project configuration.
        ran = post(port, scoped("/api/shell", workspace), {"command": "true"}, BASIC)
        if ran.get("status") != 200:
            raise ValueError(f"configured shell failed to start: {ran.get('status')}")
        info = ran["body"]["data"]
        checked["direct-shell-selection"] = info["shell"]
        if info["shell"] != str(configured_shell):
            failures.append(f"direct shell used {info['shell']!r}, expected {str(configured_shell)!r}")
        for _ in range(40):
            finished = request(port, scoped(f"/api/shell/{info['id']}", workspace), BASIC)
            info = (finished.get("body") or {}).get("data", info)
            if info.get("status") != "running":
                break
            time.sleep(0.025)
        checked["direct-shell-exit"] = info.get("exit")
        if info.get("exit") != 91:
            failures.append("configured shell did not return its fixture exit code")
        skill_directory = state / "skill fixture λ"
        initialize_repository(skill_directory, env)
        report["builtin_skills"] = check_skills(port, skill_directory, check)
        remote_directory = state / "remote skill λ"
        initialize_repository(remote_directory, env)
        check_remote_skills(port, remote_directory, env["XDG_CACHE_HOME"], check)
        mcp_directory = state / "MCP skill fixture λ"
        initialize_repository(mcp_directory, env)
        check_mcp_skills(port, mcp_directory, check)
        check("legacy-agent-source-unchanged", "/api/config", {"unchanged": True},
              actual={"unchanged": source.read_bytes() == source_bytes})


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
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-catalog-details-") as temporary:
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
    if (problem := difference(results["candidate"].get("builtin_skills"), results["oracle"].get("builtin_skills"))) is not None:
        failures.append(f"built-in skill metadata or content differs: {problem}")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 catalog details fixture passed {len(results['oracle']['checked'])} paired assertions. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
