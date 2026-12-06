#!/usr/bin/env python3
"""Start isolated OpenCode 2.4.5 endpoints for the Android device journeys."""

import argparse
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "conformance" / "rewrite"))
from capture import PASSWORD, ROOT, install_binary, probe, sha256


ORACLE = "v2.4.5"
USER = "opencode"
# Both endpoints reuse these identifiers to expose cross-server cache leaks.
SESSION_ID = "ses_android_v2_read"
PAGE_SIZE = 20
TIMESTAMP = 1730000000000
STREAM_DELAYS_MS = (350, 6_000, 6_000)


def request(port, method, path, body=None):
    result = probe(port, method, path, USER, body)
    if result["status"] != 200 or result["media_type"] != "application/json":
        raise RuntimeError(f"{method} {path}: {result}")
    return result["body"]


def initialize_workspace(workspace, env):
    workspace.mkdir(parents=True)
    # Different root commits give the disposable repositories distinct project IDs.
    git = ["git", "-c", "user.name=Opcode Android Fixture", "-c", "user.email=fixture@example.invalid"]
    subprocess.run([*git, "init", "--quiet"], cwd=workspace, env=env, check=True)
    subprocess.run([*git, "commit", "--quiet", "--allow-empty", "-m", workspace.name],
                   cwd=workspace, env=env, check=True)


@contextlib.contextmanager
def server(binary, config, state, log, project, *, model_config=None):
    workspace = state / project
    tmp = state / "tmp"
    tmp.mkdir(parents=True)
    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(state),
        "TMPDIR": str(tmp),
        "USER": "opcode42-android-fixture",
        "LOGNAME": "opcode42-android-fixture",
        "CI": "1",
        config["password_env"]: PASSWORD,
        "OPENCODE_DISABLE_AUTOUPDATE": "true",
        "OPENCODE_DISABLE_MODELS_FETCH": "true",
        **{f"XDG_{key}_HOME": str(state / key.lower()) for key in ("CONFIG", "DATA", "STATE", "CACHE")},
    }
    if model_config is not None:
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(model_config)
    initialize_workspace(workspace, env)
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    args = [str(port) if arg == "<port>" else arg for arg in config["arguments"]]
    with log.open("wb") as stream, subprocess.Popen(
        [binary, *args], cwd=workspace, env=env, stdout=stream, stderr=stream,
    ) as daemon:
        try:
            for _ in range(100):
                if daemon.poll() is not None:
                    raise RuntimeError(f"{project} server exited with {daemon.returncode}. See {log}.")
                try:
                    ready = probe(port, "GET", config["readiness"], USER)
                except (ConnectionError, TimeoutError, http.client.HTTPException):
                    time.sleep(0.1)
                    continue
                if ready["status"] == 503:
                    time.sleep(0.1)
                    continue
                if ready["status"] != 200 or ready["media_type"] != "application/json":
                    raise RuntimeError(f"Unexpected readiness response: {ready}")
                info = ready["body"]
                if info["version"] != ORACLE.removeprefix("v") or info["pid"] != daemon.pid:
                    raise RuntimeError(f"Unexpected server identity: {info}")
                break
            else:
                raise RuntimeError(f"{project} server did not become ready. See {log}.")
            if probe(port, "GET", config["readiness"], None)["status"] != 401:
                raise RuntimeError(f"{project} server did not require credentials")
            yield port, workspace, env
        finally:
            if daemon.poll() is None:
                daemon.terminate()
                try:
                    daemon.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    daemon.kill()


def seed(port, workspace, primary):
    label = "Primary" if primary else "Secondary"
    project = request(port, "GET", "/api/location")["project"]
    title = f"{label} V2 transcript"
    count = PAGE_SIZE + 2 if primary else 1
    transcript = {
        "info": {
            "id": SESSION_ID,
            "projectID": project["id"],
            "title": title,
            "location": {"directory": str(workspace)},
            "cost": 0,
            "tokens": {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}},
            "time": {"created": TIMESTAMP, "updated": TIMESTAMP + count},
        },
        "messages": [
            {"id": f"msg_android_v2_read_{i:02}", "type": "user", "text": f"{label} transcript line {i:02}",
             "files": [], "time": {"created": TIMESTAMP + i}}
            for i in range(1, count + 1)
        ],
    }
    request(port, "POST", "/api/experimental/session/import", transcript)
    if primary:
        for i in range(1, PAGE_SIZE + 1):
            request(port, "POST", "/api/session", {"title": f"Primary V2 session {i:02}"})

    sessions = f"/api/session?limit={PAGE_SIZE}&order=desc"
    history = f"/api/session/{SESSION_ID}/message"
    first_page = request(port, "GET", sessions)
    first_history = request(port, "GET", f"{history}?limit={PAGE_SIZE}&order=desc")
    messages = first_history["data"]
    if primary:
        next_page = request(port, "GET", "/api/session?" + urlencode({"cursor": first_page["cursor"]["next"]}))
        next_history = request(port, "GET", history + "?" + urlencode({"cursor": first_history["cursor"]["next"]}))
        if SESSION_ID in {session["id"] for session in first_page["data"]}:
            raise RuntimeError("Primary transcript already appears on the first session page")
        if len(messages) != PAGE_SIZE or len(next_history["data"]) != count - PAGE_SIZE:
            raise RuntimeError("Primary transcript did not span two history pages")
        messages = messages + next_history["data"]
    else:
        next_page = first_page
    if [message["text"] for message in messages] != [message["text"] for message in reversed(transcript["messages"])]:
        raise RuntimeError(f"{label} endpoint returned unexpected transcript text or order")
    target, = next_page["data"]
    if target["id"] != SESSION_ID or target["title"] != title or target["projectID"] != project["id"]:
        raise RuntimeError(f"Unexpected seeded transcript: {target}")
    project, = request(port, "GET", "/api/project")
    digest = hashlib.sha256(json.dumps(transcript["messages"], sort_keys=True).encode()).hexdigest()
    return {"project": project, "transcript_sha256": digest, "session": target}


