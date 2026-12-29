#!/usr/bin/env python3
"""Pair integration discovery, credential setup, and command sign-in with OpenCode."""

import argparse
import json
from pathlib import Path
import re
import shutil
import tempfile
from threading import Event
import time
from urllib.parse import urlencode

from capture import probe
from capture_v2_persistent_restart import process, require, until, vanished
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, initialize_repository, server
from v2_daemon import select_daemon
from v2_codex_fixture import exercise_codex, exercise_codex_browser
from v2_instruction_fixture import provider
from v2_integration_oauth_fixture import exercise_oauth
from v2_integration_refresh_fixture import exercise_refresh


PLUGIN = Path(__file__).resolve().parent / "fixtures" / "plugin-integration"
ROUTE = "/api/integration"
SESSION = "/api/session/ses_integration_fixture"
ENV_KEY = "fixture-environment-placeholder"
FIRST = "fixture-first-placeholder"
SECOND = "fixture-second-placeholder"


def request(port, method="GET", route=ROUTE, body=None, user=USER):
    return probe(port, method, route, user, body, password=PASSWORD)


def ready(port, expected=(), route=ROUTE):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        reply = request(port, route=route)
        require(reply["status"] == 200, f"integration catalog returned {reply!r}")
        entries = {entry["id"]: entry for entry in reply["body"]["data"]}
        if all(id in entries for id in ("openai", "amazon-bedrock", "claude-agent", *expected)) and any(
            method.get("id") == "chatgpt-headless" for method in entries["openai"]["methods"]
        ):
            return reply["body"]
        time.sleep(0.025)
    raise ValueError("integration catalog did not finish loading")


def record_catalog(daemon, state, output):
    env = isolated_environment(state / "home")
    # Capture Azure's optional method without consulting any installed CLI or account.
    bin_dir = state / "bin"
    bin_dir.mkdir()
    az = bin_dir / "az"
    az.write_text("#!/bin/sh\nexit 1\n")
    az.chmod(0o700)
    env["PATH"] = str(bin_dir) + ":" + env["PATH"]
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    with server(daemon, state, workspace, env) as (port, _, _):
        entries = ready(port)["data"]
    rows = [{key: value for key, value in entry.items() if key != "connections"} for entry in entries]
    lines = [json.dumps(entry, ensure_ascii=False, separators=(",", ":")) for entry in rows]
    output.write_text("[\n" + ",\n".join(lines) + "\n]\n")
    print(f"Captured {len(rows)} integration definitions from {daemon.settings['version']}")


