#!/usr/bin/env python3
"""Pair V2 binary file writes and scoped file-watch lifecycles."""

import argparse
from contextlib import ExitStack, closing
import http.client
import json
from pathlib import Path
import re
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_v2_persistent_restart import require
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import DIRECTORY, HOST, PASSWORD, USER, credential, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream


WATCH = "/api/experimental/fs/watch"
WRITE = "/api/experimental/fs/write"
EVENT = "filesystem.changed"
BINARY = b"\x00\xff\r\n\xfa\x80file"
OCTETS = "application/octet-stream"


def exercise(daemon, state, checks):
    workspace = state / "files λ"
    workspace.mkdir(parents=True)
    outside = state / "outside"
    outside.mkdir()
    env = isolated_environment(state / "home")
    watched = workspace / "watch.txt"
    watched.write_text("initial")
    marker = workspace / "marker.txt"
    marker.touch()
    outside_file = outside / "outside.txt"
    outside_file.write_text("outside")
    (workspace / "inside-link").symlink_to(watched.name)
    (workspace / "outside-link").symlink_to(outside_file)

    def record(label, response, status):
        require(response["status"] == status, f"{label}: expected {status}, received {response!r}")
        body = response.get("body")
        if status == 500:
            require(body.get("_tag") == "UnknownError" and re.fullmatch(r"err_[0-9a-f]{8}", body.get("ref", "")),
                    f"{label}: wrong server error {response!r}")
            response = {**response, "body": {**body, "ref": "<error-ref>"}}
        checks[label] = normalize(response, {str(state): "<fixture>"})

    def watch(label, method, path=None, status=204, *, body=None, query="", user=USER):
        value = {"path": path} if body is None else body
        record(label, probe(port, method, WATCH + query, user, value, password=PASSWORD), status)

    def write(label, query, data, status, media=OCTETS, auth=True):
        headers = {"Authorization": f"Basic {credential()}"} if auth else {}
        if media is not None:
            headers["Content-Type"] = media
        with closing(http.client.HTTPConnection(HOST, port, timeout=8)) as conn:
            conn.request("POST", WRITE + query, data, headers)
            reply = conn.getresponse()
            raw = reply.read()
            media_type = reply.getheader("Content-Type")
            body = json.loads(raw) if media_type == "application/json" else raw.decode()
            record(label, {"status": reply.status, "media_type": media_type, "body": body}, status)

    def event(label, stream, path, kind, forbidden=None):
        deadline = time.monotonic() + 8
        for _ in range(64):
            frame = stream.frame(deadline)
            if frame is None:
                continue
            file = frame["data"].get("file")
            require(file != forbidden, f"{label}: a removed file watch still emitted {frame!r}")
            if file == str(path) and frame["data"].get("event") == kind:
                require(frame["type"] == EVENT and frame["location"] == {"directory": str(workspace)} and "durable" not in frame,
                        f"{label}: invalid watch event {frame!r}")
                checks[label] = normalize({k: frame[k] for k in ("type", "location", "data")}, {str(state): "<fixture>"})
                return
        raise ValueError(f"{label}: missing {kind} event")

    def query(path):
        return "?" + urlencode({"path": str(path)})

    def observe(label, path, action, *, kind="change", forbidden=None):
        with ExitStack() as stack:
            stream = Stream(stack, port, label, query=f"types={EVENT}")
            action()
            event(label, stream, path, kind, forbidden)

    with server(daemon, state, workspace, env) as (port, _, _):
        watch("watch-anonymous", "POST", watched.name, 401, user=None)
        watch("unwatch-anonymous", "DELETE", watched.name, 401, user=None)
        watch("watch-missing-location", "POST", watched.name, 404,
              query="?" + urlencode({DIRECTORY: str(state / "absent")}))
        watch("watch-invalid-location", "POST", watched.name, 400, query="?location=invalid")
        for method in ("POST", "DELETE"):
            watch(f"{method}-missing-path", method, status=400, body={})
            watch(f"{method}-wrong-path-type", method, status=400, body={"path": 1})
        for name, path in (("missing", "missing.txt"), ("parent", "../outside/outside.txt"),
                           ("directory", "."), ("outside-link", "outside-link"), ("nul", "name\0")):
            watch(f"watch-{name}", "POST", path, 404)
        watch("watch-inside-link", "POST", "inside-link")
        watch("unwatch-inside-link", "DELETE", "inside-link")
        watch("watch-absolute", "POST", str(watched))
        watch("watch-renew", "POST", "./" + watched.name)
        watch("watch-marker", "POST", marker.name)
        watch("unwatch-missing", "DELETE", "missing.txt")
        watch("unwatch-other-location", "DELETE", str(watched), query="?" + urlencode({DIRECTORY: str(outside)}))
        observe("watched-write", watched, lambda: write("write-and-notify", query(watched.name), BINARY, 200))
        require(watched.read_bytes() == BINARY, "watched binary content changed in transit")
        staged = workspace / "staged.txt"
        staged.write_text("atomic replacement")
        observe("watched-replace", watched, lambda: staged.replace(watched))
        observe("watched-unlink", watched, watched.unlink, kind="unlink")
        observe("watched-recreate", watched, watched.touch)
        removed = probe(port, "DELETE", "/api/debug/location?" + urlencode({DIRECTORY: str(workspace)}), USER, password=PASSWORD)
        record("evict-watch-location", removed, 204)
        observe("watch-survives-location-eviction", watched, lambda: watched.write_text("still watched"))
        watch("unwatch", "DELETE", watched.name)
        watch("unwatch-again", "DELETE", watched.name)
        def write_after_unwatch():
            watched.write_text("unwatched")
            time.sleep(0.15)
            marker.write_text("watch barrier")

        observe("unwatch-preserves-other-file", marker, write_after_unwatch, forbidden=str(watched))

        write("write-anonymous", query("forbidden"), BINARY, 401, auth=False)
        write("write-missing-path", "", BINARY, 400)
        write("write-duplicate-path", "?path=a&path=b", BINARY, 400)
        write("write-path-is-directory", "?path=", BINARY, 500)
        write("write-missing-media", query("forbidden"), BINARY, 415, media=None)
        write("write-wrong-media", query("forbidden"), BINARY, 415, media="text/plain")
        require(not (workspace / "forbidden").exists(), "failed writes changed the filesystem")
        write("write-relative", query("nested/folder/bytes.bin"), BINARY, 200, media=OCTETS + "; foo=bar")
        write("write-absolute", query(outside / "new/folder/bytes.bin"), BINARY, 200)
        write("write-empty-body", query("empty.bin"), b"", 200)
        write("write-through-symlink", query("inside-link"), BINARY, 200)
        require((workspace / "inside-link").is_symlink(), "write replaced the symlink")
        for file, data in ((workspace / "nested/folder/bytes.bin", BINARY), (outside / "new/folder/bytes.bin", BINARY),
                           (workspace / "empty.bin", b""), (watched, BINARY)):
            actual = file.read_bytes()
            require(actual == data, f"{file}: unexpected final bytes {actual!r}")
            checks["bytes:" + str(file.relative_to(state))] = actual.hex()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--candidate-config", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    report, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-fs-changes-") as directory:
        root = Path(directory).resolve()
        for label, binary, config in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            daemon = select_daemon(binary, config, root)
            checks = {}
            report[label] = {**daemon.evidence(), "checks": checks}
            try:
                exercise(daemon, root / label, checks)
            except (OSError, RuntimeError, ValueError, http.client.HTTPException) as error:
                failures.append(f"{label}: {error}")
    if not failures:
        left, right = (report[label]["checks"] for label in ("oracle", "candidate"))
        for label in sorted(left.keys() | right.keys()):
            if left.get(label) != right.get(label):
                failures.append(f"{label}: oracle={left.get(label)!r}, candidate={right.get(label)!r}")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 filesystem changes passed {len(left)} paired checks. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
