"""Run the unchanged worktree plugin with pinned OpenCode 2.4.5 or a native Go candidate."""

import argparse
from contextlib import contextmanager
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
        if result["status"] == 503:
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


def launcher(daemon, project, env, password):
    settings = daemon.settings
    env = {**env, settings["password_env"]: password}

    @contextmanager
    def launch(label):
        with socket.socket() as sock:
            sock.bind((HOST, 0))
            address = sock.getsockname()
        args = loopback_arguments(settings["arguments"], required_host=HOST)
        args[args.index("<port>")] = str(address[1])
        log = project.parent / f"daemon-{label}.stderr"
        # Serve may log its password. Keep process output inside the disposable tree.
        with fixture_process(daemon.binary, args, project, env, log) as server:
            try:
                discovery = wait_for_server(server, address[1], settings, password)
                yield address[1], server.pid, discovery
            finally:
                if server.poll() is None:
                    server.terminate()
        require_listener_closed(address)

    return launch


def comparable(rows):
    return sorted(json.dumps(row, sort_keys=True) for row in rows)


def verify_worktree(launch, project, destination, env, password):
    def request(method, path, body=None, *, expected_status=200):
        result = probe(port, method, path, USER, body, host=HOST, password=password)
        media_type = None if expected_status == 204 else "application/json"
        if (result["status"], result["media_type"]) != (expected_status, media_type):
            raise RuntimeError(f"{method} {path}: expected HTTP {expected_status} {media_type}, got {result!r}")
        return result.get("body")

    def git(directory, *args):
        return subprocess.check_output([
            "git", "-c", "user.name=Opcode42 Test", "-c", "user.email=probe@example.invalid", *args,
        ], cwd=directory, env=env, text=True).strip()

    def create(name, **fields):
        checkout = destination / name
        result = request("POST", WORKTREE, {**scope, "name": name, **fields})
        if result != {"directory": str(checkout)} or not (checkout / ".git").is_file():
            raise RuntimeError(f"Expected a Git worktree in the disposable destination {checkout}, got {result!r}")
        if git(checkout, "rev-parse", "HEAD") != branch_head or git(checkout, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD":
            raise RuntimeError(f"Worktree did not check out the requested detached revision: {checkout}")
        return checkout

    def remove(checkout, force, expected_status=204):
        return request("DELETE", WORKTREE, {**scope, "directory": str(checkout), "force": force}, expected_status=expected_status)

    branch = "fixture-source"
    git(project, "branch", branch)
    branch_head = git(project, "rev-parse", branch)
    git(project, "commit", "-q", "--allow-empty", "-m", "canonical HEAD differs from the fixture source")
    with launch("initial") as (port, pid, discovery):
        session = request("POST", "/api/session", {"location": {"directory": str(project)}})
        scope = {"projectID": session["data"]["projectID"]}
        list_route = WORKTREE + "?" + urlencode(scope)
        baseline = request("GET", list_route)
        checkout = create("checkout", branch=branch)
        child = create("child", **{"from": str(checkout)})
        created = {"directory": str(checkout), "strategy": STRATEGY}
        child_created = {"directory": str(child), "strategy": STRATEGY}
        saved = request("GET", list_route)
        if comparable(saved) != comparable([*baseline, created, child_created]):
            raise RuntimeError(f"Expected both checkouts under the option-selected strategy, got {saved!r}")

    with launch("restart") as (port, restarted_pid, restart_discovery):
        if restarted_pid == pid:
            raise RuntimeError("Restart did not start a new daemon")
        restored = request("GET", list_route)
        if comparable(restored) != comparable(saved):
            raise RuntimeError(f"Saved inventory changed after restart: {restored!r}")
        request("POST", WORKTREE + "/refresh", scope, expected_status=204)
        refreshed = request("GET", list_route)
        if comparable(refreshed) != comparable(saved):
            raise RuntimeError(f"Refresh changed the stored worktree strategies: {refreshed!r}")

        dirty = child / "untracked fixture file.txt"
        dirty.write_text("The non-force request must preserve this file.\n")
        error = remove(child, False, expected_status=400)
        if (error.get("_tag") != "WorktreeError" or error.get("name") != "WorktreeError"
                or error.get("data", {}).get("forceRequired") is not True or not dirty.is_file()):
            raise RuntimeError(f"Dirty removal did not preserve the checkout and require force: {error!r}")
        if comparable(request("GET", list_route)) != comparable(saved):
            raise RuntimeError("Rejected removal changed the saved inventory")
        remove(child, True)
        remove(checkout, False)
        final = request("GET", list_route)
        if child.exists() or checkout.exists() or comparable(final) != comparable(baseline):
            raise RuntimeError(f"Removing the checkouts did not restore the prior worktree list: {final!r}")

        project_path = "/api/project/" + scope["projectID"]
        script = 'printf "%s\\n%s\\n" "$OPENCODE_WORKTREE_BASE" "$OPENCODE_WORKTREE_PATH" > started.txt'
        request("PATCH", project_path, {"commands": {"start": script}})
        started = create("startup", branch=branch)
        if (started / "started.txt").read_text() != f"{project}\n{started}\n":
            raise RuntimeError("The startup script did not receive the plugin worktree paths")
        remove(started, True)

        failing = "printf partial > untracked.txt; exit 17"
        request("PATCH", project_path, {"commands": {"start": failing}})
        rejected = request("POST", WORKTREE, {**scope, "name": "startup-failed", "branch": branch}, expected_status=400)
        if rejected.get("data", {}).get("message") != f"Command failed (exit 17): bash -lc {failing}":
            raise RuntimeError(f"Unexpected startup error for a plugin checkout: {rejected!r}")
        if (destination / "startup-failed").exists() or comparable(request("GET", list_route)) != comparable(baseline):
            raise RuntimeError("The selected strategy did not roll back its failed startup checkout")

    paths = {str(project.parent): "<fixture-root>"}
    worktree = {
        "create_status": 200, "delete_status": 204, "checkout_removed": True,
        "baseline": normalize(baseline, paths), "created": normalize(created, paths),
        "final": normalize(final, paths),
        "child_created": normalize(child_created, paths), "branch_and_from_verified": True,
        "restart_inventory": normalize(restored, paths), "refresh_status": 204,
        "dirty_remove_status": 400, "dirty_remove_error": normalize(error, paths),
        "dirty_checkout_preserved": True, "forced_delete_status": 204,
        "startup_paths_verified": True, "failed_startup_checkout_removed": True,
    }
    return worktree, discovery, {**restart_discovery, "pid_changed": True}


def run(archive, fixture, root, candidate_config=None):
    root.mkdir(parents=True, exist_ok=True)
    daemon = select_daemon(archive, candidate_config, root)
    if candidate_config is None and daemon.binary == archive.resolve():
        raise ValueError("Pass the checksum-pinned OpenCode archive")
    if sha256(fixture / "index.ts") != FIXTURE_SHA256:
        raise ValueError("The unchanged upstream worktree fixture SHA-256 differs from its pin")
    project, destination, env = prepare(root, fixture)
    password = secrets.token_urlsafe(24)
    launch = launcher(daemon, project, env, password)
    worktree, discovery, restart = verify_worktree(launch, project, destination, env, password)
    digest = "archive_sha256" if candidate_config is None else "executable_sha256"
    return {
        **daemon.evidence(), digest: sha256(archive), "fixture_sha256": FIXTURE_SHA256,
        "host": HOST, "password_env": daemon.settings["password_env"], "discovery": discovery,
        "worktree": worktree, "listener_closed": True, "restart": restart,
    }


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned archive, or candidate executable with --candidate-config")
    parser.add_argument("fixture", type=Path)
    parser.add_argument("--candidate", type=Path, help="compare against this executable using --candidate-config")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a candidate executable")
    parser.add_argument("--stock-control", action="store_true", help="compare two isolated copies of the pinned release")
    args = parser.parse_args()
    if args.candidate and not args.candidate_config:
        parser.error("--candidate requires --candidate-config")
    if args.stock_control and (args.candidate or args.candidate_config):
        parser.error("--stock-control cannot be combined with a candidate")
    signal.signal(signal.SIGTERM, stop)
    with tempfile.TemporaryDirectory(prefix="opcode42-plugin-oracle-") as temporary:
        root = Path(temporary).resolve()
        try:
            archive, fixture = args.archive.resolve(strict=True), args.fixture.resolve(strict=True)
            if args.candidate or args.stock_control:
                oracle = run(archive, fixture, root / "oracle")
                binary = args.candidate.resolve(strict=True) if args.candidate else archive
                candidate = run(binary, fixture, root / "candidate", args.candidate_config)
                matched = oracle["worktree"] == candidate["worktree"]
                report = {"oracle": oracle, "candidate": candidate, "matched": matched}
            else:
                report = run(archive, fixture, root, args.candidate_config)
                matched = True
        except (OSError, ValueError, RuntimeError) as error:
            parser.error(str(error))
    print(json.dumps(report, indent=2))
    if not matched:
        raise SystemExit("The candidate worktree evidence differs from the pinned reference")


if __name__ == "__main__":
    main()
