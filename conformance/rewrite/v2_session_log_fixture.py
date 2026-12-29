#!/usr/bin/env python3
"""Pair the local V2 session log stream and its committed watermark."""

import argparse
from contextlib import closing
import http.client
import json
from pathlib import Path
import socket
import sqlite3
import sys
import tempfile

sys.dont_write_bytecode = True
from capture import probe
from capture_v2_persistent_restart import require
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, PASSWORD, USER, credential, initialize_repository, server
from v2_daemon import select_daemon


LOG = "/api/experimental/session/"
SESSION = "/api/session/"
SID = "ses_log_fixture"
IMPORTED = "ses_log_imported"
LEGACY = "ses_log_legacy"


def exercise(daemon, state, checks):
    workspace = state / "workspace"
    env = isolated_environment(state / "home")
    initialize_repository(workspace, env)

    def call(method, route, value, status):
        response = probe(port, method, route, USER, value, password=PASSWORD)
        require(response["status"] == status, f"{route}: expected {status}, got {response!r}")
        return response.get("body", {}).get("data")

    def rename(sid, title):
        call("PATCH", SESSION + sid, {"title": title}, 204)

    def log(label, sid, query="", *, status=200, auth=True, changed=None, alias=None):
        headers = {"Accept": "text/event-stream"}
        if auth:
            headers["Authorization"] = "Basic " + credential()
        with closing(http.client.HTTPConnection(HOST, port, timeout=8)) as conn:
            conn.request("GET", LOG + sid + "/log" + query, headers=headers)
            reply = conn.getresponse()
            media = reply.getheader("Content-Type")
            require(reply.status == status, f"{label}: expected {status}, got {reply.status}")
            if status != 200:
                require(media == "application/json", f"{label}: wrong error media type {media!r}")
                checks[label] = {"status": status, "body": json.loads(reply.read())}
                return None
            require(media == "text/event-stream", f"{label}: wrong stream media type {media!r}")
            line = reply.readline()
            require(line.startswith(b"data: ") and reply.readline() == b"\n", f"{label}: wrong SSE framing {line!r}")
            frame = json.loads(line[6:])
            require(frame.get("type") == "log.synced" and frame.get("aggregateID") == sid
                    and set(frame) <= {"type", "aggregateID", "seq"}, f"{label}: invalid sync frame {frame!r}")
            if changed is None:
                require(reply.read() == b"", f"{label}: finite log emitted more than its sync frame")
            else:
                changed()
                if conn.sock is not None:
                    conn.sock.settimeout(0.25)
                try:
                    line = reply.readline()
                except (socket.timeout, TimeoutError):
                    pass
                else:
                    raise ValueError(f"{label}: following log closed or emitted an unexpected frame {line!r}")
            if alias:
                frame["aggregateID"] = alias
            checks[label] = frame
            return frame.get("seq")

    with server(daemon, state, workspace, env) as (port, _, _):
        call("POST", "/api/session", {"id": SID, "title": "Log fixture"}, 200)
        call("POST", "/api/session", {"id": LEGACY, "title": "Legacy log fixture"}, 200)
        log("unauthorized", SID, status=401, auth=False)
        log("missing-session", "ses_missing_log", status=404)
        log("invalid-session-id", "missing-log", status=400)
        for label, query in (
            ("nonnumeric", "?after=bad"), ("fractional", "?after=0.5"), ("negative", "?after=-1"),
            ("unsafe-int", "?after=9007199254740992"), ("multiple-after", "?after=0&after=1"),
            ("invalid-follow", "?follow=yes"), ("multiple-follow", "?follow=true&follow=false"),
        ):
            log(label, SID, query, status=400)
        require(log("created", SID) == 0, "a native creation must have sequence zero")
        require(log("empty-cursor", SID, "?after=") == 0, "empty cursor changed the watermark")
        rename(SID, "First rename")
        require(log("published", SID, "?follow=false") == 1, "rename did not advance the watermark")
        require(log("beyond-watermark", SID, "?after=0x100") == 1, "large cursor changed the watermark")
        require(log("following", SID, "?follow=true", changed=lambda: rename(SID, "Second rename")) == 1,
                "following changed the initial watermark")
        require(log("reopened-after-follow", SID) == 2, "new log did not see the following mutation")

        stamp = 1_700_000_000_000
        location = {"directory": str(workspace)}
        info = {"id": IMPORTED, "projectID": "fixture", "location": location, "title": "Imported log",
                "time": {"created": stamp, "updated": stamp}, "cost": 0,
                "tokens": {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}}}
        messages = [{"id": f"msg_log_imported_{i}", "type": "user", "time": {"created": stamp + i}, "text": f"Imported {i}"}
                    for i in range(2)]
        call("POST", "/api/experimental/session/import", {"info": info, "location": location, "messages": messages}, 200)
        require(log("imported", IMPORTED) == len(messages), "imported messages did not reserve sequences")
        child = call("POST", SESSION + IMPORTED + "/fork", {}, 200)["id"]
        forked = log("forked", child, alias="<fork>")
        require(forked == len(messages) + 1, "fork must reserve inherited slots and its own inbox admission")
        require(log("source-after-fork", IMPORTED) == len(messages), "fork mutated the source sequence")

    # Both stores can contain sessions created before V2 event counters.
    database, = Path(env["XDG_DATA_HOME"]).rglob("*.db")
    with sqlite3.connect(database) as connection:
        if daemon.source == "candidate-executable":
            connection.execute("DELETE FROM session_v2_fields WHERE session_id = ?", (LEGACY,))
        else:
            connection.execute("DELETE FROM event_sequence WHERE aggregate_id = ?", (LEGACY,))
    with server(daemon, state, workspace, env) as (port, _, _):
        require(log("restart", SID) == 2 and log("fork-restart", child, alias="<fork>") == forked,
                "restart changed a committed watermark")
        require(log("legacy-no-counter", LEGACY) is None, "an old session has no V2 watermark")
        rename(LEGACY, "First V2 event in a legacy session")
        require(log("legacy-first-event", LEGACY) == 0, "the first V2 event in an old session gets sequence zero")
        call("DELETE", SESSION + child, None, 204)
        log("deleted-session", child, status=404)
        # The not-found envelope includes a generated fork ID.
        body = checks["deleted-session"]["body"]
        body["sessionID"] = "<fork>"
        body["message"] = body["message"].replace(child, "<fork>")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--candidate-config", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    report, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-session-log-") as directory:
        root = Path(directory).resolve()
        for label, binary, settings in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            daemon = select_daemon(binary, settings, root)
            checks = {}
            report[label] = {**daemon.evidence(), "checks": checks}
            try:
                exercise(daemon, root / label, checks)
            except (KeyError, OSError, RuntimeError, ValueError, sqlite3.Error, http.client.HTTPException) as error:
                failures.append(f"{label}: {error}")
    if not failures:
        oracle, candidate = (report[label]["checks"] for label in ("oracle", "candidate"))
        for label in sorted(oracle.keys() | candidate.keys()):
            if oracle.get(label) != candidate.get(label):
                failures.append(f"{label}: oracle={oracle.get(label)!r}, candidate={candidate.get(label)!r}")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": failures}, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 session log passed {len(oracle)} paired checks. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
