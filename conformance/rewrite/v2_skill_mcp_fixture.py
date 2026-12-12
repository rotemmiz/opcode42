"""Verify the negotiated V2 skill catalog and file reads on a local MCP connection."""

from contextlib import closing
import hashlib
import http.client
import json
from pathlib import Path
import sys
import time
from urllib.parse import quote

from v2_bootstrap_fixture import HOST, request
from v2_mcp_fixture import scoped
from v2_session_reads_fixture import BASIC, difference, response


FIXTURE = Path(__file__).resolve().parent / "fixtures" / "mcp-skills.py"
EXTENSION = "io.modelcontextprotocol/skills"


def check_mcp_skills(port, directory, check):
    behavior, trace = directory / "skill-behavior.json", directory / "skill-requests.jsonl"
    behavior.write_text("{}")
    settings = {
        "experimental": {"mcp_skills": True},
        "mcp": {"servers": {"team": {"type": "local", "protocol": "legacy",
                                   "command": [sys.executable, str(FIXTURE), str(behavior), str(trace)]}}},
    }
    config = directory / "opencode.json"
    config.write_text(json.dumps(settings))
    listed = scoped("/api/skill", directory)

    def skill(ident, content=""):
        return {"id": ident, "name": ident, "description": "Preview deployment",
                "path": f"skill://{ident}/SKILL.md", "content": content}

    def catalog(label, rows):
        expected = response({"location": {"directory": str(directory)}, "data": rows})
        deadline = time.monotonic() + 8
        while True:
            actual = request(port, listed, BASIC)
            if actual["status"] == 200:
                body = actual["body"]
                actual["body"] = {**body, "data": [row for row in body["data"] if row["id"].startswith("team:")]}
            if difference(actual, expected) is None or time.monotonic() >= deadline:
                check("mcp-skill-" + label, listed, expected, actual=actual)
                return
            time.sleep(0.08)

    def file(name, ident="team:deploy"):
        return scoped(f"/api/experimental/skill/{quote(ident, safe='')}/file/{name}", directory)

    def octets(text):
        return {"status": 200, "media_type": "application/octet-stream", "body": text}

    def calls(method):
        return [row for line in trace.read_text().splitlines() if (row := json.loads(line))["method"] == method]

    def observed(label, path, expected, actual):
        check("mcp-skill-" + label, path, response(expected), actual=response(actual))

    check("mcp-skill-cold", listed, response({"location": {"directory": str(directory)}, "data": []}))
    catalog("metadata", [skill("team:deploy")])
    extensions = calls("initialize")[0]["params"]["capabilities"]["extensions"]
    observed("negotiated-extension", str(trace), {}, extensions.get(EXTENSION))
    observed("lazy-files", str(trace), [], calls("resources/read"))
    check("mcp-skill-manifest", file("SKILL.md"), octets("# Deploy\n"))
    catalog("manifest-remembered", [skill("team:deploy", "# Deploy\n")])

    notes = b"Deployment notes\n"
    expected_digest = "sha256:" + hashlib.sha256(notes).hexdigest()
    changed_digest = "sha256:" + hashlib.sha256(notes[:-1] + b"!").hexdigest()
    uri = "skill://fixture/deploy/notes.txt"
    for mode, detail in (
        ("digest", f"{uri} has digest {changed_digest}; the skill entry lists {expected_digest}"),
        ("size", f"{uri} is 18 bytes; the skill entry lists 17"),
        ("unavailable", "Fixture resource unavailable"),
    ):
        behavior.write_text(json.dumps({"notes.txt": mode}))
        check("mcp-skill-" + mode, file("notes.txt"), response({
            "_tag": "SkillLoadError", "skill": "team:deploy",
            "message": f"Failed to load notes.txt of skill team:deploy: {detail}",
        }, 502))
    behavior.write_text("{}")
    check("mcp-skill-notes-retry", file("notes.txt"), octets(notes.decode()))
    before = len(calls("resources/read"))
    behavior.write_text(json.dumps({"notes.txt": "unavailable", "SKILL.md": "unavailable"}))
    check("mcp-skill-cached-notes", file("notes.txt"), octets(notes.decode()))
    check("mcp-skill-cached-manifest", file("SKILL.md"), octets("# Deploy\n"))
    observed("no-repeat-reads", str(trace), before, len(calls("resources/read")))
    check("mcp-skill-unlisted-file", file("missing"), response({
        "_tag": "FileNotFoundError", "path": "missing", "message": "File not found: missing",
    }, 404))
    with closing(http.client.HTTPConnection(HOST, port, timeout=5)) as connection:
        connection.request("GET", file("sample.bin"), headers={"Authorization": BASIC})
        reply = connection.getresponse()
        check("mcp-skill-binary", file("sample.bin"), octets("00ff10"), actual={
            "status": reply.status, "media_type": reply.headers.get_content_type(), "body": reply.read().hex(),
        })

    behavior.write_text(json.dumps({"catalog": "duplicates", "publish": 1}))
    catalog("resource-list-change", [skill("team:billing.deploy"), skill("team:support.deploy")])
    check("mcp-skill-duplicate-manifest", file("SKILL.md", "team:support.deploy"), octets("# Deploy\n"))

    debug = scoped("/api/debug/location", directory)
    check("mcp-skill-evict", debug, {"status": 204, "media_type": None},
          actual=request(port, debug, BASIC, method="DELETE"))
    behavior.write_text("{}")
    settings["experimental"]["mcp_skills"] = False
    config.write_text(json.dumps(settings))
    status = scoped("/api/mcp", directory)
    deadline = time.monotonic() + 8
    while True:
        rows = request(port, status, BASIC)["body"]["data"]
        connected = any(row["name"] == "team" and row["status"]["status"] == "connected" for row in rows)
        if connected and len(calls("initialize")) >= 2 or time.monotonic() >= deadline:
            break
        time.sleep(0.08)
    observed("disabled-connected", status, True, connected)
    latest = calls("initialize")[-1]["params"]["capabilities"].get("extensions", {})
    observed("disabled-extension", str(trace), False, EXTENSION in latest)
    catalog("disabled-catalog", [])
