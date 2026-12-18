#!/usr/bin/env python3
"""Replay the first discovery, session and event fixtures against a pinned archive."""

import argparse
import base64
import difflib
import hashlib
import http.client
import json
import os
import pathlib
import platform
import shutil
import socket
import subprocess
import tarfile
import tempfile
import time
import urllib.parse
import zipfile

ROOT = pathlib.Path(__file__).resolve().parent
PASSWORD = "rewrite-fixture"
CUSTOM_USER = "fixture-user"
FIXTURE_TITLE = "Rewrite fixture"


def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def install_binary(archive, metadata, directory):
    if sha256(archive) != metadata["sha256"]:
        raise ValueError(f"{archive}: archive digest differs from oracles.json")
    binary = directory / "opencode"
    if metadata["url"].endswith(".zip"):
        with zipfile.ZipFile(archive) as package, package.open("opencode") as source:
            with binary.open("wb") as target:
                shutil.copyfileobj(source, target)
    else:
        with tarfile.open(archive) as package:
            member, = [member for member in package.getmembers()
                       if member.isfile() and pathlib.PurePosixPath(member.name).name == "opencode"]
            with package.extractfile(member) as source, binary.open("wb") as target:
                shutil.copyfileobj(source, target)
    binary.chmod(0o700)
    if (expected := metadata.get("binary_sha256")) and sha256(binary) != expected:
        raise ValueError(f"{binary}: executable digest differs from oracles.json")
    return binary


def probe(port, method, path, user, body=None, stream=False, *, host="127.0.0.1", password=PASSWORD, extra_headers=None,
          timeout=8):
    conn = http.client.HTTPConnection(host, port, timeout=timeout)
    headers = {"Accept": "text/event-stream" if stream else "application/json"}
    if user is not None:
        credentials = base64.b64encode(f"{user}:{password}".encode()).decode()
        headers["Authorization"] = f"Basic {credentials}"
    if body is not None:
        headers["Content-Type"] = "application/json"
    if extra_headers:
        headers.update(extra_headers)
    try:
        conn.request(method, path, json.dumps(body) if body is not None else None, headers)
        response = conn.getresponse()
        media = response.headers.get_content_type() if response.getheader("Content-Type") else None
        result = {"status": response.status, "media_type": media}
        if challenge := response.getheader("WWW-Authenticate"):
            result["www_authenticate"] = challenge
        if media == "application/json":
            raw = response.read()
            result["body"] = json.loads(raw) if raw else None
        elif media == "text/event-stream":
            fields = {}
            while line := response.readline(65536):
                line = line.decode().rstrip("\r\n")
                if not line and "data" in fields:
                    result["event"] = json.loads(fields.pop("data"))
                    result["sse_fields"] = fields
                    break
                field, separator, value = line.partition(":")
                if field and separator:
                    fields[field] = value.removeprefix(" ")
        return result
    finally:
        conn.close()


def normalize(value, mappings, key=""):
    if isinstance(value, dict):
        return {k: normalize(v, mappings, k) for k, v in value.items()}
    if isinstance(value, list):
        return [normalize(item, mappings, key) for item in value]
    if key in {"created", "updated", "createdAt", "updatedAt"} and isinstance(value, (int, float)):
        return "<timestamp>"
    if key == "pid" and isinstance(value, int):
        return "<server-pid>"
    if isinstance(value, str):
        for original, replacement in mappings.items():
            value = value.replace(original, replacement)
    return value