def seed_alternate_project(port, workspace, env):
    initialize_workspace(workspace, env)
    session = request(port, "POST", "/api/session", {
        "title": "Alternate V2 session",
        "location": {"directory": str(workspace)},
    })["data"]
    project, = (project for project in request(port, "GET", "/api/project") if project["canonical"] == str(workspace))
    matching_sessions = request(port, "GET", "/api/session?" + urlencode({"project": project["id"]}))["data"]
    if [entry["id"] for entry in matching_sessions] != [session["id"]]:
        raise RuntimeError("Alternate project did not isolate its own session on the primary endpoint")
    return {"project": project, "session": session}


def start_read_fixture(stack, binary, config, state, output, fixture):
    roles = {}
    ports = []
    for role in ("primary", "secondary"):
        port, workspace, env = stack.enter_context(server(
            binary, config, state / role, output / f"{role}-backend.log", f"{role}-project",
        ))
        roles[role] = seed(port, workspace, primary=(role == "primary"))
        if role == "primary":
            roles[role]["alternate"] = seed_alternate_project(port, workspace.parent / "alternate-project", env)
        ports.append(port)
    if roles["primary"]["project"]["id"] == roles["secondary"]["project"]["id"]:
        raise RuntimeError("Fixture servers resolved to the same project ID")
    fixture["role"] = roles
    return ports


def start_stream_fixture(stack, binary, config, state, output, fixture):
    from v2_scripted_model import WORKLOAD, scripted_model

    model = stack.enter_context(scripted_model(
        state / "provider", output / "provider.log", chunk_delays_ms=STREAM_DELAYS_MS,
    ))
    port, workspace, _ = stack.enter_context(server(
        binary, config, state / "stream", output / "stream-backend.log", "stream-project", model_config=model,
    ))
    if request(port, "GET", "/api/session?limit=1")["data"]:
        raise RuntimeError("The streaming fixture must start without sessions")
    project = request(port, "GET", "/api/location")["project"]
    if project["canonical"] != str(workspace):
        raise RuntimeError(f"The streaming fixture resolved the wrong project: {project}")
    fixture["stream"] = {
        "project": project,
        "model": model["model"],
        "workload": WORKLOAD.name,
        "workload_sha256": sha256(WORKLOAD),
        "chunk_delays_ms": STREAM_DELAYS_MS,
    }
    return port, None


def stop(signum, frame):
    raise SystemExit(0)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("oracle_file", type=Path, help="pinned release archive or verified release binary")
    parser.add_argument("output", type=Path)
    parser.add_argument("--profile", choices=("read", "stream"), default="read")
    args = parser.parse_args()
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    machine = {"x86_64": "x64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no archive pinned for {host}")
    signal.signal(signal.SIGTERM, stop)
    archive = args.oracle_file.resolve(strict=True)
    output = args.output.resolve()
    with tempfile.TemporaryDirectory(prefix="opcode42-android-v2-") as directory, contextlib.ExitStack() as stack:
        state = Path(directory).resolve()
        digest = sha256(archive)
        if digest == metadata.get("binary_sha256"):
            binary = archive
        else:
            binary = install_binary(archive, metadata, state)
        fixture = {"oracle": ORACLE, "binary_sha256": sha256(binary)}
        start_fixture = start_stream_fixture if args.profile == "stream" else start_read_fixture
        primary, secondary = start_fixture(stack, binary, oracle["capture"], state, output, fixture)
        (output / "v2-fixture.json").write_text(json.dumps(fixture, indent=2) + "\n")
        ready = output / "connections.tmp"
        ready.write_text(f"{primary}\n{secondary or ''}\n{PASSWORD}\n")
        ready.rename(output / "connections")
        while True:
            signal.pause()


if __name__ == "__main__":
    main()
