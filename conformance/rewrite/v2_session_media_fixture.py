#!/usr/bin/env python3
"""Compare session-owned media, ref reads, and portable history with OpenCode 2.4.5."""

import base64
from hashlib import sha256
from pathlib import Path
import sys
from urllib.parse import quote

sys.dont_write_bytecode = True

from released_process_fixture import isolated_environment
from v2_blob_fixture import BLOB, binary_request
from v2_bootstrap_fixture import pair_checks, prepare, request, server
from v2_mcp_fixture import scoped
from v2_session_reads_fixture import BASIC, IMPORT, SESSION, TIMESTAMP
from v2_session_write_fixture import post
from v2_transcript_history_fixture import history


MEDIA = "/api/experimental/media/"
CAPABILITY = {"X-OpenCode-Capabilities": "unknown, Experimental-Media-Uri"}
PNG = Path(__file__).resolve().parents[2] / "android/app/src/androidTest/assets/v2-media-fixture.png"


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, _, nested, _, _, _, project = prepare(state, env)
    (workspace / "opencode.json").write_text('{"experimental":{"media_blob":true}}')
    (nested / "opencode.json").write_text('{"experimental":{"media_blob":false}}')

    png = PNG.read_bytes()
    digest = sha256(png).hexdigest()
    media = MEDIA + digest
    source_id = "ses_media_source"
    source = f"{SESSION}/{source_id}"
    owner = SESSION + "/ses_media_pending"
    attached = {
        "data": base64.b64encode(png).decode(), "mime": "image/png",
        "source": {"type": "inline"}, "name": "fixture.png",
    }
    reference = {
        **{key: value for key, value in attached.items() if key != "data"},
        "uri": "media:" + digest, "bytes": len(png),
    }
    rows = history(workspace, project)
    user = next(row for row in rows if row["type"] == "user")
    user["files"] = [attached]
    assistant = next(row for row in rows if row["type"] == "assistant" and len(row["content"]) > 2)
    tool_item = assistant["content"][2]["state"]["content"][1]
    tool_digest = sha256(b"x").hexdigest()
    info = {
        "id": source_id, "projectID": project, "title": "Media fixture",
        "location": {"directory": str(workspace)}, "cost": 0,
        "tokens": {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}},
        "time": {"created": TIMESTAMP, "updated": TIMESTAMP + 1},
    }
    checks = {}

    def record(label, reply, status, *, wire=True):
        if reply["status"] != status:
            raise ValueError(f"{daemon.source} {label}: expected {status}, got {reply!r}")
        checks[label] = reply if wire else status
        return reply.get("body", {}).get("data")

    def check(label, actual, expected):
        if actual != expected:
            raise ValueError(f"{daemon.source} {label}: expected {expected!r}, got {actual!r}")
        checks[label] = actual

    def read(label, route=media, status=200, **headers):
        reply = binary_request(port, "GET", route, headers=headers)
        record(label, reply, status)
        if status in (200, 304):
            check(label + " bytes", reply["sha256"], route.removeprefix(MEDIA) if status == 200 else sha256(b"").hexdigest())
        return reply

    with server(daemon, state, workspace, env) as (port, _, _):
        record("invalid hash", request(port, MEDIA + "invalid", BASIC), 400)
        record("uppercase hash", request(port, MEDIA + digest.upper(), BASIC), 400)
        record("protected", request(port, media), 401)
        record("standalone upload", binary_request(port, "POST", BLOB + "?name=fixture", png,
                                                   {"Content-Type": "image/png"}), 200, wire=False)
        read("standalone upload is private to blob API", status=404)
        record("import", post(port, IMPORT, {"info": info, "messages": [user, assistant]}), 200, wire=False)
        page = record("reference page", request(port, scoped(source + "/message", nested), BASIC, CAPABILITY),
                      200, wire=False)
        check("reference file", next(row for row in page if row["type"] == "user")["files"], [reference])
        tool = next(row for row in page if row["type"] == "assistant")["content"][2]["state"]["content"][1]
        check("reference tool file", tool, {**tool_item, "uri": "media:" + tool_digest})
        binary = read("binary tool media", MEDIA + tool_digest)
        check("tool media MIME", binary["headers"]["Content-Type"], "application/octet-stream")
        inline = record("default history", request(port, source + "/message", BASIC), 200, wire=False)
        check("inline file", next(row for row in inline if row["type"] == "user")["files"], [attached])
        check("inline tool file", next(row for row in inline if row["type"] == "assistant")
              ["content"][2]["state"]["content"][1], tool_item)
        export = record("portable export", request(port, f"/api/experimental/session/{source_id}/export",
                                                   BASIC, CAPABILITY), 200, wire=False)
        check("export bytes", export["messages"][0]["files"], [attached])
        single = record("single message", request(port, source + "/message/" + quote(user["id"], safe=""),
                                                   BASIC, CAPABILITY), 200, wire=False)
        check("single ref", single["files"], [reference])

        data = read("image response")
        check("image MIME", data["headers"]["Content-Type"], "image/png")
        read("weak etag", status=304, **{"If-None-Match": f'"other", w/"{digest}"'})
        read("wildcard etag", status=304, **{"If-None-Match": "*"})
        read("range ignored", Range="bytes=0-10")

        record("create pending owner", post(port, SESSION,
               {"id": "ses_media_pending", "title": "Pending media", "location": {"directory": str(workspace)}}),
               200, wire=False)
        admission = record("reattach", post(port, owner + "/prompt", {"id": "msg_media_reuse",
                           "text": "Keep pending", "resume": False,
                           "files": [{"uri": "media:" + digest, "name": "reused.png"}]}), 200, wire=False)
        check("inline receipt", admission["payload"]["files"], [{**attached, "name": "reused.png"}])
        pending = record("inbox references", request(port, owner + "/inbox", BASIC, CAPABILITY), 200, wire=False)
        check("inbox ref", pending[0]["payload"]["files"], [{**reference, "name": "reused.png"}])
        record("delete first owner", request(port, source, BASIC, method="DELETE"), 204)
        read("pending owner keeps image readable")
    with server(daemon, state, workspace, env) as (port, _, _):
        read("survives restart")
        record("cancel pending owner", request(port, owner + "/inbox/msg_media_reuse", BASIC, method="DELETE"), 204)
        read("last owner gone", status=404, **{"If-None-Match": "*"})
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 session media", __doc__)
