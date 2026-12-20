"""Verify configured skill source discovery and cache updates on localhost."""

from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import threading
import time

from v2_bootstrap_fixture import request
from v2_mcp_fixture import scoped
from v2_session_reads_fixture import BASIC, difference, response
from v2_session_write_fixture import post
from v2_skill_prompt_fixture import normalize_prompt_receipt, skill_prompt_text


@contextmanager
def serve_handler(handler):
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as listener:
        worker = threading.Thread(target=listener.serve_forever)
        worker.start()
        try:
            yield f"http://127.0.0.1:{listener.server_port}"
        finally:
            listener.shutdown()
            worker.join()


@contextmanager
def skill_mirror(target):
    class Redirect(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_GET(self):
            self.send_response(302)
            self.send_header("Location", target + self.path.removeprefix("/mirror"))
            self.send_header("Content-Length", "0")
            self.end_headers()

    with serve_handler(Redirect) as address:
        yield address + "/mirror"


@contextmanager
def skill_source():
    settings = {"version": "v1", "failing": False,
                "index_started": threading.Event(), "release_index": threading.Event()}
    requests = Counter()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_GET(self):
            requests[self.path] += 1
            if self.path == "/skills/index.json":
                settings["index_started"].set()
                settings["release_index"].wait(timeout=12)
            version = settings["version"]
            documents = {
                "/skills/index.json": ("application/json", json.dumps({"skills": [
                    {"name": "remote", "version": version, "files": ["SKILL.md", "notes.md"]},
                    {"name": "loose", "files": ["loose.md"]},
                ]})),
                "/skills/remote/SKILL.md": ("text/markdown", f"---\nname: Remote\n---\nManifest {version}\n"),
                "/skills/remote/notes.md": ("text/markdown", f"Notes {version}\n"),
                "/skills/loose/loose.md": ("text/markdown", "Standalone remote\n"),
            }
            if self.path not in documents:
                self.send_error(404)
                return
            if self.path.endswith("/notes.md") and settings["failing"]:
                self.send_error(503)
                return
            media_type, document = documents[self.path]
            body = document.encode()
            self.send_response(200)
            self.send_header("Content-Type", media_type)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    with serve_handler(Handler) as address:
        try:
            yield address + "/skills", settings, requests
        finally:
            settings["release_index"].set()


def check_remote_skills(port, directory, cache_home, check):
    listed = scoped("/api/skill", directory)
    debug = scoped("/api/debug/location", directory)
    files = "/api/experimental/skill/remote/file/"

    def assert_value(label, path, expected, actual):
        check("remote-skill-" + label, path, response(expected), actual=response(actual))

    def evict(phase):
        check("remote-skill-evict-" + phase, debug, {"status": 204, "media_type": None},
              actual=request(port, debug, BASIC, method="DELETE"))

    with skill_source() as (target, settings, requests), skill_mirror(target) as source:
        digest = hashlib.sha1((source + "/").encode(), usedforsecurity=False).hexdigest()
        cache = Path(cache_home) / "opencode" / "skills" / digest
        (directory / "opencode.json").write_text(json.dumps({"skills": [source]}))
        config_directory = directory.parent / "config while skill loads"
        config_directory.mkdir()
        document = config_directory / "opencode.json"
        document.write_text('{"username":"Before remote request"}')
        config_endpoint = scoped("/api/config", config_directory)
        request(port, config_endpoint, BASIC)

        session = "ses_cold_remote_skill"
        created = post(port, "/api/session", {"id": session, "location": {"directory": str(directory)}})
        assert_value("create-prompt-session", "/api/session", session, created.get("body", {}).get("data", {}).get("id"))
        prompt = f"/api/session/{session}/prompt"
        text = "Apply the remote skill"
        with ThreadPoolExecutor(max_workers=2) as pool:
            prompts = {}
            for ident in ("msg_cold_http_skill_a", "msg_cold_http_skill_b"):
                prompts[ident] = pool.submit(post, port, prompt, {
                    "id": ident, "text": text, "resume": False, "skills": [{"id": "remote"}],
                })
            try:
                started = settings["index_started"].wait(timeout=8)
                assert_value("index-requested", source, True, started)
                document.write_text('{"username":"While the index is pending"}')
                deadline = time.monotonic() + 6
                username = None
                while started and time.monotonic() < deadline:
                    reply = request(port, config_endpoint, BASIC)
                    username = next((entry["info"].get("username") for entry in reply["body"]
                                     if entry.get("path") == str(document)), None)
                    if username == "While the index is pending":
                        break
                    time.sleep(0.08)
                assert_value("unrelated-config-refresh", config_endpoint, "While the index is pending", username)
                assert_value("prompts-wait-for-source", prompt, True, all(not future.done() for future in prompts.values()))
            finally:
                settings["release_index"].set()
            folder = cache / "remote"
            attached = {"id": "remote", "name": "Remote", "text": skill_prompt_text(
                "Remote", "Manifest v1", folder, [folder / ".opencode-version", folder / "notes.md"],
            )}
            for ident, future in prompts.items():
                check("remote-skill-" + ident, prompt, response({"data": {
                    "id": ident, "sessionID": session, "type": "user", "delivery": "steer",
                    "payload": {"text": text, "skills": [attached]},
                }}), actual=normalize_prompt_receipt(future.result(timeout=8)))

        def catalog(phase, version):
            expected = response({"location": {"directory": str(directory)}, "data": [
                {"id": "remote", "name": "Remote", "path": str(cache / "remote/SKILL.md"),
                 "content": f"Manifest {version}\n"},
                {"id": "loose", "name": "loose", "path": str(cache / "loose/loose.md"),
                 "content": "Standalone remote\n"},
            ]})
            deadline = time.monotonic() + 10
            while True:
                actual = request(port, listed, BASIC)
                if actual["status"] == 200:
                    body = actual["body"]
                    actual["body"] = {**body, "data": [
                        row for row in body["data"] if not row["path"].startswith("skill://")
                    ]}
                if difference(actual, expected) is None or time.monotonic() >= deadline:
                    check("remote-skill-" + phase, listed, expected, actual=actual)
                    return
                time.sleep(0.08)

        def cached(phase, version):
            expected = {
                "remote/SKILL.md": f"---\nname: Remote\n---\nManifest {version}\n",
                "remote/notes.md": f"Notes {version}\n",
                "remote/.opencode-version": version,
                "loose/loose.md": "Standalone remote\n",
            }
            actual = {str(path.relative_to(cache)): path.read_text()
                      for path in cache.rglob("*") if path.is_file()}
            assert_value("cache-" + phase, str(cache), expected, actual)

        catalog("initial", "v1")
        cached("initial", "v1")
        check("remote-skill-manifest", scoped(files + "SKILL.md", directory), {
            "status": 200, "media_type": "application/octet-stream", "body": "Manifest v1\n",
        })
        check("remote-skill-auxiliary-file", scoped(files + "notes.md", directory), response({
            "_tag": "FileNotFoundError", "path": "notes.md", "message": "File not found: notes.md",
        }, 404))

        settings.update(version="v2", failing=True)
        evict("failed-write")
        catalog("failed-write-preserves-old", "v1")
        cached("failed-write", "v1")
        assert_value("failed-write-attempts", source, 4, requests["/skills/remote/notes.md"])

        settings.update(failing=False)
        evict("retry")
        catalog("retry-installs-new", "v2")
        cached("retry", "v2")
        evict("reuse")
        catalog("reuses-unchanged", "v2")
        assert_value("fetch-counts", source, {
            "/skills/index.json": 4,
            "/skills/remote/SKILL.md": 3,
            "/skills/remote/notes.md": 5,
            "/skills/loose/loose.md": 1,
        }, dict(requests))
