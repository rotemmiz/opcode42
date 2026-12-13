#!/usr/bin/env python3
"""Produce and restore a populated pre-0002 Opcode database in private state."""

import argparse
import base64
from contextlib import closing, contextmanager
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import shutil
import sqlite3
import subprocess
import tempfile
import time
from urllib.parse import quote, urlsplit

REPO = Path(__file__).resolve().parents[2]
OLD_REF = "cf916952d3906366576b1b7fc2c4e552b40d5fd9"
CURRENT_REF = "cad9121fae75533c6cc226c7510a43d0b185c11f"
WORKLOAD = Path("bench/workloads/streamed-text.v1.json")
PASSWORD = "opcode42-disposable-migration"
AUTH = "Basic " + base64.b64encode(f"opencode:{PASSWORD}".encode()).decode()
PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4YJHwHwAGLAKI7aYkTgAAAABJRU5ErkJggg=="
ATTACHMENT = "data:image/png;base64," + PNG
LEGACY_TABLES = ("project", "session", "message", "part")


def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def git(*args, directory=REPO, env=None):
    return subprocess.check_output(["git", *args], cwd=directory, env=env)


def extract_source(revision, destination):
    destination.mkdir()
    with subprocess.Popen(["git", "archive", revision], cwd=REPO, stdout=subprocess.PIPE) as archive:
        subprocess.run(["tar", "-xf", "-", "-C", destination], stdin=archive.stdout, check=True)
        if archive.wait() != 0:
            raise RuntimeError(f"could not archive {revision}; full fixture history is required")


def build_binaries(state):
    old_tree, current_tree = state / "old", state / "current"
    extract_source(OLD_REF, old_tree)
    extract_source(CURRENT_REF, current_tree)
    environment = {**os.environ, "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off"}
    old, current, provider = (state / name for name in ("forged", "opcoded", "scripted-model"))
    for output, directory, package in (
        (old, old_tree, "./cmd/forged"),
        (current, current_tree, "./cmd/opcoded"),
        (provider, current_tree, "./bench/cmd/scripted-model"),
    ):
        subprocess.run(["go", "build", "-buildvcs=false", "-o", output, package],
                       cwd=directory, env=environment, check=True)
    return old, current, provider, current_tree / WORKLOAD


def fixture_environment(home):
    home.mkdir(parents=True)
    (home / "tmp").mkdir()
    return {
        "PATH": os.environ["PATH"],
        "HOME": str(home),
        "TMPDIR": str(home / "tmp"),
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_CONFIG_GLOBAL": os.devnull,
        "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1",
        "OPENCODE_SERVER_PASSWORD": PASSWORD,
        **{f"XDG_{name.upper()}_HOME": str(home / name) for name in ("config", "data", "state", "cache")},
    }


def workspace(root, name, env):
    directory = root / name
    directory.mkdir(parents=True)
    (directory / "README.md").write_text(f"# Migration fixture workspace {name}\n")
    identity = {**env, "GIT_AUTHOR_NAME": "Migration Fixture", "GIT_AUTHOR_EMAIL": "fixture@example.invalid",
                "GIT_COMMITTER_NAME": "Migration Fixture", "GIT_COMMITTER_EMAIL": "fixture@example.invalid",
                "GIT_AUTHOR_DATE": "2020-01-01T00:00:00Z", "GIT_COMMITTER_DATE": "2020-01-01T00:00:00Z"}
    git("init", "-q", directory=directory, env=identity)
    git("add", "README.md", directory=directory, env=identity)
    git("-c", "commit.gpgsign=false", "commit", "-qm", "Fixture workspace", directory=directory, env=identity)
    return directory


def wait_for(label, process, probe):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise RuntimeError(f"{label} exited with {process.returncode}; see the run logs")
        result = probe()
        if result is not None:
            return result
        time.sleep(0.05)
    raise RuntimeError(f"timed out waiting for {label}; see the run logs")


@contextmanager
def daemon(binary, args, cwd, env, log, url_pattern):
    with log.open("wb") as stream, subprocess.Popen(
        [binary, *args], cwd=cwd, env=env, stdout=stream, stderr=subprocess.STDOUT,
    ) as process:
        try:
            def read_url():
                match = re.search(url_pattern, log.read_text(errors="replace"))
                return match[1] if match else None

            url = wait_for(binary.name, process, read_url)
            yield int(urlsplit(url).port), process
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
                    raise RuntimeError(f"{binary.name} failed to stop cleanly; see {log}")


