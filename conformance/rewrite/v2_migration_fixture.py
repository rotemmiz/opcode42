#!/usr/bin/env python3
"""Compare interrupted stock and Go V1 migration using public V2 exports."""

import argparse
from contextlib import closing
from dataclasses import replace
import json
import os
from pathlib import Path
import platform
import signal
import sqlite3
import tempfile
import time

import capture_v1_migration_baseline as legacy
from capture import ROOT, install_binary, sha256
from capture_v2_persistent_restart import require
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import credential, request, server
from v2_daemon import select_daemon


ROUTE = "/api/experimental/migration/v1"
EXPORT = "/api/experimental/session/{}/export"
AUTH = "Basic " + credential()
TOTAL = 800


def old_binary(path, state):
    arch = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{arch}"
    manifest = json.loads((ROOT / "oracles.json").read_bytes())["v1.15.11"]["archives"][host]
    return path if sha256(path) == manifest.get("binary_sha256") else install_binary(path, manifest, state)


def seed_backup(binary, root, directory):
    env = isolated_environment(root / "v1-home")
    env.update(OPENCODE_SERVER_PASSWORD=legacy.PASSWORD)
    backup = root / "v1-backup.sqlite"
    with legacy.daemon(binary, ["serve", "--hostname", "127.0.0.1", "--port", "0"], directory,
                       env, root / "v1.log", r"listening on (http://127\.0\.0\.1:\d+)") as (port, _):
        def call(method, path, data):
            return legacy.request(port, method, path, directory, data)
        sessions = []
        for index in range(TOTAL):
            values = {"title": f"Legacy session {index:04d}"}
            if index == 1:
                values["parentID"] = sessions[0]
            sessions.append(call("POST", "/session", values)["id"])
        call("POST", f"/session/{sessions[0]}/message", {
            "noReply": True, "model": {"providerID": "openai", "modelID": "gpt-4o-mini"},
            "parts": [{"type": "text", "text": "Stored V1 prompt"}, {
                "type": "file", "url": legacy.ATTACHMENT, "mime": "image/png", "filename": "fixture.png",
            }],
        })
        call("PATCH", f"/session/{sessions[1]}", {"time": {"archived": 1730000000123}})
        original = Path(env["XDG_DATA_HOME"]) / "opencode" / "opencode.db"
        custody = legacy.live_backup(original, backup)
    return backup, custody["backup_sha256"], sessions


def status(port, auth=AUTH):
    reply = request(port, ROUTE, auth)
    require(reply["status"] == 200 and reply["media_type"] == "application/json", f"migration status: {reply}")
    return reply["body"]


def complete(port):
    deadline = time.monotonic() + 20
    body = None
    while time.monotonic() < deadline:
        body = status(port)
        if body.get("status") in ("completed", "error"):
            return body
        time.sleep(0.01)
    raise ValueError(f"migration did not reach a terminal status, last observed {body}")


def interrupt(port, pid):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        body = status(port)
        require(body["status"] == "running", f"migration completed before the interruption: {body}")
        progress = body["progress"]
        if 0 < progress.get("numerator", 0) < TOTAL:
            require(progress["label"] == "Migrating sessions" and progress["denominator"] == TOTAL, progress)
            os.kill(pid, signal.SIGKILL)
            return body
        time.sleep(0.002)
    raise ValueError("could not observe committed migration progress")


def exports(port, ids):
    for sid in ids:
        reply = request(port, EXPORT.format(sid), AUTH)
        require(reply["status"] == 200, reply)
        yield reply["body"]["data"]


def sqlite_rows(path, query, *, checkpointed=False):
    mode = "?immutable=1" if checkpointed else "?mode=ro"
    with closing(sqlite3.connect(path.as_uri() + mode, uri=True)) as db:
        return db.execute(query).fetchall()


def clean_status(daemon, state, directory):
    env = isolated_environment(state / "home")
    with server(daemon, state, directory, env) as (port, _, _):
        unauthorized = request(port, ROUTE, None)
        require(unauthorized["status"] == 401, unauthorized)
        clean = status(port)
        require(clean == {"status": "completed"}, clean)
        return {"unauthorized": unauthorized, "clean": clean}


def run_stock(daemon, state, directory, backup, ids):
    env = isolated_environment(state / "home")
    db = Path(env["XDG_DATA_HOME"]) / "opencode" / "opencode.db"
    db.parent.mkdir(parents=True)
    legacy.writable_copy(backup, db)
    with server(daemon, state, directory, env) as (port, pid, _):
        interrupted = interrupt(port, pid)
    count, = sqlite_rows(db, "SELECT count(*) FROM session_v2")[0]
    require(interrupted["progress"]["numerator"] <= count < TOTAL, count)
    journal, = sqlite_rows(db, "SELECT value FROM kv WHERE key = 'migration.v1-v2'")[0]
    journal = json.loads(journal)
    require(journal["phase"] == "sessions" and journal["cursor"] in ids, journal)
    with server(daemon, state, directory, env) as (port, _, _):
        completed = complete(port)
        require(completed == {"status": "completed"}, completed)
        records = list(exports(port, ids))
    require(sqlite_rows(db, "SELECT id FROM session_v2 ORDER BY id") == [(sid,) for sid in sorted(ids)],
            "stock migration lost a session identity")
    return records, {"interrupted": interrupted, "committed": count, "completed": completed}


