#!/usr/bin/env python3
"""Pair the V2 binary blob store against stock OpenCode."""

import base64
import hashlib
import http.client
import json
import re
import socket
import sys
from pathlib import Path
from urllib.parse import urlencode

sys.dont_write_bytecode = True

from capture import normalize, probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, pair_checks, prepare, server


BLOB = "/api/experimental/blob"
PNG = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aW4cAAAAASUVORK5CYII=")
MP4 = bytes.fromhex("000000146674797069736f6d0000000069736f6d")
UNSAFE = b"<script>document.documentElement.textContent = 'fixture'</script>"
LARGE = bytes(range(256)) * 8192
UNKNOWN = "blob_" + "0" * 26
HEADERS = (
    "Content-Type", "Content-Disposition", "Content-Security-Policy", "Referrer-Policy",
    "X-Content-Type-Options", "Cache-Control", "ETag", "Accept-Ranges", "Content-Range",
)
TOKEN = base64.b64encode(f"opencode:{PASSWORD}".encode()).decode()


def binary_request(port, method, route, body=None, headers=None):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=12)
    try:
        conn.request(method, route, body, {"Authorization": "Basic " + TOKEN, **(headers or {})})
        response = conn.getresponse()
        result = {"status": response.status}
        if response.headers.get_content_type() == "application/json":
            result["body"] = json.loads(response.read())
        else:
            data = response.read()
            result["headers"] = {name: response.headers[name] for name in HEADERS if name in response.headers}
            result["bytes"] = len(data)
            result["sha256"] = hashlib.sha256(data).hexdigest()
            if "Content-Length" in response.headers and response.status in (200, 206):
                result["length"] = int(response.headers["Content-Length"])
        return result
    finally:
        conn.close()


def abort_upload(port):
    with socket.create_connection(("127.0.0.1", port), timeout=4) as upload:
        upload.sendall(
            (f"POST {BLOB}?name=interrupted HTTP/1.1\r\nHost: localhost\r\nAuthorization: Basic {TOKEN}\r\n"
             "Connection: close\r\nContent-Length: 65536\r\nContent-Type: application/octet-stream\r\n\r\n").encode()
            + b"incomplete data"
        )
        upload.shutdown(socket.SHUT_WR)
        # Stock may close the socket outright. Only the persisted state matters here.
        try:
            while upload.recv(4096):
                pass
        except (ConnectionResetError, TimeoutError):
            pass