def request(port, method, path, directory, body=None):
    with closing(http.client.HTTPConnection("127.0.0.1", port, timeout=15)) as client:
        headers = {"Authorization": AUTH, "x-opencode-directory": quote(str(directory), safe=""), "Accept": "application/json"}
        if body is not None:
            headers["Content-Type"] = "application/json"
        client.request(method, path, json.dumps(body) if body is not None else None, headers)
        response = client.getresponse()
        data = response.read()
    if response.status != 200 or response.headers.get_content_type() != "application/json":
        raise RuntimeError(f"{method} {path} returned {response.status}: {data[:512]!r}")
    return json.loads(data)


@contextmanager
def server(binary, db, cwd, provider, output, phase, *, v2=False):
    env = fixture_environment(output / f"{phase}-home")
    # Both daemons consult a fresh model cache before fetching. Keep every
    # provider call on the scripted loopback endpoint.
    catalog = Path(env["HOME"]) / "models.json"
    catalog.write_text("{}\n")
    base_url = f"http://127.0.0.1:{provider}/v1"
    for prefix in ("FORGE", "OPCODE"):
        env.update({f"{prefix}_DB": str(db), f"{prefix}_MODELS_CACHE": str(catalog),
                    f"{prefix}_PROVIDER_BASE_URL": base_url, f"{prefix}_PROVIDER_API_KEY": "fixture"})
    arguments = ["--host", "127.0.0.1", "--port", "0"]
    if v2:
        env["OPENCODE_PASSWORD"] = PASSWORD
        arguments.append("--experimental-v2")
    with daemon(binary, arguments, cwd, env,
                output / f"{phase}.log", r"listening on (http://127\.0\.0\.1:\d+)") as (port, process):
        if v2:
            info = request(port, "GET", "/api/info", cwd)
            assert info["version"], info
        else:
            info = request(port, "GET", "/global/health", cwd)
            assert info["healthy"] is True, info
        yield port, process


def seed(port, directories, workload):
    sessions = []
    for index, directory in enumerate(directories, 1):
        session = request(port, "POST", "/session", directory, {})
        path = "/session/" + session["id"]
        title = f"Produced legacy session {index}"
        updated = request(port, "PATCH", path, directory, {"title": title})
        assert updated["title"] == title
        text = workload["prompt_template"] % index
        parts = [{"type": "text", "text": text}]
        if index == 1:
            parts.append({"type": "file", "mime": "image/png", "url": ATTACHMENT, "filename": "fixture.png"})
        reply = request(port, "POST", path + "/message", directory, {
            "model": {"providerID": workload["provider_id"], "modelID": workload["script"]["model"]},
            "parts": parts,
        })
        assert any(part.get("text") == workload["expected_reply"] for part in reply["parts"]), reply
        if index == 2:
            archived = request(port, "PATCH", path, directory, {"time": {"archived": 1730000000123}})
            assert archived["time"]["archived"] == 1730000000123
        sessions.append((directory, session["id"]))
    return sessions


def read_sessions(port, sessions):
    state = {}
    for directory, session_id in sessions:
        path = "/session/" + session_id
        state[session_id] = {"session": request(port, "GET", path, directory),
                             "history": request(port, "GET", path + "/message", directory)}
    return state