def with_export(daemon, source):
    args = [*daemon.settings["arguments"], "--import-v1-exports", str(source)]
    return replace(daemon, settings={**daemon.settings, "arguments": args})


def run_go(daemon, state, directory, source, records):
    env = isolated_environment(state / "home")
    db = Path(env["XDG_DATA_HOME"]) / "opcode42" / "opcode42.db"
    migration = with_export(daemon, source)
    with server(migration, state, directory, env) as (port, pid, _):
        interrupted = interrupt(port, pid)
    digest, count, offset = sqlite_rows(db, "SELECT digest, imported, byte_offset FROM v1_export_import")[0]
    require(digest == sha256(source) and interrupted["progress"]["numerator"] <= count < TOTAL and offset > 0,
            (digest, count, offset))
    require(sqlite_rows(db, "SELECT id FROM session ORDER BY id") ==
            [(sid,) for sid in sorted(record["info"]["id"] for record in records[:count])],
            "Go migration did not commit exactly the recorded prefix")
    with server(daemon, state, directory, env) as (port, _, _):
        required = status(port)
        require(required == {"status": "required"}, required)
    ids = [record["info"]["id"] for record in records]
    with server(migration, state, directory, env) as (port, _, _):
        completed = complete(port)
        require(completed == {"status": "completed"}, completed)
        reopened = list(exports(port, ids))
    projects = {row["info"]["projectID"] for row in reopened}
    require(len(projects) == 1 and next(iter(projects)) != records[0]["info"]["projectID"], projects)
    for original, actual in zip(records, reopened):
        info = {**original["info"], "projectID": actual["info"]["projectID"], "location": {"directory": str(directory)}}
        require(actual == {"info": info, "messages": original["messages"]}, actual)
    with server(migration, state, directory, env) as (port, _, _):
        replayed = complete(port)
        require(replayed == completed and list(exports(port, ids[:2])) == reopened[:2], replayed)
    journal = sqlite_rows(db, "SELECT imported, total, byte_offset FROM v1_export_import", checkpointed=True)
    require(journal == [(TOTAL, TOTAL, source.stat().st_size - 1)], journal)
    conflict = state / "conflict.jsonl"
    conflict.write_text(json.dumps(records[0]) + "\n")
    with server(with_export(daemon, conflict), state, directory, env) as (port, _, _):
        rejected = complete(port)
        require(rejected["status"] == "error" and ids[0] in rejected["error"], rejected)
        require(list(exports(port, ids[:1])) == reopened[:1], "conflict altered the existing session")
    require(sqlite_rows(db, "SELECT imported, byte_offset FROM v1_export_import WHERE imported < total", checkpointed=True) ==
            [(0, 0)], "conflict advanced the import checkpoint")
    require(sqlite_rows(db, "PRAGMA integrity_check", checkpointed=True) == [("ok",)] and
            not sqlite_rows(db, "PRAGMA foreign_key_check", checkpointed=True),
            "Go target failed SQLite integrity checks")
    return {"interrupted": interrupted, "committed": count, "required": required, "completed": completed,
            "replayed": replayed, "conflict": rejected, "verified_exports": len(reopened)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for option in ("legacy", "oracle", "candidate", "candidate-config", "output"):
        parser.add_argument("--" + option, type=Path, required=True)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="opcode42-v1-v2-migration-") as tmp:
        root = Path(tmp).resolve()
        states = {label: root / label for label in ("v1", "oracle", "candidate")}
        for state in states.values():
            state.mkdir()
        v1 = old_binary(args.legacy, states["v1"])
        oracle = select_daemon(args.oracle, None, states["oracle"])
        candidate = select_daemon(args.candidate, args.candidate_config, states["candidate"])
        git_env = legacy.fixture_environment(root / "git-home")
        origin = legacy.workspace(root, "V1 workspace", git_env)
        destination = legacy.workspace(root, "Go workspace λ", git_env)
        oracle_clean = clean_status(oracle, root / "clean-stock", origin)
        candidate_clean = clean_status(candidate, root / "clean-go", destination)
        require(candidate_clean == oracle_clean, (oracle_clean, candidate_clean))
        backup, digest, ids = seed_backup(v1, root, origin)
        records, stock = run_stock(oracle, states["oracle"], origin, backup, ids)
        require(records[0]["messages"][0]["files"][0]["data"] == legacy.PNG, records[0])
        require(records[1]["info"]["parentID"] == ids[0] and
                records[1]["info"]["time"]["archived"] == 1730000000123, records[1])
        source = root / "converted-exports.jsonl"
        with source.open("w") as stream:
            for record in records:
                stream.write(json.dumps({**record, "location": {"directory": str(destination)}}) + "\n")
        go = run_go(candidate, states["candidate"], destination, source, records)
        require(sha256(backup) == digest, "stock source backup was changed")
        report = {
            "legacy_sha256": sha256(v1),
            "oracle": {**oracle.evidence(), **oracle_clean, **stock},
            "candidate": {**candidate.evidence(), **candidate_clean, **go},
            "verified_parent": True, "verified_attachment": True, "verified_archive": True,
        }
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(report, indent=2) + "\n")
    print(f"V2 migration recovered and verified {TOTAL} sessions on both daemons. Evidence: {args.output}")


if __name__ == "__main__":
    main()
