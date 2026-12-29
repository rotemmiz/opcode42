#!/usr/bin/env python3
"""Pair the pinned Browser plugin's native WebSocket attachment against stock."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import probe
from capture_v2_persistent_restart import until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, PASSWORD, USER, credential, initialize_repository, pair_checks, prepare, server


def excluded_browser_checks(port, workspace, wait_for_id):
    query = "?" + urlencode({"location[directory]": str(workspace.resolve())})

    def get(path):
        response = probe(port, "GET", path + query, USER, password=PASSWORD)
        if response["status"] != 200:
            raise RuntimeError(f"{path} did not return the excluded Browser catalog")
        return response["body"]["data"]

    def settled_plugins():
        get("/api/command")
        rows = get("/api/plugin")
        return rows if any(row.get("id") == wait_for_id and row["state"]["status"] == "active"
                           for row in rows) else None

    def initialized_skills():
        rows = get("/api/skill")
        return rows if any(row.get("id") == "opencode" for row in rows) else None

    plugins = until(settled_plugins, "plugin activation with Browser excluded")
    skills = until(initialized_skills, "skill activation with Browser excluded")
    return {
        "excluded Browser is absent from the plugin catalog": not any(p.get("id") == "opencode.browser" for p in plugins),
        "excluded Browser is absent from the skill catalog": not any(s.get("id") == "browser" for s in skills),
        "Browser exclusion is not treated as a package": not any(p["source"].get("target") == "-opencode.browser" for p in plugins),
    }


def exercise(daemon, state):
    env = isolated_environment(state)
    host = daemon.binary.with_name("opcode42-plugin-host")
    bundled = daemon.source == "candidate-executable" and (host / "worker.ts").is_file()
    if not bundled:
        host = Path(os.environ["OPCODE42_V2_PLUGIN_PROBE"]).resolve()
        env["OPCODE42_V2_PLUGIN_HOST"] = str(host / "worker.ts")
    bun = host.with_name("bun")
    env["OPENCODE_CONFIG_CONTENT"] = '{"experimental":{"browser_stream_tunnel":true}}'
    workspace, linked, *_ = prepare(state, env)
    excluded = state / "browser-excluded"
    initialize_repository(excluded, env)
    sentinel = state / "sentinel"
    sentinel.mkdir()
    sentinel_id = "fixture.browser-exclusion"
    (sentinel / "index.js").write_text(f'export default {{id: {json.dumps(sentinel_id)}, setup() {{}}}}\n')
    (excluded / "opencode.json").write_text(json.dumps({"plugins": ["-opencode.browser", str(sentinel)]}))
    script = state / "browser-tunnel.ts"
    shutil.copyfile(Path(__file__).parent / "fixtures" / "browser-tunnel" / "probe.ts", script)
    (state / "node_modules").symlink_to(host / "node_modules", target_is_directory=True)
    with server(daemon, state, workspace, env) as (port, _, _):
        payload = {"base": f"http://{HOST}:{port}", "directory": str(workspace.resolve()),
                   "otherDirectory": str(linked.resolve()), "authorization": "Basic " + credential()}
        try:
            result = subprocess.run([str(bun) if bun.is_file() else "bun", str(script)], env=env, input=json.dumps(payload),
                                    text=True, capture_output=True, timeout=25)
        except subprocess.TimeoutExpired as error:
            output = b"\n".join((error.stdout or b"", error.stderr or b"")).decode(errors="replace")
            raise RuntimeError(f"{daemon.source}: Browser probe timed out\n{output}") from error
        if result.returncode:
            raise RuntimeError(f"{daemon.source}: Browser probe failed\n{result.stderr}\n"
                               + (state / "server.log").read_text()[-3000:])
        exclusion = excluded_browser_checks(port, excluded, sentinel_id)
        if not all(exclusion.values()):
            raise RuntimeError(f"{daemon.source}: failed Browser exclusion checks: {exclusion}")
        checks = {**json.loads(result.stdout), **exclusion}
    return {**daemon.evidence(), "worker": "bundled" if bundled else "probe", "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 Browser tunnel", __doc__)