def read_v2_sessions(port, expected, cwd):
    projects = {row["id"]: row for row in request(port, "GET", "/api/project", cwd)}
    listed = {row["id"]: row for row in request(port, "GET", "/api/session", cwd)["data"]}
    assert listed.keys() == expected.keys(), listed
    assert projects.keys() == {row["session"]["projectID"] for row in expected.values()}, projects
    histories = {}
    for session_id, row in expected.items():
        session = row["session"]
        directory = Path(session["directory"])
        project = projects[session["projectID"]]
        assert project["canonical"] == str(directory), project
        path = f"/api/session/{session_id}"
        detail = request(port, "GET", path, directory)["data"]
        assert detail == listed[session_id], detail
        for key in ("id", "projectID", "title", "time", "cost", "tokens"):
            assert detail[key] == session[key], (key, detail, session)
        assert detail["location"] == {"directory": str(directory)}, detail
        messages = path + "/message"
        history = request(port, "GET", messages + "?order=asc", directory)["data"]
        assert [entry["id"] for entry in history] == [entry["info"]["id"] for entry in row["history"]], history
        for native, legacy in zip(history, row["history"]):
            info = legacy["info"]
            assert native["type"] == info["role"] and native["time"] == info["time"], native
            text = [part["text"] for part in legacy["parts"] if part["type"] == "text"]
            if native["type"] == "user":
                assert native["text"] == "\n".join(text), native
                files = [{"data": part["url"].split(",", 1)[1], "mime": part["mime"],
                          "name": part["filename"], "source": {"type": "inline"}}
                         for part in legacy["parts"] if part["type"] == "file"]
                assert native.get("files", []) == files, native
            else:
                assert [part["text"] for part in native["content"] if part["type"] == "text"] == text, native
                assert native["model"] == {"id": info["modelID"], "providerID": info["providerID"]}, native
                assert native["tokens"] == {key: value for key, value in info["tokens"].items() if key != "total"}, native
            assert request(port, "GET", f"{messages}/{native['id']}", directory)["data"] == native
        histories[session_id] = history
    return {"projects": projects, "sessions": listed, "histories": histories}


def inspect_db(path):
    with closing(sqlite3.connect(path.as_uri() + "?immutable=1", uri=True)) as db:
        assert db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], path
        assert db.execute("PRAGMA foreign_key_check").fetchall() == [], path
        version, = db.execute("PRAGMA user_version").fetchone()
        tables = {}
        for table in LEGACY_TABLES:
            rows = db.execute(f"SELECT * FROM {table} ORDER BY id").fetchall()
            digest = hashlib.sha256(json.dumps(rows, ensure_ascii=False).encode()).hexdigest()
            tables[table] = {"rows": len(rows), "sha256": digest}
    return {"user_version": version, "legacy_tables": tables, "integrity_check": "ok", "foreign_key_check": "ok"}


def live_backup(source, target):
    wal = source.with_name(source.name + "-wal")
    assert wal.stat().st_size > 32, "source did not have live WAL frames"
    source_hashes = {"database": sha256(source), "wal": sha256(wal)}
    with closing(sqlite3.connect(source.as_uri() + "?mode=ro", uri=True)) as origin, \
            closing(sqlite3.connect(target)) as backup:
        assert origin.execute("PRAGMA journal_mode").fetchone() == ("wal",)
        origin.backup(backup)
    assert source_hashes == {"database": sha256(source), "wal": sha256(wal)}, "backup changed source data"
    target.chmod(0o400)
    return {"live_source_sha256": source_hashes, "backup_sha256": sha256(target)}


def writable_copy(source, target):
    shutil.copyfile(source, target)
    target.chmod(0o600)
    assert sha256(source) == sha256(target), target


def verify_v2(candidate, old, provider, output, backup, snapshot, sessions, expected, git_env):
    path = output / "v2-upgrade.sqlite"
    cwd = sessions[0][0]
    writable_copy(backup, path)
    with server(candidate, path, cwd, provider, output, "v2-upgrade", v2=True) as (port, _):
        upgraded = read_v2_sessions(port, expected, cwd)
    upgraded_db = inspect_db(path)
    assert upgraded_db["user_version"] > 2 and upgraded_db["legacy_tables"] == snapshot["legacy_tables"], upgraded_db
    with server(candidate, path, cwd, provider, output, "v2-restart", v2=True) as (port, _):
        assert read_v2_sessions(port, expected, cwd) == upgraded
    assert inspect_db(path) == upgraded_db

    extra = workspace(output, "project-after-v1-rollback", git_env)
    with server(old, path, cwd, provider, output, "v2-rollback-to-v1") as (port, _):
        assert read_sessions(port, sessions) == expected
        project_session = request(port, "POST", "/session", extra, {})
        after_rollback = read_sessions(port, [*sessions, (extra, project_session["id"])])
    rollback_db = inspect_db(path)
    with server(candidate, path, cwd, provider, output, "v2-reupgrade", v2=True) as (port, _):
        reupgraded = read_v2_sessions(port, after_rollback, cwd)
    assert inspect_db(path) == rollback_db
    return {"candidate_sha256": sha256(candidate), "storage": upgraded_db, "upgrade_readback": upgraded,
            "reupgrade_readback": reupgraded}


