#!/usr/bin/env python3
"""Exercise the published Promise and Effect SDKs against a verified V2 daemon."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import PASSWORD, ROOT, probe, sha256
from capture_tui_bootstrap import TEXTS, seed_transcript, server
from v2_daemon import select_daemon
from v2_fixture import initialize_workspace
from v2_scripted_model import scripted_model

SDK_VERSION = "2.4.5"
BUN_VERSION = "1.4.4"
PLUGIN = ROOT.parents[1] / "tools" / "tui-shots" / "fixture-v2-extension"
PLUGIN_ID = "opcode42-tui-extension-fixture"
PROBE_FILES = ("released_sdk_smoke.mjs", "released_sdk_events.mjs", "released_sdk_rpc.mjs")
PACKAGES = {
    "@opencode/client": SDK_VERSION,
    "@opencode/protocol": SDK_VERSION,
    "@opencode/schema": SDK_VERSION,
    "effect": "4.1.0",
}


def tree_sha256(root):
    digest = hashlib.sha256()
    for path in sorted(path for path in root.rglob("*") if path.is_file()):
        digest.update(path.relative_to(root).as_posix().encode() + b"\0" + bytes.fromhex(sha256(path)))
    return digest.hexdigest()


def installed_packages(node_modules):
    packages = {}
    for name, version in PACKAGES.items():
        root = (node_modules / name).resolve()
        manifest = json.loads((root / "package.json").read_bytes())
        if (manifest["name"], manifest["version"]) != (name, version):
            raise ValueError(f"expected installed {name}@{version}")
        packages[name] = {"version": version, "installed_tree_sha256": tree_sha256(root)}
    return packages


def request(port, method, route, body=None, *, expected=200):
    response = probe(port, method, route, "opencode", body)
    if response["status"] != expected or (expected != 204 and response["media_type"] != "application/json"):
        raise RuntimeError(f"{method} {route}: {response}")
    return response.get("body")


def activate_fixture_plugin(port, directory):
    scope = urlencode({"location[directory]": str(directory)})
    deadline = time.monotonic() + 12
    while time.monotonic() < deadline:
        # Command discovery initializes contributions in the scoped workspace.
        commands = request(port, "GET", f"/api/command?{scope}")["data"]
        plugins = request(port, "GET", f"/api/plugin?{scope}")["data"]
        active = [plugin for plugin in plugins if plugin["id"] == PLUGIN_ID
                  and plugin["state"]["status"] == "active"]
        if len(active) == 1 and any(command["name"] == "fixture-extension" for command in commands):
            plugin, = active
            if plugin["source"]["type"] != "local" or not plugin["features"]["server"]:
                raise RuntimeError(f"Unexpected fixture plugin registration: {plugin}")
            return {"id": PLUGIN_ID, "source": "local", "state": "active"}
        time.sleep(0.15)
    raise RuntimeError(f"Fixture plugin {PLUGIN_ID} did not activate in the selected workspace")


def seed_alternate_rpc_workspace(port, directory, environment, default_project_id):
    alternate = directory.parent / "SDK alternate λ"
    initialize_workspace(alternate, environment)
    scope = urlencode({"location[directory]": str(alternate)})
    location = request(port, "GET", f"/api/location?{scope}")
    if location["project"]["id"] == default_project_id:
        raise RuntimeError("The alternate fixture must resolve to a different Git project")
    activate_fixture_plugin(port, alternate)

    session_id, argument = "ses_sdk_rpc_alternate", "alternate workspace marker λ"
    created = request(port, "POST", "/api/session", {
        "id": session_id, "title": "SDK alternate RPC ownership", "location": {"directory": str(alternate)},
        "model": {"providerID": "fixture", "id": "scripted"},
    })["data"]
    if created["id"] != session_id or created["location"]["directory"] != str(alternate):
        raise RuntimeError(f"Unexpected alternate RPC session: {created}")

    session = f"/api/session/{session_id}"
    request(port, "POST", session + "/command", {"name": "fixture-extension", "text": argument}, expected=204)
    request(port, "POST", f"/api/experimental/session/{session_id}/wait", expected=204)
    outcome = request(port, "GET", session)["data"].get("outcome")
    messages = request(port, "GET", session + "/message?order=asc")["data"]
    prompts = [row["text"] for row in messages if row["type"] == "user"]
    replies = [part["text"] for row in messages if row["type"] == "assistant"
               for part in row["content"] if part["type"] == "text"]
    if (outcome, prompts, replies) != ("succeeded", ["Portable extension transformed: " + argument],
                                      ["scripted turn complete"]):
        raise RuntimeError(f"Alternate RPC fixture did not complete its scripted turn: {messages}")
    return {
        "directory": str(alternate), "sessionID": session_id, "text": argument,
        "missingDirectory": str(alternate / "uncreated SDK path λ"),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode archive or candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a local daemon executable")
    parser.add_argument("output", type=Path, help="directory for JSON evidence")
    parser.add_argument("--node-modules", required=True, type=Path, help="preinstalled released SDK and dependencies")
    parser.add_argument("--bun", type=Path, default=shutil.which("bun"), help="Bun 1.4.4 executable")
    args = parser.parse_args()
    if args.bun is None:
        parser.error("Bun 1.4.4 is required")
    modules, bun = args.node_modules.resolve(), args.bun.resolve()
    packages = installed_packages(modules)
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="opcode42-released-sdk-") as temporary:
        state = Path(temporary).resolve()
        try:
            daemon = select_daemon(args.archive, args.candidate_config, state)
        except (ValueError, OSError) as error:
            parser.error(str(error))
        home = state / "client-home"
        home.mkdir()
        environment = {"HOME": str(home), "PATH": os.environ["PATH"], "OPENCODE_PASSWORD": PASSWORD,
                       **{f"XDG_{key}_HOME": str(home / key.lower()) for key in ("CONFIG", "DATA", "STATE", "CACHE")}}
        bun_version = subprocess.check_output([bun, "--version"], env=environment, text=True).strip()
        if bun_version != BUN_VERSION:
            parser.error(f"expected Bun {BUN_VERSION}, got {bun_version}")
        (state / "node_modules").symlink_to(modules, target_is_directory=True)
        for name in PROBE_FILES:
            shutil.copyfile(ROOT / name, state / name)
        script = state / "released_sdk_smoke.mjs"
        with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=(50, 75, 75)) as model, server(
            daemon.binary, daemon.settings, state / "daemon", output / "opencode.log", "SDK smoke λ",
            model_config={**model, "plugins": [{"package": str(PLUGIN)}]},
        ) as (port, directory, server_env):
            info = request(port, "GET", "/api/info")
            location = request(port, "GET", "/api/location")
            seed = seed_transcript(location["project"]["id"], str(directory))
            request(port, "POST", "/api/experimental/session/import", seed)
            plugin = activate_fixture_plugin(port, directory)
            scope = urlencode({"location[directory]": str(directory)})
            initial = request(port, "POST", f"/api/rpc/{PLUGIN_ID}/status?{scope}", {"input": {}})
            if initial != {"output": {"command": "fixture-extension", "last": None}}:
                raise RuntimeError(f"Unexpected initial fixture plugin state: {initial}")
            rpc_alternate = seed_alternate_rpc_workspace(port, directory, server_env, location["project"]["id"])
            fixture = state / "fixture.json"
            fixture.write_text(json.dumps({
                "baseUrl": f"http://127.0.0.1:{port}", "pid": info["pid"], "version": daemon.settings["version"],
                "directory": str(directory), "sessionID": seed["info"]["id"], "title": seed["info"]["title"],
                "rpcAlternate": rpc_alternate,
                "messages": [{"id": row["id"], "type": row["type"], "text": text}
                             for row, text in zip(seed["messages"], TEXTS)],
            }))
            result = subprocess.check_output([bun, "run", "--no-install", script, fixture],
                                             cwd=state, env=environment, text=True, timeout=20)
        evidence = {
            **daemon.evidence(), "packages": packages,
            "plugin": {**plugin, "distinct_alternate_project": True},
            "plugin_sha256": {name: sha256(PLUGIN / name) for name in ("package.json", "server.js")},
            "probe_sha256": {name: sha256(ROOT / name) for name in PROBE_FILES},
            "runtime": {"bun": bun_version, "sha256": sha256(bun)}, **json.loads(result),
        }
        lock = modules.parent / "bun.lock"
        if lock.is_file():
            evidence["source_lock_sha256"] = sha256(lock)
        (output / "evidence.json").write_text(json.dumps(evidence, indent=2) + "\n")
    print(output / "evidence.json")


if __name__ == "__main__":
    main()
