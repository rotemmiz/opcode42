#!/usr/bin/env python3
"""Compare native V2 discovery and location with the pinned OpenCode release."""

import argparse
import base64
import contextlib
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import signal
import socket
import subprocess
import sys
import tempfile
from threading import Thread
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from capture import normalize
from released_process_fixture import isolated_environment
from v2_daemon import select_daemon


HOST = "127.0.0.1"
USER = "opencode"
# UTF-8 and standard Base64 punctuation exercise both authorization transports.
PASSWORD = "fixture: 🔾 "
INFO = "/api/info"
LOCATION = "/api/location"
CHALLENGE = 'Basic realm="Secure Area"'
UNAUTHORIZED = {"_tag": "UnauthorizedError", "message": "Authentication required"}
DIRECTORY = "location[directory]"
PERSISTENT_PTY = {"persistentPty": True}
ORIGIN = "git-fixture.invalid/team/bootstrap"


class FixtureHTTPHandler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def reply(self, status, value, mime="application/json"):
        body = json.dumps(value).encode() if mime == "application/json" else value
        self.send_response(status)
        self.send_header("Content-Type", mime)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


@contextlib.contextmanager
def loopback_http(handler):
    with ThreadingHTTPServer((HOST, 0), handler) as listener:
        worker = Thread(target=listener.serve_forever, daemon=True)
        worker.start()
        try:
            yield f"http://{HOST}:{listener.server_port}"
        finally:
            listener.shutdown()
            worker.join()


def pair_checks(exercise, label, description):
    """Run comparable stock and candidate checks in isolated state directories."""
    parser = argparse.ArgumentParser(description=description)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--candidate-config", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    results = {}
    with tempfile.TemporaryDirectory(prefix="v2-pair-") as tmp:
        for role, binary, settings in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            state = Path(tmp) / role
            state.mkdir()
            results[role] = exercise(select_daemon(binary, settings, state), state)
    oracle, candidate = (results[role]["checks"] for role in ("oracle", "candidate"))
    failures = sorted(key for key in oracle.keys() | candidate.keys() if oracle.get(key) != candidate.get(key))
    results["failures"] = failures
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(results, indent=2) + "\n")
    if failures:
        raise RuntimeError(f"{label} differs in {failures}: {args.output}")
    print(f"{label} matched stock for {len(oracle)} checks. Evidence: {args.output}")


def git(workspace, env, *args):
    return subprocess.check_output(["git", *args], cwd=workspace, env=env, text=True).strip()


