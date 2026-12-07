"""Run the unchanged worktree plugin with the checksum-pinned OpenCode 2.4.5 release."""

import argparse
import http.client
import json
from pathlib import Path
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
PROBE = Path(__file__).resolve().parent
sys.path.insert(0, str(PROBE.parents[2] / "conformance/rewrite"))
from capture import normalize, probe, sha256
from released_process_fixture import fixture_process, isolated_environment
from released_server_transport_fixture import loopback_arguments, require_identity, require_listener_closed
from v2_daemon import select_daemon

HOST = "127.0.0.1"
USER = "opencode"
STRATEGY = "probe-copy"
WORKTREE = "/api/worktree"
FIXTURE_SHA256 = "693883a6d4b8bf9a28bfdec9e016012822b60c8bcbe27ec716aecf4e8aecd8c3"


def prepare(root, fixture):
    env = {**isolated_environment(root / "home"), "GIT_CONFIG_NOSYSTEM": "1"}
    project = root / "project"
    project.mkdir()
    git = ["git", "-c", "user.name=Opcode42 Test", "-c", "user.email=probe@example.invalid"]
    subprocess.run([*git, "init", "-q"], cwd=project, env=env, check=True)
    subprocess.run([*git, "commit", "-q", "--allow-empty", "-m", "fixture"], cwd=project, env=env, check=True)

    (project / "opencode.json").write_text(json.dumps({
        "plugins": [{"package": str(fixture), "options": {"strategy": STRATEGY}}],
    }))
    config = root / "opencode.json"
    destination = root / "worktrees"
    config.write_text(json.dumps({"worktree": {"directory": str(destination)}}))
    return project, destination, {**env, "OPENCODE_CONFIG": str(config)}


def wait_for_server(server, port, config, password):
    deadline = time.monotonic() + 10
    discovery = config["readiness"]
    while time.monotonic() < deadline:
        if server.poll() is not None:
            raise RuntimeError(f"OpenCode exited with status {server.returncode}")
        try:
            result = probe(port, "GET", discovery, USER, host=HOST, password=password)
        except (OSError, http.client.HTTPException):
            time.sleep(0.1)
            continue
        if (result["status"], result["media_type"]) != (200, "application/json"):
            raise RuntimeError(f"Authenticated {discovery} returned HTTP {result['status']}")
        require_identity(result["body"], server.pid, config["version"], discovery)
        if f"http://{HOST}:{port}" not in result["body"]["urls"]:
            raise RuntimeError("The launched daemon did not advertise the fixture's loopback URL")
        if probe(port, "GET", discovery, None, host=HOST)["status"] != 401:
            raise RuntimeError(f"{discovery} did not reject an unauthenticated request")
        return {"authenticated_status": 200, "anonymous_status": 401, "pid_verified": True}
    raise RuntimeError("OpenCode did not become ready")


def verify_worktree(port, project, destination, password):
    def request(method, path, body=None, *, expected_status=200):
        result = probe(port, method, path, USER, body, host=HOST, password=password)
        if result["status"] != expected_status:
            raise RuntimeError(f"{method} {path} returned HTTP {result['status']}")
        return result.get("body")

    session = request("POST", "/api/session", {"location": {"directory": str(project)}})
    scope = {"projectID": session["data"]["projectID"]}
    list_route = WORKTREE + "?" + urlencode(scope)
    baseline = request("GET", list_route)
    expected_checkout = destination / "checkout"
    if any(row["directory"] == str(expected_checkout) for row in baseline):
        raise RuntimeError("The target checkout already appeared in the worktree list")

    def comparable(rows):
        return sorted(json.dumps(row, sort_keys=True) for row in rows)

    created = request("POST", WORKTREE, {**scope, "name": "checkout"})
    checkout = Path(created["directory"])
    if checkout != expected_checkout or not (checkout / ".git").is_file():
        raise RuntimeError(f"Expected a Git worktree in the disposable destination, got {checkout}")
    rows = request("GET", list_route)
    matches = [row for row in rows if row["directory"] == str(checkout)]
    previous = [row for row in rows if row["directory"] != str(checkout)]
    if len(matches) != 1 or matches[0]["strategy"] != STRATEGY:
        raise RuntimeError("The created checkout did not appear once with the option-selected strategy")
    if comparable(previous) != comparable(baseline):
        raise RuntimeError("Creating the checkout changed the existing worktree rows")

    request("DELETE", WORKTREE, {**scope, "directory": str(checkout), "force": False}, expected_status=204)
    final = request("GET", list_route)
    if checkout.exists() or comparable(final) != comparable(baseline):
        raise RuntimeError("Removing the checkout did not restore the prior worktree list")
    paths = {str(project.parent): "<fixture-root>"}
    return {
        "create_status": 200, "delete_status": 204, "checkout_removed": True,
        "baseline": normalize(baseline, paths), "created": normalize(matches[0], paths),
        "final": normalize(final, paths),
    }



def run(archive, fixture, root):
    daemon = select_daemon(archive, None, root)
    if daemon.binary == archive.resolve():
        raise ValueError("Pass the checksum-pinned OpenCode archive")
    if sha256(fixture / "index.ts") != FIXTURE_SHA256:
        raise ValueError("The unchanged upstream worktree fixture SHA-256 differs from its pin")
    project, destination, env = prepare(root, fixture)
    settings = daemon.settings
    password = secrets.token_urlsafe(24)
    env[settings["password_env"]] = password
    with socket.socket() as sock:
        sock.bind((HOST, 0))
        port = sock.getsockname()[1]
    args = loopback_arguments(settings["arguments"], required_host=HOST)
    args[args.index("<port>")] = str(port)

    # Process output stays inside the disposable tree because serve can print its password.
    with fixture_process(daemon.binary, args, project, env, root / "daemon.stderr") as server:
        try:
            discovery = wait_for_server(server, port, settings, password)
            worktree = verify_worktree(port, project, destination, password)
        finally:
            if server.poll() is None:
                server.terminate()
    require_listener_closed((HOST, port))

    return {
        **daemon.evidence(), "archive_sha256": sha256(archive), "fixture_sha256": FIXTURE_SHA256,
        "host": HOST, "password_env": settings["password_env"], "discovery": discovery,
        "worktree": worktree, "listener_closed": True,
    }


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("fixture", type=Path)
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, stop)
    with tempfile.TemporaryDirectory(prefix="opcode42-plugin-oracle-") as temporary:
        try:
            report = run(args.archive.resolve(strict=True), args.fixture.resolve(strict=True), Path(temporary).resolve())
        except (OSError, ValueError) as error:
            parser.error(str(error))
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