def exercise(daemon, state):
    env = isolated_environment(state / "home")
    env.update(HTTP_PROXY="http://127.0.0.1:1", HTTPS_PROXY="http://127.0.0.1:1",
               OPCODE42_FIXTURE_INTEGRATION_KEY=ENV_KEY)
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    nested = workspace / "nested workspace λ"
    nested.mkdir()
    (nested / "opencode.json").write_text(json.dumps({"providers": {
        "local-integration": {"name": "Local only"},
        "azure": {"settings": {"resourceName": "fixture-resource"}},
    }}))
    checks, observed, ids = {}, [], {}

    def normalize(value):
        if isinstance(value, list):
            return [normalize(item) for item in value]
        if isinstance(value, dict):
            return {key: normalize(item) for key, item in value.items()}
        if isinstance(value, str):
            return ids.get(value, value.replace(str(workspace), "<workspace>"))
        return value

    def call(label, method, route, expected, body=None, *, user=USER, record=True):
        reply = request(port, method, route, body, user)
        require(reply["status"] == expected, f"{label}: expected {expected}, got {reply!r}")
        if record:
            checks[label] = normalize(reply)
        return reply.get("body")

    def generate(label, key):
        before = len(observed)
        result = call(label, "POST", SESSION + "/generate", 200, {"prompt": "Check integration selection."}, record=False)
        require(observed[before:] == [f"Bearer {key}"], f"{label}: wrong credential in model request")
        checks[label] = result["data"]["text"]

    def connect(label, integration, method, payload):
        path = ROUTE + "/" + integration
        call(label, "POST", path + "/connect/" + method, 204, payload)
        info = call(label + "-detail", "GET", path, 200, record=False)["data"]
        created = info["connections"][0]
        require(created["type"] == "credential" and created["method"] == method, f"{label}: new connection was not selected")
        ids[created["id"]] = f"<{label}>"
        checks[label + "-detail"] = normalize(info)
        return created["id"]

    with provider(Event(), Event(), Event(), Event(), authorization=observed) as (config, _, _):
        config["providers"]["fixture"]["name"] = "Fixture local"
        config["providers"]["fixture"]["env"] = ["OPCODE42_FIXTURE_INTEGRATION_KEY"]
        config["policies"] = [{"action": "integration.connect", "resource": "xai", "effect": "deny"}]
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
        with server(daemon, state, workspace, env) as (port, _, _):
            checks["catalog"] = normalize(ready(port, ("fixture",)))
            require("xai" not in {entry["id"] for entry in checks["catalog"]["data"]}, "catalog exposed denied integration")
            call("unauthorized", "GET", ROUTE, 401, user=None)
            call("denied-details", "GET", ROUTE + "/xai", 200)
            call("missing", "GET", ROUTE + "/unknown-fixture", 404)
            call("invalid-location", "GET", ROUTE + "?location=invalid", 400)
            call("missing-location", "GET", ROUTE + "?" + urlencode({"location[directory]": str(workspace / "absent")}), 404)
            query = "?" + urlencode({"location[directory]": str(nested)})
            ready(port, ("local-integration",), ROUTE + query)
            call("location-integration", "GET", ROUTE + "/local-integration" + query, 200)
            call("configured-azure", "GET", ROUTE + "/azure" + query, 200)
            call("location-isolation", "GET", ROUTE + "/local-integration", 404)
            call("session", "POST", "/api/session", 200, {"id": SESSION.rsplit("/", 1)[1]}, record=False)
            generate("env-over-config", ENV_KEY)
            call("denied-connect", "POST", ROUTE + "/xai/connect/key", 400, {"key": FIRST})
            call("unknown-connect", "POST", ROUTE + "/unknown-fixture/connect/key", 404, {"key": FIRST})
            call("invalid-key", "POST", ROUTE + "/fixture/connect/key", 400, {"key": False})
            call("unexpected-answer", "POST", ROUTE + "/fixture/connect/key", 400,
                 {"key": FIRST, "answer": {"unused": "value"}})
            connect("key-first", "fixture", "key", {"key": FIRST})
            generate("saved-over-env", FIRST)
            second = connect("key-second", "fixture", "key", {"key": SECOND})
            generate("second-selected", SECOND)
            call("key-form-required", "POST", ROUTE + "/azure/connect/key", 400, {"key": FIRST})
            connect("azure-key", "azure", "key", {"key": FIRST, "label": "Fixture Azure",
                                                "answer": {"resourceName": "fixture-resource"}})
            call("unknown-external", "POST", ROUTE + "/amazon-bedrock/connect/external", 400, {"methodID": "absent"})
            call("external-form-required", "POST", ROUTE + "/amazon-bedrock/connect/external", 400, {"methodID": "aws-profile"})
            connect("bedrock-profile", "amazon-bedrock", "external",
                    {"methodID": "aws-profile", "answer": {"profile": "fixture-profile"}})
            call("unknown-integration-external", "POST", ROUTE + "/unknown-fixture/connect/external", 404,
                 {"methodID": "absent"})
            call("delete-selected", "DELETE", "/api/credential/" + second, 204)
            generate("first-selected-after-removal", FIRST)
            before = call("remaining-connection", "GET", ROUTE + "/fixture", 200)
            saved = call("credential-records", "GET", "/api/credential", 200, record=False)
            checks["credential-records"] = normalize(saved)

        with server(daemon, state, workspace, env) as (port, _, _):
            ready(port, ("fixture",))
            after = call("restarted", "GET", ROUTE + "/fixture", 200)
            require(before == after, "connection links changed after restart")
            generate("first-selected-after-restart", FIRST)
            call("external-restarted", "GET", ROUTE + "/amazon-bedrock", 200)
    for label, result in checks.items():
        if label != "credential-records":
            require(FIRST not in json.dumps(result) and SECOND not in json.dumps(result) and ENV_KEY not in json.dumps(result),
                    f"{label}: integration response disclosed a credential")
    return checks


def plugin_environment(daemon, state, plugin_host):
    env = isolated_environment(state / "home")
    env.update(HTTP_PROXY="http://127.0.0.1:1", HTTPS_PROXY="http://127.0.0.1:1")
    plugin = state / "plugin"
    shutil.copytree(PLUGIN, plugin)
    (state / "node_modules").symlink_to(plugin_host.parent / "node_modules", target_is_directory=True)
    if daemon.source == "candidate-executable":
        env["OPCODE42_V2_PLUGIN_HOST"] = str(plugin_host)
    return plugin, env


