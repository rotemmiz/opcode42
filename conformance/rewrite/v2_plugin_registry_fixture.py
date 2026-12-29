#!/usr/bin/env python3
"""Pair package installation, checks, reliable reload, and rollback through a local registry."""

import hashlib
import io
import json
from pathlib import Path
import tarfile
from concurrent.futures import ThreadPoolExecutor
from threading import Event
from urllib.parse import urlencode

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import FixtureHTTPHandler, PASSWORD, USER, initialize_repository, loopback_http, pair_checks, server

PACKAGE = "opcode42-registry-fixture"
SECONDARY = "opcode42-registry-neighbor"
CATALOG = "/api/plugin"


def gui(version):
    return f"module.exports = () => {json.dumps(version)};\n"


def archive(name, version, setup_log):
    manifest = {"name": name, "version": version, "type": "module",
                "exports": {"./server": "./server.js", "./gui-experimental": "./gui.cjs"}}
    load = 'throw new Error("Broken registry fixture");\n' if version == "3.0.0" else ""
    files = {
        "package.json": json.dumps(manifest),
        "server.js": (
            'import { appendFileSync } from "node:fs";\n'
            f'{load}export default {{ id: "{name}", async setup() {{\n'
            f'  appendFileSync({json.dumps(str(setup_log))}, JSON.stringify(["{name}", "{version}", process.pid]) + "\\n");\n'
            '} };\n'
        ),
        "gui.cjs": gui(version),
    }
    result = io.BytesIO()
    with tarfile.open(fileobj=result, mode="w:gz") as package:
        for name, content in files.items():
            data = content.encode()
            entry = tarfile.TarInfo("package/" + name)
            entry.size = len(data)
            package.addfile(entry, io.BytesIO(data))
    return result.getvalue()