def collect(port, v2, workspace, config):
    probes = []
    user = "opencode" if v2 else CUSTOM_USER
    route = "/api/session" if v2 else "/session"
    discovery = config["readiness"]

    def record(name, path, *, via=user, method="GET", status=200, media="application/json",
               body=None, operation=None):
        result = probe(port, method, path, via, body, stream=media == "text/event-stream")
        if result["status"] != status or (media is not None and result["media_type"] != media):
            raise RuntimeError(f"{name}: unexpected response {result}")
        entry = {"name": name, "method": method, "path": path, "basic_user": via, **result}
        if operation is not None:
            entry["operation_id"] = operation
        if body is not None:
            entry["request_body"] = body
        probes.append(entry)
        return result

    discovery_op = "server.info" if v2 else "global.health"
    info = record("discovery", discovery, operation=discovery_op)["body"]
    record("discovery-without-credentials", discovery, via=None, status=401, media=None, operation=discovery_op)
    record("discovery-with-wrong-username", discovery, via=CUSTOM_USER if v2 else "opencode",
           status=401, media=None, operation=discovery_op)
    record("other-listener-discovery", "/global/health" if v2 else "/api/info", media="text/html")
    record("session-list-empty", route, operation="session.list")
    created = record("session-create", route, method="POST", body={"title": FIXTURE_TITLE},
                     operation="session.create")["body"]
    session = created["data"] if v2 else created
    session_id = session["id"]
    if not session_id.startswith("ses") or session["title"] != FIXTURE_TITLE:
        raise RuntimeError(f"unexpected created session: {session}")
    listed = record("session-list-after-create", route, operation="session.list")["body"]
    sessions = listed["data"] if v2 else listed
    if [session["id"] for session in sessions] != [session_id]:
        raise RuntimeError(f"the list did not return the created session: {listed}")
    cursor_operation = "session.list" if v2 else "v2.session.list"
    if not v2:
        listed = record("legacy-api-session-list", "/api/session", operation=cursor_operation)["body"]
        if [session["id"] for session in listed[config["legacy_api_session_items"]]] != [session_id]:
            raise RuntimeError(f"legacy API did not return the created session: {listed}")
    cursor = listed["cursor"]
    record("session-list-next-page", "/api/session?" + urllib.parse.urlencode({"cursor": cursor["next"]}),
           operation=cursor_operation)
    event = record("event-connected", "/api/event" if v2 else "/global/event",
                   media="text/event-stream", operation="event.subscribe" if v2 else "global.event")
    payload = event["event"] if v2 else event["event"]["payload"]
    if payload["type"] != "server.connected":
        raise RuntimeError(f"expected server.connected: {event}")
    mappings = {
        session_id: "<session-id>",
        str(workspace): "<workspace>",
        str(workspace).lstrip("/"): "<workspace>",
        cursor["next"]: "<next-cursor>",
        cursor["previous"]: "<previous-cursor>",
    }
    if v2:
        mappings[info["hostname"]] = "<hostname>"
        mappings[info["paths"]["tmp"]] = "<server-tmp>"
        mappings[f"http://127.0.0.1:{port}"] = "<server-url>"
        mappings[session["projectID"]] = "<project-id>"
        mappings[payload["data"]["stream"]] = "<stream-id>"
    else:
        mappings[session["slug"]] = "<session-slug>"
    for obj in (payload, payload.get("data", {}), event["sse_fields"]):
        for key in ("id", "streamID"):
            if isinstance(obj.get(key), str) and obj[key]:
                mappings[obj[key]] = "<event-id>" if obj is payload else "<stream-id>"
    return normalize(probes, mappings)


def run(binary, oracle, directory):
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    workspace = directory / "workspace"
    workspace.mkdir()
    config = oracle["capture"]
    v2 = oracle["listener"] == "v2"
    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(directory),
        "USER": "opcode42-conformance",
        "LOGNAME": "opcode42-conformance",
        "CI": "1",
        "OPENCODE_SERVER_USERNAME": CUSTOM_USER,
        config["password_env"]: PASSWORD,
        "OPENCODE_DISABLE_AUTOUPDATE": "true",
        "OPENCODE_DISABLE_MODELS_FETCH": "true",
        **{f"XDG_{key}_HOME": str(directory / key.lower())
           for key in ("CONFIG", "DATA", "STATE", "CACHE")},
    }
    args = [str(port) if arg == "<port>" else arg for arg in config["arguments"]]
    with tempfile.TemporaryFile() as log, subprocess.Popen(
        [binary, *args], cwd=workspace, env=env, stdout=log, stderr=log,
    ) as daemon:
        try:
            for _ in range(100):
                if daemon.poll() is not None:
                    break
                try:
                    ready = probe(port, "GET", config["readiness"], "opencode" if v2 else CUSTOM_USER)
                    if ready["status"] == 200 and ready["media_type"] == "application/json":
                        break
                except (ConnectionError, TimeoutError, http.client.HTTPException):
                    pass
                time.sleep(0.1)
            else:
                raise RuntimeError("daemon did not become ready")
            if daemon.poll() is not None:
                raise RuntimeError(f"daemon exited with {daemon.returncode}")
            return collect(port, v2, workspace, config)
        except Exception:
            log.seek(0)
            print(log.read().decode(errors="replace"))
            raise
        finally:
            if daemon.poll() is None:
                daemon.terminate()
                try:
                    daemon.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    daemon.kill()


def main():
    oracles = json.loads((ROOT / "oracles.json").read_bytes())
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("oracle", choices=[name for name, value in oracles.items() if value["tag"]])
    parser.add_argument("archive", type=pathlib.Path)
    parser.add_argument("--write", action="store_true", help="replace the recorded fixture")
    args = parser.parse_args()
    oracle = oracles[args.oracle]
    machine = {"x86_64": "x64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no archive pinned for {host}")
    with tempfile.TemporaryDirectory(prefix="opcode42-oracle-") as tmp:
        directory = pathlib.Path(tmp).resolve()
        binary = install_binary(args.archive, metadata, directory)
        observed = run(binary, oracle, directory)
    fixture = ROOT / "fixtures" / f"{args.oracle}.json"
    if args.write:
        fixture.parent.mkdir(exist_ok=True)
        fixture.write_text(json.dumps({
            "oracle": args.oracle, "recorded_on": host, "probes": observed,
        }, indent=2, sort_keys=True) + "\n")
    else:
        expected = json.loads(fixture.read_bytes())["probes"]
        if observed != expected:
            diff = difflib.unified_diff(
                json.dumps(expected, indent=2, sort_keys=True).splitlines(),
                json.dumps(observed, indent=2, sort_keys=True).splitlines(),
                fromfile=str(fixture), tofile="observed", lineterm="",
            )
            parser.exit(1, "\n".join(diff) + "\n")
        print(f"{len(observed)} {args.oracle} probes match the fixture")


if __name__ == "__main__":
    main()