def exercise_command(daemon, state, plugin_host):
    plugin, env = plugin_environment(daemon, state, plugin_host)
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    nested = workspace / "nested sign-in"
    nested.mkdir()
    (nested / "opencode.json").write_text(json.dumps({
        "plugins": [{"package": str(plugin)}],
        "policies": [{"action": "integration.connect", "resource": "openai", "effect": "deny"}],
    }))
    gate, pids = state / "allow-command", state / "command-processes"
    env.update(FIXTURE_SIGNIN_GATE=str(gate), FIXTURE_SIGNIN_PIDS=str(pids), FIXTURE_SIGNIN_CWD=str(workspace))
    base = ROUTE + "/fixture-command"
    path = base + "/connect/command"
    query = "?" + urlencode({"location[directory]": str(nested)})
    checks, ids, clocks = {}, {}, {}

    def normalize(value):
        if isinstance(value, dict):
            return {key: normalize(item) for key, item in value.items()}
        if isinstance(value, list):
            return [normalize(item) for item in value]
        if isinstance(value, str):
            for id, token in ids.items():
                value = value.replace(id, token)
            return value.replace(str(workspace), "<workspace>")
        return value

    def call(label, method, route, expected, body=None, *, scope=query, user=USER, record=True):
        reply = request(port, method, route + scope, body, user)
        require(reply["status"] == expected, f"{label}: expected {expected}, got {reply!r}")
        if record:
            checks["command-" + label] = normalize(reply)
        return reply.get("body")

    def remember(label, body):
        data = body["data"]
        time = data["time"]
        require(time.keys() == {"created", "expires"} and time["expires"] - time["created"] == 600_000,
                f"{label}: invalid attempt time {time!r}")
        clocks[label] = time
        data["time"] = {"duration": 600_000}
        checks["command-" + label + "-start"] = normalize(body)

    def start(label, method, **payload):
        body = call(label, "POST", path, 200, {"methodID": method, **payload}, record=False)
        attempt = body["data"]["attemptID"]
        require(re.fullmatch(r"con_[0-9a-f]{12}[A-Za-z0-9]{14}", attempt), "invalid command attempt ID")
        ids[attempt] = f"<{label}>"
        remember(label, body)
        return path + "/" + attempt

    def see(label, route, status, message=None):
        def find():
            body = call(label, "GET", route, 200, record=False)
            data = body["data"]
            if data["status"] == "pending" and (status != "pending" or data.get("message") != message):
                return None
            require(data == {"status": status, "time": clocks[label],
                             **({"message": message} if message is not None else {})},
                    f"{label}: unexpected status {data!r}")
            data["time"] = {"duration": 600_000}
            return body

        checks["command-" + label + "-" + status] = normalize(until(find, f"{label} {status}"))

    with server(daemon, state, workspace, env) as (port, _, _):
        def plugin_ready():
            reply = request(port, route=base + query)
            require(reply["status"] in (200, 404), f"unexpected plugin discovery: {reply!r}")
            return reply["body"] if reply["status"] == 200 else None

        catalog = until(plugin_ready, "command integration discovery")
        checks["command-discovery"] = normalize(catalog)
        require([item["id"] for item in catalog["data"]["methods"]] ==
                ["success", "failure", "silent-failure", "empty", "cancel"], "plugin did not replace and remove methods")
        call("missing-root", "GET", base, 404, scope="")
        call("removed-integration", "GET", ROUTE + "/fixture-removed", 404)
        call("unauthorized", "POST", path, 401, {"methodID": "success"}, user=None)
        call("invalid-payload", "POST", path, 400, {"methodID": True})
        call("unknown-method", "POST", path, 404, {"methodID": "removed"})
        call("denied", "POST", ROUTE + "/openai/connect/command", 400, {"methodID": "success"})
        success = start("success", "success")
        see("success", success, "pending", "Waiting for local sign-in\n")
        call("other-location-cancel", "DELETE", success, 204, scope="")
        gate.touch()
        see("success", success, "complete")
        call("terminal-cancel", "DELETE", success, 204)
        see("success", success, "complete")
        for method, message in (("failure", "Fixture command failed"),
                                ("silent-failure", "Authentication command exited 9"),
                                ("empty", "Authentication command returned no credential")):
            see(method, start(method, method), "failed", message)
        def command_processes():
            if pids.is_file():
                rows = pids.read_text().split()
                if len(rows) == 2:
                    owned = [process(int(pid)) for pid in rows]
                    if all(owned):
                        return owned
            return None

        cancelled = start("cancelled", "cancel")
        owned = until(command_processes, "the authentication command and its child")
        call("cancel", "DELETE", cancelled, 204)
        call("cancelled-status", "GET", cancelled, 404)
        until(lambda: vanished(owned), "authentication process group shutdown")
        checks["command-processes-stopped"] = True
        readback = call("saved", "GET", "/api/credential", 200, scope="", record=False)
        expected = {"integrationID": "fixture-command", "label": "Fixture command", "active": True,
                    "value": {"type": "key", "key": "fixture-command-key"}}
        require(len(readback["data"]) == 1, f"unexpected credentials: {readback!r}")
        entry = readback["data"][0]
        ids[entry["id"]] = "<credential>"
        require({k: v for k, v in entry.items() if k != "id"} == expected, f"wrong key or command cwd: {entry!r}")
        checks["command-saved"] = normalize(readback)
        call("connections", "GET", base, 200)

        pids.unlink()
        evicted = start("evicted", "cancel")
        owned = until(command_processes, "the authentication command before workspace eviction")
        call("evict-location", "DELETE", "/api/debug/location", 204)
        until(lambda: vanished(owned), "command shutdown after workspace eviction")
        until(plugin_ready, "command integration after eviction")
        call("evicted-status", "GET", evicted, 404)

    with server(daemon, state, workspace, env) as (port, _, _):
        until(plugin_ready, "command integration after restart")
        call("restart-attempt", "GET", success, 404)
        call("restart-connections", "GET", base, 200)
    return checks


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    for name in ("candidate", "candidate-config", "output", "plugin-host"):
        parser.add_argument("--" + name, type=Path)
    recording = parser.add_mutually_exclusive_group()
    recording.add_argument("--record-catalog", type=Path)
    recording.add_argument("--record-codex-catalog", type=Path)
    args = parser.parse_args()
    if not (args.record_catalog or args.record_codex_catalog) and not all((args.candidate, args.candidate_config, args.output)):
        parser.error("--candidate, --candidate-config and --output are required for pairing")
    report = {}
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-integration-") as tmp:
        root = Path(tmp).resolve()
        stock = root / "stock"
        stock.mkdir()
        oracle = select_daemon(args.oracle, None, stock)
        if args.record_catalog:
            record_catalog(oracle, stock, args.record_catalog)
            return
        if args.record_codex_catalog:
            exercise_codex(oracle, stock, request, record_catalog=args.record_codex_catalog)
            return
        candidate_dir = root / "candidate"
        candidate_dir.mkdir()
        candidate = select_daemon(args.candidate, args.candidate_config, candidate_dir)
        for label, daemon, state in (("oracle", oracle, stock), ("candidate", candidate, candidate_dir)):
            checks = exercise(daemon, state)
            codex_state = state / "codex"
            codex_state.mkdir()
            checks.update(exercise_codex(daemon, codex_state, request))
            browser_state = state / "codex-browser"
            browser_state.mkdir()
            checks.update(exercise_codex_browser(daemon, browser_state, request, ready))
            if args.plugin_host:
                command_state = state / "command"
                command_state.mkdir()
                plugin_host = args.plugin_host.resolve()
                checks.update(exercise_command(daemon, command_state, plugin_host))
                oauth_state = state / "oauth"
                oauth_state.mkdir()
                plugin, env = plugin_environment(daemon, oauth_state, plugin_host)
                checks.update(exercise_oauth(daemon, oauth_state, plugin, env, request))
                refresh_state = state / "refresh"
                refresh_state.mkdir()
                plugin, env = plugin_environment(daemon, refresh_state, plugin_host)
                checks.update(exercise_refresh(daemon, refresh_state, plugin, env, request))
            report[label] = {**daemon.evidence(), "checks": checks}
    stock, go = (report[label]["checks"] for label in ("oracle", "candidate"))
    failures = [key for key in sorted(stock.keys() | go.keys()) if stock.get(key) != go.get(key)]
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": failures}, indent=2) + "\n")
    if failures:
        raise SystemExit(f"Integration probes differed for {', '.join(failures)}. Evidence: {args.output}")
    print(f"V2 integrations passed {len(stock)} paired checks. Evidence: {args.output}")


if __name__ == "__main__":
    main()