def exercise(daemon, state):
    home, workspace, neighbor = (state / name for name in ("home", "workspace", "neighbor"))
    locations = (workspace, neighbor)
    env = isolated_environment(home)
    initialize_repository(workspace, env)
    initialize_repository(neighbor, env)
    env["OPENCODE_CONFIG_CONTENT"] = json.dumps({"plugins": [PACKAGE, SECONDARY]})
    checks, downloads = {}, []
    published = {PACKAGE: {}, SECONDARY: {}}
    setup_log = state / "setup.jsonl"
    started, release = Event(), Event()

    class Registry(FixtureHTTPHandler):
        def do_GET(self):
            name, _, suffix = self.path.lstrip("/").partition("/")
            releases = published.get(name, {})
            if not suffix and releases:
                versions = {version: {"name": name, "version": version,
                             "dist": {"tarball": f"{origin}/{name}/-/{version}.tgz",
                                      "shasum": hashlib.sha1(data).hexdigest()}}
                            for version, data in releases.items()}
                return self.reply(200, {"name": name, "dist-tags": {"latest": next(reversed(versions))},
                                        "versions": versions})
            if suffix.startswith("-/"):
                version = suffix.removeprefix("-/").removesuffix(".tgz")
                if name == PACKAGE and version == "2.0.0":
                    started.set()
                    if not release.wait(20):
                        return self.reply(503, {"error": "fixture update blocked"})
                if name == PACKAGE and version == "4.0.0":
                    return self.reply(503, {"error": "fixture tarball unavailable"})
                if version in releases:
                    downloads.append((name, version))
                    return self.reply(200, releases[version], "application/octet-stream")
            return self.reply(404, {"error": "fixture package missing"})

    def publish(version, name=PACKAGE):
        published[name][version] = archive(name, version, setup_log)

    def setup_pids(name, version):
        records = map(json.loads, setup_log.read_text().splitlines())
        return sorted(pid for plugin, installed, pid in records if (plugin, installed) == (name, version))

    def call(method, path, value=None, *, directory=workspace, expected=200, user=USER):
        query = urlencode({"location[directory]": str(directory)})
        result = probe(port, method, f"{path}{'&' if '?' in path else '?'}{query}", user,
                       value, password=PASSWORD)
        require(result["status"] == expected, f"{method} {path}: expected {expected}, got {result!r}")
        return result.get("body")

    def row(body, name=PACKAGE):
        return next((item for item in body["data"] if item["source"].get("target") == name), None)

    def inventory(directory, name=PACKAGE):
        return row(call("GET", CATALOG, directory=directory), name)

    def wait_version(directory, version, name=PACKAGE):
        call("GET", "/api/command", directory=directory)

        def active():
            current = inventory(directory, name)
            if current and current["state"]["status"] == "active" and current["source"].get("version") == version:
                return current
        return until(active, f"{name} {version} active in {directory.name}", timeout=20)

    def bundle(directory, version):
        info = call("GET", CATALOG + "/gui?" + urlencode({"id": PACKAGE}), directory=directory)["data"]
        require(info["code"] == gui(version) and info["options"] == {}, f"wrong version of loaded GUI {info!r}")
        return info["revision"]

    def update(*targets, expected=204):
        return call("POST", CATALOG + "/update", {"targets": list(targets) or [PACKAGE]}, expected=expected)

    publish("1.0.0")
    publish("1.0.0", SECONDARY)
    with loopback_http(Registry) as origin:
        env.update(npm_config_registry=origin, npm_config_fetch_retries="0")
        with server(daemon, state, workspace, env) as (port, pid, ready):
            require(ready.get("body", {}).get("pid") == pid and ready["body"]["version"] == daemon.settings["version"],
                    f"wrong fixture process {ready!r}")
            checks["initial scoped install"] = [wait_version(scope, "1.0.0") for scope in locations]
            for scope in locations:
                wait_version(scope, "1.0.0", SECONDARY)
            initial_pids = {name: setup_pids(name, "1.0.0") for name in (PACKAGE, SECONDARY)}
            require(all(len(pids) == len(locations) for pids in initial_pids.values()), f"unexpected initial setups: {initial_pids!r}")
            earlier = [bundle(scope, "1.0.0") for scope in locations]
            checks["initial archive fetched once"] = sorted(downloads) == [(PACKAGE, "1.0.0"), (SECONDARY, "1.0.0")]
            require(checks["initial archive fetched once"], f"repeated installation {downloads!r}")
            checks["unknown check"] = call("POST", CATALOG + "/check", {"target": "missing-fixture"}, expected=400)
            checks["unknown update"] = call("POST", CATALOG + "/update",
                                            {"targets": [PACKAGE, "missing-fixture", "other-fixture"]}, expected=400)
            checks["bad payload"] = call("POST", CATALOG + "/update", {"targets": PACKAGE}, expected=400)
            checks["authentication"] = call("POST", CATALOG + "/check", {}, expected=401, user=None)
            checks["empty batch"] = call("POST", CATALOG + "/update", {"targets": []}, expected=204)
            checks["up to date"] = row(call("POST", CATALOG + "/check", {"target": PACKAGE}))
            require(not checks["up to date"]["source"].get("outdated"), "initial installed package was marked outdated")
            publish("2.0.0")
            checks["check all publishes availability"] = row(call("POST", CATALOG + "/check", {}))
            require(checks["check all publishes availability"]["source"]["outdated"], "check did not discover update")
            with ThreadPoolExecutor(max_workers=1) as pool:
                pending = pool.submit(update)
                try:
                    require(started.wait(7), "update never requested the replacement archive")
                    def during_update():
                        entry = inventory(workspace)
                        return entry if entry and entry["source"].get("updating") else None

                    # Stock projects update flags into each location asynchronously.
                    initiating = until(during_update, f"{daemon.source} updating the initiating location", timeout=5)
                    pending_rows = {"initiating": initiating, "neighbor": inventory(neighbor)}
                    require(all(entry and entry["state"]["status"] == "active" and entry["source"]["version"] == "1.0.0"
                                for entry in pending_rows.values()), f"update displaced the active version: {pending_rows!r}")
                    require([bundle(scope, "1.0.0") for scope in locations] == earlier,
                            "GUI was replaced before the download completed")
                    checks["updating retains working version"] = True
                finally:
                    release.set()
                pending.result(timeout=10)
            checks["reload in both locations"] = [wait_version(scope, "2.0.0") for scope in locations]
            reloaded_pids = {PACKAGE: setup_pids(PACKAGE, "2.0.0"), SECONDARY: setup_pids(SECONDARY, "1.0.0")}
            require(set(reloaded_pids[SECONDARY]) == set(initial_pids[SECONDARY]),
                    f"update moved an unchanged peer: {initial_pids!r} -> {reloaded_pids!r}")
            if set(initial_pids[PACKAGE]) == set(initial_pids[SECONDARY]):
                require(set(reloaded_pids[PACKAGE]) == set(initial_pids[PACKAGE]),
                        f"registry update left shared workers: {initial_pids!r} -> {reloaded_pids!r}")
            revision = bundle(workspace, "2.0.0")
            require(revision not in earlier and bundle(neighbor, "2.0.0") == revision, "GUI revision did not follow update")
            checks["GUI revision followed update"] = True
            publish("3.0.0")
            update()
            until(lambda: any((home / "cache" / "opencode" / "npm").rglob("*.rejected")),
                  "reject broken package generation", timeout=15)
            checks["broken version preserves workers"] = [wait_version(scope, "2.0.0") for scope in locations]
            require(all(bundle(scope, "2.0.0") == revision for scope in locations),
                    "failed activation replaced the previous bundle")
            publish("4.0.0")
            publish("2.0.0", SECONDARY)
            failure = update(PACKAGE, SECONDARY, expected=503)
            require(failure["_tag"] == "ServiceUnavailableError" and failure["service"] == "plugin"
                    and PACKAGE in failure["message"], f"wrong update failure {failure!r}")
            checks["failed update is scoped"] = {key: failure[key] for key in ("_tag", "service")}
            checks["batch settled the other package"] = wait_version(workspace, "2.0.0", SECONDARY)
            require(bundle(workspace, "2.0.0") == revision, "failed installation replaced the previous bundle")
        with server(daemon, state, workspace, env) as (port, pid, ready):
            wait_version(workspace, "2.0.0")
            checks["known-good version after restart"] = row(call("POST", CATALOG + "/check", {"target": PACKAGE}))
            require(bundle(workspace, "2.0.0") == revision, "restart lost the known-good package")
    return {**daemon.evidence(), "checks": checks, "pending_rows": pending_rows,
            "setup_pids": {"initial": initial_pids, "reloaded": reloaded_pids}}


if __name__ == "__main__":
    pair_checks(exercise, "V2 plugin packages", __doc__)