def initialize_repository(workspace, env):
    workspace.mkdir()
    git(workspace, env, "init", "--quiet", "--object-format=sha1")
    git(workspace, env, "-c", "user.name=V2 Bootstrap Fixture", "-c", "user.email=fixture@example.invalid",
        "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "V2 Bootstrap Fixture")


def prepare(state, env):
    workspace = state / "bootstrap workspace"
    env.update({
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_AUTHOR_NAME": "V2 Bootstrap Fixture",
        "GIT_AUTHOR_EMAIL": "fixture@example.invalid",
        "GIT_AUTHOR_DATE": "2000-01-01T00:00:00Z",
        "GIT_COMMITTER_NAME": "V2 Bootstrap Fixture",
        "GIT_COMMITTER_EMAIL": "fixture@example.invalid",
        "GIT_COMMITTER_DATE": "2000-01-01T00:00:00Z",
    })
    initialize_repository(workspace, env)
    linked = state / "linked Git"
    git(workspace, env, "worktree", "add", "--quiet", "--detach", str(linked))
    nested = workspace / "nested + λ"
    nested.mkdir()
    alias = state / "symlink alias"
    alias.symlink_to(nested, target_is_directory=True)
    plain = state / "without git"
    plain.mkdir()
    regular_file = state / "regular file"
    regular_file.write_text("fixture\n")
    return workspace, linked, nested, alias, plain, regular_file, git(workspace, env, "rev-parse", "HEAD")


def credential(user=USER, password=PASSWORD):
    return base64.b64encode(f"{user}:{password}".encode()).decode()


def request(port, path, authorization=None, headers=None, method="GET"):
    request_headers = {"Accept": "application/json", **(headers or {})}
    if authorization is not None:
        request_headers["Authorization"] = authorization
    conn = http.client.HTTPConnection(HOST, port, timeout=2)
    try:
        conn.request(method, path, headers=request_headers)
        response = conn.getresponse()
        media = response.headers.get_content_type() if response.getheader("Content-Type") else None
        raw = response.read()
        result = {"status": response.status, "media_type": media}
        if challenge := response.getheader("WWW-Authenticate"):
            result["www_authenticate"] = challenge
        if response.status == 401 and raw:
            result["wire_body"] = raw.decode(errors="replace")
        if raw and media == "application/json":
            try:
                result["body"] = json.loads(raw)
            except (json.JSONDecodeError, UnicodeDecodeError):
                result["invalid_json"] = raw.decode(errors="replace")
        elif raw and path.startswith("/api/"):
            result["body"] = raw.decode(errors="replace")
        return result
    finally:
        conn.close()


@contextlib.contextmanager
def server(daemon, state, workspace, env, *, crash_on_exit=False, password=PASSWORD):
    password_env = daemon.settings["password_env"]
    if password_env in env:
        raise ValueError(f"password_env must not replace a fixture variable: {password_env}")
    with socket.socket() as listener:
        listener.bind((HOST, 0))
        port = listener.getsockname()[1]
    args = [str(port) if arg == "<port>" else arg for arg in daemon.settings["arguments"]]
    log = state / "server.log"
    with log.open("wb") as output, subprocess.Popen(
        [daemon.binary, *args], cwd=workspace, env={**env, password_env: password},
        stdout=output, stderr=output, stdin=subprocess.DEVNULL, start_new_session=True,
    ) as process:
        try:
            deadline = time.monotonic() + 15
            while process.poll() is None and time.monotonic() < deadline:
                try:
                    ready = request(port, daemon.settings["readiness"], f"Basic {credential(password=password)}")
                except (ConnectionError, TimeoutError, http.client.HTTPException):
                    time.sleep(0.05)
                    continue
                if ready["status"] == 503:
                    time.sleep(0.05)
                    continue
                yield port, process.pid, ready
                return
            with log.open("rb") as stream:
                stream.seek(max(0, log.stat().st_size - 4000))
                tail = stream.read().decode(errors="replace")
            raise RuntimeError(f"server did not become ready (exit={process.poll()}): {tail}")
        finally:
            if crash_on_exit:
                # Leave the process daemon alive so the next listener exercises recovery.
                process.kill()
            else:
                with contextlib.suppress(ProcessLookupError):
                    os.killpg(process.pid, signal.SIGTERM)
                try:
                    with contextlib.suppress(subprocess.TimeoutExpired):
                        process.wait(timeout=3)
                finally:
                    with contextlib.suppress(ProcessLookupError):
                        os.killpg(process.pid, signal.SIGKILL)
            process.wait(timeout=3)


def query(path, pairs):
    return f"{path}?{urlencode(pairs)}"


def location_body(directory, project_id, checkout, canonical):
    return {
        "directory": str(directory),
        "project": {"id": project_id, "directory": str(checkout), "canonical": str(canonical)},
    }


def collect(daemon, state, stock):
    env = isolated_environment(state)
    workspace, linked, nested, alias, plain, regular_file, commit = prepare(state, env)
    remotes = {
        "https": (f"https://{ORIGIN}.git", ORIGIN),
        "ssh": (f"ssh://git@{ORIGIN}.git", ORIGIN),
        "dotted": ("https://git-fixture.invalid/discard/%2e%2e/team/bootstrap.git", ORIGIN),
        "encoded-hostname": ("https://%67it-fixture.invalid/team/bootstrap.git", ORIGIN),
        "international-hostname": ("https://bücher.invalid/team/bootstrap.git", "xn--bcher-kva.invalid/team/bootstrap"),
        "ipv6": ("ssh://git@[2001:0db8:0:0:0:0:0:1]:2222/team/bootstrap.git", "[2001:db8::1]/team/bootstrap"),
    }
    origin_checkouts = {transport: state / f"{transport} origin" for transport in remotes}
    for transport, checkout in origin_checkouts.items():
        initialize_repository(checkout, env)
        git(checkout, env, "remote", "add", "origin", remotes[transport][0])
    startup_directory = state / "logical launch directory"
    startup_directory.symlink_to(workspace, target_is_directory=True)
    env["PWD"] = str(startup_directory)
    token = credential()
    basic = f"Basic {token}"
    records = {}
    problems = []

    def record(name, path, expected, authorization=basic, headers=None, method="GET", observed=None):
        actual = request(port, path, authorization, headers, method) if observed is None else observed
        mappings = {str(state): "<fixture>", address: "<server-url>"}
        result = normalize(actual, mappings)
        if not stock and expected is info_response and isinstance(actual.get("body"), dict):
            capabilities = actual["body"].get("capabilities")
            if isinstance(capabilities, dict) and capabilities.get("persistentPty") is True:
                expected = {**info_response, "body": {**info, "capabilities": PERSISTENT_PTY}}
        if expected is not None and actual != expected:
            problems.append(f"{name}: expected {normalize(expected, mappings)!r}, got {result!r}")
            if (isinstance(actual.get("body"), dict) and "pid" in actual["body"]
                    and actual["body"]["pid"] != pid):
                problems.append(f"{name}: discovery reported PID {actual['body']['pid']!r} instead of PID {pid}")
        records[name] = result
        return actual

    with server(daemon, state, startup_directory, env) as (port, pid, ready):
        address = f"http://{HOST}:{port}"
        tmp_path = state / "tmp" / "opencode"
        info = {
            "version": daemon.settings["version"], "pid": pid, "hostname": socket.gethostname(),
            "urls": [address], "paths": {"tmp": str(tmp_path)},
        }
        if stock:
            info["capabilities"] = PERSISTENT_PTY
        success = {"status": 200, "media_type": "application/json"}
        info_response = {**success, "body": info}
        denied = {"status": 401, "media_type": "application/json", "body": UNAUTHORIZED,
                  "wire_body": json.dumps(UNAUTHORIZED, separators=(",", ":"))}
        challenged = {**denied, "www_authenticate": CHALLENGE}
        absent = {"status": 404, "media_type": None}

        record("info-correct-basic", INFO, info_response, observed=ready)
        if not tmp_path.is_dir() or tmp_path.resolve() != tmp_path:
            problems.append("info-correct-basic: paths.tmp must be an existing physical directory")
        if ready["status"] != 200 or not isinstance(ready.get("body"), dict) or ready["body"].get("pid") != pid:
            return commit, records, problems

        record("info-no-basic", INFO, challenged, None)
        record("info-wrong-password", INFO, challenged, f"Basic {credential(password='wrong')}")
        record("info-wrong-username", INFO, challenged, f"Basic {credential(user='wrong')}")
        record("info-malformed-basic", INFO, challenged, "Basic %%%%")
        record("info-header-scheme-case-insensitive", INFO, info_response, f"bAsIc {token}")
        record("info-header-extra-whitespace", INFO, info_response, f"Basic  {token} ")
        record("info-header-internal-whitespace", INFO, challenged, f"Basic {token[:12]} {token[12:]}")
        record("info-header-unpadded", INFO, challenged, f"Basic {token.rstrip('=')}")
        wrong_token = credential(password="wrong")
        record("info-query-only", query(INFO, [("auth_token", token)]), info_response, None)
        record("info-query-overrides-wrong-header", query(INFO, [("auth_token", token)]),
               info_response, f"Basic {wrong_token}")
        record("info-wrong-query-overrides-header", query(INFO, [("auth_token", wrong_token)]), challenged)
        record("info-malformed-query-overrides-header", f"{INFO}?auth_token=%XX", challenged)
        record("info-empty-query-falls-back-to-header", f"{INFO}?auth_token=", info_response)
        record("info-whitespace-query-overrides-header", f"{INFO}?auth_token=+", challenged)
        record("info-query-first-correct", query(INFO, [("auth_token", token), ("auth_token", wrong_token)]),
               info_response, None)
        record("info-query-first-wrong", query(INFO, [("auth_token", wrong_token), ("auth_token", token)]),
               challenged, None)
        record("info-query-first-empty", query(INFO, [("auth_token", ""), ("auth_token", token)]),
               challenged, None)
        record("info-query-unescaped-base64", f"{INFO}?auth_token={token}", challenged, None)
        for mode in ("navigate", "cors", "same-origin", "no-cors", "", "Navigate"):
            record(f"info-fetch-mode-{mode or 'empty'}", INFO, challenged if mode == "navigate" else denied,
                   None, {"Sec-Fetch-Mode": mode})
        record("info-forwarded-headers", INFO, info_response, headers={
            "Host": "advertised.invalid:12345", "X-Forwarded-Host": "forwarded.invalid",
            "X-Forwarded-Port": "12345", "X-Forwarded-Proto": "https",
            "Forwarded": 'for=192.0.2.1;host="proxy.invalid:443";proto=https',
        })
        record("info-head", INFO, success, method="HEAD")
        record("info-head-unauthenticated", INFO, {k: v for k, v in challenged.items() if k not in {"body", "wire_body"}},
               None, method="HEAD")
        record("info-trailing-slash", f"{INFO}/", info_response)
        record("info-post-is-absent", INFO, absent, method="POST")
        record("info-post-requires-auth-before-routing", INFO, challenged, None, method="POST")
        record("unknown-api-route-is-absent", "/api/v2-bootstrap-fixture-unknown", absent)
        record("unknown-api-route-requires-auth-before-routing", "/api/v2-bootstrap-fixture-unknown",
               challenged, None)

        base_project = {**success, "body": location_body(workspace, commit, workspace, workspace)}
        record("location-default", LOCATION, base_project)
        record("location-unauthenticated", LOCATION, challenged, None)
        record("location-wrong-query", query(LOCATION, [("auth_token", wrong_token)]), challenged)
        record("location-valid-query", query(LOCATION, [("auth_token", token)]), base_project, None)
        record("location-empty", query(LOCATION, [(DIRECTORY, "")]), base_project)
        record("location-flat-parameter", query(LOCATION, [("directory", nested)]), base_project)
        record("location-unknown-child", query(LOCATION, [("location[unknown]", nested)]), base_project)
        for label, directory, checkout in (
            ("nested-unicode", nested, workspace), ("linked-worktree", linked, linked),
            ("symlink-alias", alias, workspace), ("relative", nested.name, workspace),
        ):
            record(f"location-{label}", query(LOCATION, [(DIRECTORY, directory)]),
                   {**success, "body": location_body(directory, commit, checkout, workspace)})
        record("location-duplicate", query(LOCATION, [(DIRECTORY, nested), (DIRECTORY, linked)]),
               {**success, "body": location_body(nested, commit, workspace, workspace)})
        directory_header = {"X-OpenCode-Directory": quote(str(nested), safe="/+")}
        nested_project = {**success, "body": location_body(nested, commit, workspace, workspace)}
        record("location-header", LOCATION, nested_project, headers=directory_header)
        record("location-empty-query-falls-back-to-header", query(LOCATION, [(DIRECTORY, "")]),
               nested_project, headers=directory_header)
        record("location-query-overrides-header", query(LOCATION, [(DIRECTORY, linked)]),
               {**success, "body": location_body(linked, commit, linked, workspace)}, headers=directory_header)
        for transport, checkout in origin_checkouts.items():
            origin_id = hashlib.sha1(f"git-remote:{remotes[transport][1]}".encode()).hexdigest()
            record(f"location-origin-{transport}", query(LOCATION, [(DIRECTORY, checkout)]),
                   {**success, "body": location_body(checkout, origin_id, checkout, checkout)})
        non_git_label = "location-directory-without-git"
        non_git_path = query(LOCATION, [(DIRECTORY, plain)])
        # Markerless projects use the SHA-1 of the namespaced physical directory.
        project_id = hashlib.sha1(f"directory:{plain.resolve()}".encode()).hexdigest()
        non_git_expected = {**success, "body": location_body(plain, project_id, plain, plain)}
        for label in (non_git_label, f"{non_git_label}-repeated"):
            if record(label, non_git_path, non_git_expected) == non_git_expected:
                records[label]["body"]["project"]["id"] = "<non-git-project-id>"

        for label, path, directory in (
            ("missing", query(LOCATION, [(DIRECTORY, state / "missing")]), state / "missing"),
            ("invalid-utf8", f"{LOCATION}?location%5Bdirectory%5D=%ff", "�"),
        ):
            record(f"location-{label}", path, {
                "status": 404, "media_type": "application/json", "body": {
                    "_tag": "LocationNotFoundError", "location": {"directory": str(directory)},
                    "message": f"Location not found: {directory}",
                },
            })
        regular = record("location-file", query(LOCATION, [(DIRECTORY, regular_file)]), None)
        raw = regular.get("body") or {}
        reference = raw.get("ref", "") if isinstance(raw, dict) else ""
        if (not isinstance(reference, str) or not re.fullmatch(r"err_[0-9a-f]{8}", reference)
                or regular != {"status": 500, "media_type": "application/json", "body": {
                    "_tag": "UnknownError",
                    "message": "Server failed to handle the request. Check server logs for details.",
                    "ref": reference,
                }}):
            problems.append(f"location-file: invalid error envelope or reference: {records['location-file']!r}")
        else:
            records["location-file"]["body"]["ref"] = "<error-reference>"

        for path in ("/global/health", "/path"):
            label = f"no-v1-fallback-{path.removeprefix('/').replace('/', '-')}"
            legacy = record(label, path, None)
            stock_shell = stock and (legacy["status"], legacy["media_type"]) == (200, "text/html")
            if legacy["status"] != 404 and not stock_shell:
                problems.append(f"{label}: unexpected response on V1 route: {legacy!r}")

        for label, observed in records.items():
            body = observed.get("body")
            if label.startswith("info-") and observed["status"] == 200 and isinstance(body, dict):
                if body.get("version") == daemon.settings["version"]:
                    body["version"] = "<configured-version>"
                if body.get("hostname") == socket.gethostname():
                    body["hostname"] = "<system-hostname>"

    return commit, records, problems


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path, help="pinned OpenCode executable or platform archive")
    parser.add_argument("--candidate", required=True, type=Path, help="native V2 executable")
    parser.add_argument("--candidate-config", required=True, type=Path, help="candidate daemon settings JSON")
    parser.add_argument("--output", required=True, type=Path, help="write normalized observations and failures")
    args = parser.parse_args()

    with tempfile.TemporaryDirectory(prefix="opcode42-v2-bootstrap-") as tmp:
        root = Path(tmp).resolve()
        oracle = select_daemon(args.oracle, None, root)
        candidate = select_daemon(args.candidate, args.candidate_config, root)
        oracle_source, candidate_source = oracle.evidence(), candidate.evidence()
        candidate_is_stock = oracle_source["binary_sha256"] == candidate_source["binary_sha256"]
        oracle_commit, oracle_records, oracle_problems = collect(oracle, root / "oracle", stock=True)
        candidate_commit, candidate_records, candidate_problems = collect(
            candidate, root / "candidate", stock=candidate_is_stock,
        )

    problems = [f"oracle {problem}" for problem in oracle_problems]
    problems += [f"candidate {problem}" for problem in candidate_problems]
    if oracle_commit != candidate_commit:
        problems.append(f"fixture root commits differ: {oracle_commit} vs {candidate_commit}")
    for label in sorted(set(oracle_records) | set(candidate_records)):
        if label.startswith("no-v1-fallback-"):
            continue
        left, right = oracle_records.get(label), candidate_records.get(label)
        if (not candidate_is_stock and label.startswith("info-") and left and right
                and isinstance(left.get("body"), dict) and isinstance(right.get("body"), dict)
                and "capabilities" not in right["body"]):
            left = {**left, "body": {k: v for k, v in left["body"].items() if k != "capabilities"}}
        if left != right:
            problems.append(f"{label}: oracle {left!r}, candidate {right!r}")

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({
        "oracle": {**oracle_source, "fixture_root_commit": oracle_commit, "observations": oracle_records},
        "candidate": {**candidate_source, "fixture_root_commit": candidate_commit, "observations": candidate_records},
        "failures": problems,
    }, ensure_ascii=False, indent=2) + "\n")
    if problems:
        print("\n".join(problems), file=sys.stderr)
        return 1
    print(f"V2 discovery and location passed {len(oracle_records)} paired probes. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