def normalized_cursor(raw, names, rows):
    cursor = json.loads(base64.urlsafe_b64decode(raw + "=" * (-len(raw) % 4)))
    require(cursor.get("id") in rows and cursor.get("direction") in ("previous", "next"), f"invalid blob cursor: {cursor!r}")
    require(cursor.get("time") == rows[cursor["id"]]["time"]["created"], "blob cursor changed its creation timestamp")
    cursor["time"] = "<timestamp>"
    return normalize(cursor, names)


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    reports, names, rows, wire_details = {}, {}, {}, {}
    root = Path(env["XDG_DATA_HOME"]) / ("opencode" if daemon.source == "pinned-release" else "opcode42") / "blobs"

    def checked(label, response, status):
        require(response["status"] == status, f"{daemon.source} {label}: expected {status}, got {response!r}")
        reports[label] = normalize(response, names)
        return response.get("body")

    def api(label, method, path, status=200, body=None, auth=True):
        return checked(label, probe(port, method, path, "opencode" if auth else None, body, password=PASSWORD), status)

    def attach(label, data, mime=None, **query):
        response = binary_request(port, "POST", BLOB + "?" + urlencode(query), data,
                                  {"Content-Type": mime} if mime else {})
        require(response["status"] == 200, f"{label} upload failed: {response!r}")
        row = response["body"]["data"]
        stored = row["id"]
        require(re.fullmatch(r"blob_[0-9a-f]{12}[0-9A-Za-z]{14}", stored) and stored not in rows, "invalid stored blob ID")
        require(row["bytes"] == len(data), f"partial stored blob {row!r}")
        require(row["time"]["created"] == row["time"]["updated"], "new blob has different timestamps")
        rows[stored] = row
        names[stored] = "<" + label + ">"
        checked(label, response, 200)
        return stored

    def page(label, expected, **query):
        result = probe(port, "GET", BLOB + "?" + urlencode(query), "opencode", password=PASSWORD)
        require(result["status"] == 200, f"{label} list failed: {result!r}")
        body = result["body"]
        require([row["id"] for row in body["data"]] == expected, f"{label}: {body['data']!r}")
        require(set(body["cursor"]) == {"previous", "next"}, f"{label}: incomplete cursor")
        for direction, cursor in body["cursor"].items():
            require(bool(cursor) == bool(expected), f"{label}: invalid {direction} cursor {cursor!r}")
        reports[label] = {
            **result,
            "body": {"data": normalize(body["data"], names),
                     "cursor": {k: normalized_cursor(v, names, rows) if v else None for k, v in body["cursor"].items()}},
        }
        return body["cursor"]

    def read(label, item, status=200, wanted=b"", **headers):
        route = f"{BLOB}/{item}/content"
        response = binary_request(port, "GET", route, headers=headers)
        if status == 304:
            # Go's net/http removes Content-Type on a bodyless 304.
            actual = response["headers"].pop("Content-Type", None)
            require(actual in (None, rows[item]["mime"]), f"{label}: unexpected content type {actual!r}")
            wire_details[label] = {"Content-Type": actual}
        checked(label, response, status)
        if status in (200, 206, 304, 416):
            require(response["sha256"] == hashlib.sha256(wanted).hexdigest(), f"{label}: wrong content {response!r}")

    with server(daemon, state, workspace, env) as (port, _, _):
        page("empty", [])
        api("authentication", "GET", BLOB, 401, auth=False)
        api("invalid ID", "GET", BLOB + "/bad", 400)
        api("unknown blob", "GET", BLOB + "/" + UNKNOWN, 404)
        api("unknown delete", "DELETE", BLOB + "/" + UNKNOWN, 404)
        api("invalid cursor", "GET", BLOB + "?cursor=invalid", 400)
        api("invalid limit", "GET", BLOB + "?limit=0", 400)
        api("invalid session filter", "GET", BLOB + "?sessionID=anything", 400)
        api("repeated filter", "GET", BLOB + "?mime=a&mime=b", 400)
        api("unknown session label", "POST", BLOB + "?sessionID=ses_missing", 404)
        session = probe(port, "POST", "/api/session", "opencode", {"title": "fixture"}, password=PASSWORD)
        require(session["status"] == 200, f"session fixture failed: {session!r}")
        sid = session["body"]["data"]["id"]
        names[sid] = "<session>"

        video = attach("video", MP4, "application/octet-stream", name="clip.mp4", sessionID=sid)
        duplicate = attach("duplicate", MP4, "text/plain", name="copy.mp4")
        image = attach("image", PNG, "text/plain", name="dot.png")
        document = attach("document", UNSAFE, "text/html", name="")
        odd = attach("odd", b"metadata fixture", "text/x-%*")
        bare = attach("bare", b"unknown format")
        large = attach("large", LARGE, "application/octet-stream")
        empty = attach("empty body", b"")
        require(rows[video]["mime"] == "video/mp4" and rows[image]["mime"] == "image/png", "byte MIME did not win")
        file = root / hashlib.sha256(MP4).hexdigest()
        require(file.is_file() and file.read_bytes() == MP4, "hash-addressed video content is missing")
        report_files = sorted(name.name for name in root.iterdir())
        require(len(report_files) == 7, f"identical bytes did not share a file: {report_files!r}")
        reports["content-addressed"] = report_files

        page("all newest first", [empty, large, bare, odd, document, image, duplicate, video])
        page("labelled video", [video], sessionID=sid)
        page("literal MIME", [odd], mime="text/x-%*")
        page("case sensitive MIME", [], mime="Video/")
        page("wildcards are literals", [], mime="%*")
        top = page("video first", [duplicate], mime="video/", limit=1)
        second = page("filter in cursor", [video], cursor=top["next"], mime="image/", sessionID=sid, limit=1)
        page("previous page", [duplicate], cursor=second["previous"])
        page("after last", [], cursor=second["next"])
        page("empty scope filter", [empty, large, bare, odd, document, image, duplicate, video], mime="")
        api("video info", "GET", f"{BLOB}/{video}")
        read("full", video, wanted=MP4)
        read("middle range", video, 206, MP4[2:6], Range="bytes=2-5")
        read("suffix", video, 206, MP4[-3:], Range="bytes=-3")
        read("open ended", video, 206, MP4[17:], Range="bytes=17-")
        read("clamped end", video, 206, MP4[-2:], Range="Bytes=18-999")
        read("unsatisfiable start", video, 416, Range="bytes=20-")
        read("zero suffix", video, 416, Range="bytes=-0")
        read("unordered range", video, 416, Range="bytes=5-2")
        read("multiple ranges ignored", video, wanted=MP4, Range="bytes=0-1,4-6")
        read("unknown unit ignored", video, wanted=MP4, Range="units=2-5")
        read("matching if-range", video, 206, MP4[2:6], Range="bytes=2-5", **{"If-Range": f'"{video}"'})
        read("weak if-range", video, wanted=MP4, Range="bytes=2-5", **{"If-Range": f'W/"{video}"'})
        read("weak if-none-match", video, 304, **{"If-None-Match": f'"unrelated", W/"{video}"'})
        read("wildcard if-none-match", video, 304, **{"If-None-Match": "*"})
        read("empty content", empty)
        read("empty range", empty, 416, Range="bytes=0-")
        read("safe download MIME", document, wanted=UNSAFE)
        require(reports["safe download MIME"]["headers"]["Content-Type"] == "text/plain; charset=utf-8",
                "server rendered uploaded HTML")
        read("large bytes", large, wanted=LARGE)

        updated = api("patch metadata and empty name", "PATCH", f"{BLOB}/{video}",
                      body={"name": "", "metadata": {"ok": True, "detail": [1, {"flag": None}], "text": "Δ"}})["data"]
        require(updated["time"]["created"] == rows[video]["time"]["created"], "patch changed creation time")
        require(updated["time"]["updated"] >= rows[video]["time"]["updated"], "patch moved update time backwards")
        rows[video] = updated
        api("patch replaces metadata", "PATCH", f"{BLOB}/{video}", body={"metadata": {"new": ""}})
        api("empty patch", "PATCH", f"{BLOB}/{video}", body={})
        api("null name leaves value intact", "PATCH", f"{BLOB}/{video}", body={"name": None})
        api("null metadata leaves value intact", "PATCH", f"{BLOB}/{video}", body={"metadata": None})
        api("metadata must be an object", "PATCH", f"{BLOB}/{video}", 400, body={"metadata": [1]})
        api("oversized metadata", "PATCH", f"{BLOB}/{video}", 400, body={"metadata": {"note": "x" * 102400}})
        api("patch missing", "PATCH", f"{BLOB}/{UNKNOWN}", 404, body={"name": "missing"})
        api("delete labelled session", "DELETE", f"/api/session/{sid}", 204)
        page("label survives session deletion", [video], sessionID=sid)
        abort_upload(port)
        until(lambda: not any(path.name.endswith(".part") for path in root.iterdir()), "incomplete upload cleanup")
        page("interrupted body leaves no record", [empty, large, bare, odd, document, image, duplicate, video])

    with server(daemon, state, workspace, env) as (port, _, _):
        api("read metadata after restart", "GET", f"{BLOB}/{video}")
        read("read content after restart", video, wanted=MP4)
        api("delete first shared reference", "DELETE", f"{BLOB}/{video}", 204)
        require(file.is_file(), "one deletion removed bytes still in use")
        read("second reference still works", duplicate, wanted=MP4)
        api("delete last reference", "DELETE", f"{BLOB}/{duplicate}", 204)
        require(not file.exists(), "last deletion left an unreferenced file")
        read("deleted content", video, 404)
        for name, stored in (("image", image), ("document", document), ("literal MIME", odd),
                             ("unknown MIME", bare), ("large", large), ("empty", empty)):
            api("delete " + name, "DELETE", f"{BLOB}/{stored}", 204)
        page("empty after cleanup", [])
        require(list(root.iterdir()) == [], f"unexpected files after cleanup: {list(root.iterdir())!r}")
        reports["all blob bytes removed"] = []
        root.rmdir()
        root.write_bytes(b"block the storage directory")
        try:
            response = binary_request(port, "POST", BLOB, b"failed upload")
            body = response["body"]
            require(response["status"] == 503 and body["_tag"] == "ServiceUnavailableError" and body["service"] == "blob",
                    f"{daemon.source}: wrong storage failure {response!r}")
            require(body["message"].startswith("Could not store blob"), f"unexpected storage failure {body!r}")
            reports["storage unavailable"] = {**response, "body": {"_tag": body["_tag"], "service": body["service"]}}
        finally:
            root.unlink()
        page("failed storage leaves no record", [])
    return {**daemon.evidence(), "checks": reports, "wire_details": wire_details}


if __name__ == "__main__":
    pair_checks(exercise, "V2 blobs", __doc__)