def verify(output, state, candidate=None):
    old, current, provider, workload_file = build_binaries(state)
    git_env = fixture_environment(state / "git-home")
    directories = [workspace(output, f"project-{name}", git_env) for name in ("alpha", "beta")]
    source, backup = output / "source.sqlite", output / "backup.sqlite"
    upgrade, rollback = output / "upgrade.sqlite", output / "rollback.sqlite"
    workload = json.loads(workload_file.read_bytes())
    with daemon(provider, ["--workload", str(workload_file), "--port", "0"], REPO, git_env,
                output / "provider.log", r"^(http://127\.0\.0\.1:\d+/v1)") as (provider_port, _):
        with server(old, source, directories[0], provider_port, output, "old-source") as (port, process):
            sessions = seed(port, directories, workload)
            expected = read_sessions(port, sessions)
            assert len({row["session"]["projectID"] for row in expected.values()}) == 2
            for index, row in enumerate(expected.values(), 1):
                user, assistant = row["history"]
                assert user["info"]["role"] == "user" and assistant["info"]["role"] == "assistant"
                assert any(part.get("text") == workload["prompt_template"] % index for part in user["parts"])
                assert any(part.get("text") == workload["expected_reply"] for part in assistant["parts"])
            first = next(iter(expected.values()))
            attachments = [part for part in first["history"][0]["parts"] if part["type"] == "file"]
            assert [part["url"] for part in attachments] == [ATTACHMENT], attachments
            custody = live_backup(source, backup)
            assert process.poll() is None
            assert read_sessions(port, sessions) == expected
            snapshot = inspect_db(backup)
            assert snapshot["user_version"] == 1, snapshot

            directory, session_id = sessions[0]
            changed = request(port, "PATCH", f"/session/{session_id}", directory,
                              {"title": "Source-only edit after backup"})
            assert changed["title"] == "Source-only edit after backup"
            expected_source = read_sessions(port, sessions)
        custody["source_after_checkpoint_sha256"] = sha256(source)

        with server(old, source, directories[0], provider_port, output, "old-restart") as (port, _):
            assert read_sessions(port, sessions) == expected_source
        source_restarted = inspect_db(source)
        assert source_restarted["user_version"] == 1, source_restarted

        writable_copy(backup, upgrade)
        for phase in ("current-upgrade", "current-restart"):
            with server(current, upgrade, directories[0], provider_port, output, phase) as (port, _):
                assert read_sessions(port, sessions) == expected
            upgraded = inspect_db(upgrade)
            assert upgraded["user_version"] == 2 and upgraded["legacy_tables"] == snapshot["legacy_tables"], upgraded

        writable_copy(backup, rollback)
        with server(old, rollback, directories[0], provider_port, output, "old-rollback") as (port, _):
            assert read_sessions(port, sessions) == expected
        assert inspect_db(rollback) == snapshot
        v2 = verify_v2(candidate, old, provider_port, output, backup, snapshot, sessions, expected, git_env) if candidate else None
        assert sha256(backup) == custody["backup_sha256"], "backup changed after rollback rehearsal"

    return {
        "scope": "V1 backup, restart, schema 0002 upgrade and rollback rehearsal",
        "old_commit": OLD_REF,
        "current_commit": CURRENT_REF,
        "binary_sha256": {"old": sha256(old), "current": sha256(current), "scripted_provider": sha256(provider)},
        "custody": custody,
        "backup": snapshot,
        "source_restarted": source_restarted,
        "upgraded_and_restarted": upgraded,
        "rollback": "old daemon reopened a separate copy of the unchanged backup",
        "attachment_sha256": hashlib.sha256(base64.b64decode(PNG, validate=True)).hexdigest(),
        "backup_http_readback": expected,
        **({"v2": v2} if v2 else {}),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="new private directory for generated fixture data and evidence")
    parser.add_argument("--candidate", type=Path, help="also rehearse the upgrade and rollback with this V2 opcoded")
    args = parser.parse_args()
    os.umask(0o077)
    output = args.output.resolve()
    output.mkdir(mode=0o700)
    with tempfile.TemporaryDirectory(prefix="opcode42-migration-build-") as directory:
        result = verify(output, Path(directory).resolve(), args.candidate.resolve(strict=True) if args.candidate else None)
    (output / "evidence.json").write_text(json.dumps(result, indent=2) + "\n")
    print(output / "evidence.json")


if __name__ == "__main__":
    main()
