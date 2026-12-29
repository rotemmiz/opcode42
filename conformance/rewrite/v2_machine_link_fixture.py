#!/usr/bin/env python3
"""Pair the same encrypted file worker with stock and Go across restart."""

from hashlib import sha256
from pathlib import Path
from urllib.parse import urlencode
import http.client
import json
import os
import time

from capture import probe
from released_process_fixture import fixture_process, isolated_environment, ProcessOutput
from v2_bootstrap_fixture import PASSWORD, USER, credential, pair_checks, server

BASE = "/api/experimental/machine"
FILE = "fixture:~/media.bin"
BYTES = b"machine-file0123456789!\n" * 72000


def download(port, route, status, headers=None, method="GET"):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=15)
    try:
        connection.request(method, route, headers=headers or {})
        response = connection.getresponse()
        content = response.read()
        if response.status != status:
            raise AssertionError(f"expected download HTTP {status}, got {response.status}")
        names = ["content-type", "content-range", "etag", "last-modified"]
        return content, {name: response.getheader(name) for name in names}
    finally:
        connection.close()


def exercise(daemon, state):
    env = isolated_environment(state)
    env["OPENCODE_FLAGS"] = "machines"
    workspace = state / "workspace"
    workspace.mkdir()
    peer = Path(os.environ["OPCODE42_V2_MACHINE_PEER"]).resolve(strict=True)
    checks = {}

    def call(label, method, route=BASE, *, payload=None, status=200):
        response = probe(port, method, route, USER, payload, password=PASSWORD)
        if response["status"] != status:
            raise AssertionError(f"{label} returned HTTP {response['status']}, expected {status}")
        if status != 200:
            checks[label] = (status, response.get("body"))
        return response.get("body", {}).get("data")

    def expect_state(expected):
        for _ in range(80):
            rows = call("list", "GET")
            if len(rows) == 1 and rows[0]["status"]["type"] == expected:
                return rows[0]
            time.sleep(0.025)
        raise AssertionError(f"Machine did not become {expected}: {rows!r}")

    def attach_worker(process, *, reconnect=False, version=None, windows=False):
        worker = {"port": port, "join": invite["join"], "reconnect": reconnect, "version": version, "windows": windows}
        process.stdin.write(json.dumps(worker).encode() + b"\n")
        process.stdin.flush()
        if ProcessOutput(process.stdout).line() != b"paired":
            raise AssertionError("Worker did not accept the Machine handshake")
        return expect_state("online")

    update_route = BASE + "/fixture/update"

    def list_route(target):
        return BASE + "/file/list?" + urlencode({"path": target})

    def expected_directory(prefix):
        names = [("a-link", "directory"), ("b-dir", "directory"), ("Public", "directory"),
                 ("c-link", "file"), ("z-file", "file")]
        return [{"path": prefix + name, "type": kind} for name, kind in names]

    with server(daemon, state, workspace, env) as (port, _, _):
        call("missing machine update", "POST", update_route, payload={}, status=404)
        call("missing machine directory", "GET", list_route("fixture:/missing"), status=404)
        checks["initial registry"] = call("empty registry", "GET")
        reach = {"type": "url", "url": f"http://127.0.0.1:{port}"}
        payload = {"name": "fixture", "reach": [reach]}
        opened = int(time.time() * 1000)
        invite = call("invite", "POST", payload=payload)
        if (invite["name"] != "fixture" or invite["expires"] < opened + 300_000
                or invite["expires"] > int(time.time() * 1000) + 300_000 or reach not in invite["reach"]):
            raise AssertionError("Invitation did not preserve its name, lifetime, and WebSocket reach")
        checks["invitation"] = True
        checks["unpaired"] = expect_state("unpaired")
        call("unpaired worker update", "POST", update_route, payload={}, status=503)
        call("unpaired directory", "GET", list_route("fixture:~/"), status=503)
        call("invalid version", "POST", update_route, payload={"version": "v0.3.0"}, status=400)
        call("invalid mode", "POST", update_route, payload={"mode": "wait"}, status=400)

        with fixture_process(peer, [], workspace, env, state / "peer.log") as process:
            checks["online"] = attach_worker(process)
            call("paired invite conflict", "POST", payload=payload, status=409)
            checks["directory targets and order"] = call("list linked directory", "GET", list_route("fixture:~/"))
            if checks["directory targets and order"] != expected_directory("fixture:/fixture/"):
                raise AssertionError("Directory dropped an accessible symlink, included a dangling link, or changed order")
            checks["empty directory"] = call("empty directory", "GET", list_route("fixture:~/empty"))
            call("directory wrong kind", "GET", list_route("fixture:~/media.bin"), status=404)
            call("directory permission denied", "GET", list_route("fixture:~/locked"), status=403)
            call("missing directory path", "GET", BASE + "/file/list", status=400)
            call("relative directory path", "GET", list_route("fixture:media"), status=400)
            checks["default up to date"] = call("current worker uses default", "POST", update_route, payload={})
            checks["explicit equal version"] = call("current worker explicit", "POST", update_route, payload={"version": "0.2.0"})
            checks["default drain"] = call("drain update", "POST", update_route, payload={"version": "0.3.0"})
            checks["force update"] = call("force update", "POST", update_route, payload={"version": "0.3.0", "mode": "force"})
            call("worker refused update", "POST", update_route, payload={"version": "1.0.0"}, status=409)
            if checks["default drain"] != {
                "machine": "fixture", "version": "0.3.0", "state": "draining", "runningProcesses": 2, "activeForwards": 0,
            } or checks["force update"]["state"] != "restarting" or checks["default up to date"] != {
                "machine": "fixture", "version": "0.2.0", "state": "up-to-date",
            }:
                raise AssertionError("The worker's first answer did not preserve mode, progress, or default version")
            ticket = call("issue file URL", "POST", BASE + "/file/ticket?" + urlencode({"path": FILE}))
            url = ticket["url"]
            contents, headers = download(port, url, 200)
            if contents != BYTES:
                raise AssertionError("Full remote stream did not preserve the file")
            checks["full file"] = {"sha256": sha256(contents).hexdigest(), "headers": headers}
            window, range_headers = download(port, url, 206, {"Range": "bytes=5-33"})
            if window != BYTES[5:34]:
                raise AssertionError("The same ticket returned the wrong byte range")
            checks["range"] = range_headers
            checks["conditional"] = download(port, url, 304, {"If-None-Match": headers["etag"]})[0].decode()
            wrong_path = url.replace("media.bin", "different.bin")
            unauthorized, _ = download(port, wrong_path, 401)
            checks["wrong path ticket"] = json.loads(unauthorized)
            forbidden, _ = download(port, wrong_path, 401, {"Authorization": f"Basic {credential()}"})
            checks["wrong ticket with credentials"] = json.loads(forbidden)
            head, head_headers = download(port, url, 200, method="HEAD")
            if head or head_headers["etag"] != headers["etag"]:
                raise AssertionError("Ticketed HEAD did not preserve the file validator")
            checks["ticketed HEAD"] = head_headers["etag"]
            process.terminate()
            process.wait(timeout=5)
        checks["offline"] = expect_state("offline")
        with fixture_process(peer, [], workspace, env, state / "legacy-windows-peer.log") as process:
            attach_worker(process, reconnect=True, version="", windows=True)
            call("legacy worker cannot update", "POST", update_route, payload={}, status=409)
            checks["windows directory resource paths"] = call("list Windows directory", "GET", list_route("fixture:~/"))
            if checks["windows directory resource paths"] != expected_directory("fixture:C:/fixture/"):
                raise AssertionError("Windows directory paths did not use forward slashes")
            call("Windows share refused", "GET", list_route(r"fixture:\\outside\share"), status=400)
            process.terminate()
            process.wait(timeout=5)

    with server(daemon, state, workspace, env) as (port, _, _):
        checks["offline after restart"] = expect_state("offline")
        with fixture_process(peer, [], workspace, env, state / "peer-reconnected.log") as process:
            checks["reconnected without reusing invitation"] = attach_worker(process, reconnect=True, version="0.1.0")
            checks["older worker accepts recommended version"] = call("older worker uses default", "POST", update_route, payload={})
            if checks["older worker accepts recommended version"] != {
                "machine": "fixture", "version": "0.2.0", "state": "downloading",
            }:
                raise AssertionError("A worker's first acknowledgement without state should mean downloading")
            reopened, _ = download(port, url, 206, {"Range": "bytes=-21"})
            if reopened != BYTES[-21:]:
                raise AssertionError("Extant ticket lost access after reconnect")
            checks["ticket after restart"] = reopened.decode()
            call("remove", "DELETE", BASE + "/fixture", status=204)
            if process.wait(timeout=8) != 0:
                raise AssertionError("Removing the machine did not close the worker connection")
            removed, _ = download(port, url, 404)
            checks["removed ticket target"] = json.loads(removed)
            checks["empty after remove"] = call("empty registry", "GET")

    report = {**daemon.evidence(), "checks": checks}
    if daemon.source == "candidate-executable":
        sibling = state / "second-listener"
        sibling.mkdir()
        with server(daemon, state, workspace, env) as (first, _, _):
            port = first
            invite = call("new fixture", "POST", payload={
                "name": "fixture", "reach": [{"type": "url", "url": f"http://127.0.0.1:{port}"}],
            })
            with fixture_process(peer, [], workspace, env, state / "shared-peer.log") as process:
                attach_worker(process)
                ticket = call("shared file URL", "POST", BASE + "/file/ticket?" + urlencode({"path": FILE}))
                with server(daemon, sibling, workspace, env) as (second, _, _):
                    removed = probe(second, "DELETE", BASE + "/fixture", USER, password=PASSWORD)
                    if removed["status"] != 204:
                        raise AssertionError("Second listener did not remove the pairing in the shared database")
                    revoked, _ = download(first, ticket["url"], 404)
                    if json.loads(revoked)["_tag"] != "MachineNotFoundError" or process.wait(timeout=8) != 0:
                        raise AssertionError("Original listener still accepted a revoked pairing")
        report["shared_database_revocation"] = True
    return report


if __name__ == "__main__":
    pair_checks(exercise, "V2 Machine WebSocket and file read", __doc__)
