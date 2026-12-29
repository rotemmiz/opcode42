#!/usr/bin/env python3
"""Pair V2 artifact publishing, project scoping, and sandboxed views with stock."""

import http.client
from http.server import BaseHTTPRequestHandler
from hashlib import sha256
import json
import re
import sys
import time
from urllib.parse import urlsplit

sys.dont_write_bytecode = True

from capture import normalize, probe
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, git, initialize_repository, loopback_http, pair_checks, prepare, server
from v2_mcp_fixture import scoped
from v2_session_reads_fixture import BASIC, SESSION

ARTIFACTS = "/api/experimental/artifacts"
FILES = {"index.html": "<h1>Original λ</h1><script src='./assets/app.js'></script>",
         "assets/app.js": "window.VERSION = 1", "assets/data.json": '{"revision":1}'}
VIEW_HEADERS = ("Location", "Content-Type", "Content-Security-Policy", "X-Content-Type-Options",
                "Access-Control-Allow-Origin", "Cache-Control")


def view(port, route):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
    try:
        conn.request("GET", route, headers={"Authorization": BASIC, "Sec-Fetch-Site": "cross-site",
                                            "Sec-Fetch-Mode": "cors", "Origin": "null"})
        response = conn.getresponse()
        return {"status": response.status, "body": response.read().decode(),
                "headers": {name: response.getheader(name) for name in VIEW_HEADERS if response.getheader(name)}}
    finally:
        conn.close()


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, _, nested, _, disabled, *_ = prepare(state, env)
    other = state / "other project"
    initialize_repository(other, env)
    git(other, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", "Second artifact project")
    for directory in (workspace, other):
        (directory / "opencode.json").write_text('{"experimental":{"artifacts":true}}')

    checks = {}
    names = {str(workspace): "<workspace>", str(other): "<other>", str(disabled): "<disabled>",
             str(state / "missing"): "<missing>"}

    def call(label, method, route, status=200, body=None, *, auth=USER, save=True):
        reply = probe(port, method, route, auth, body, password=PASSWORD)
        if reply["status"] != status:
            raise ValueError(f"{daemon.source} {label}: expected {status}, got {reply!r}")
        if save:
            checks[label] = normalize(reply, names)
        return (reply.get("body") or {}).get("data")

    def check(label, actual, expected):
        if actual != expected:
            raise ValueError(f"{daemon.source} {label}: expected {expected!r}, got {actual!r}")
        checks[label] = normalize(actual, names)

    def create(label, payload, directory=None):
        route = ARTIFACTS if directory is None else scoped(ARTIFACTS, directory)
        row = call(label, "POST", route, body=payload, save=False)
        identifier = row["id"]
        if not re.fullmatch(r"art_[0-9a-f]{12}[0-9A-Za-z]{14}", identifier):
            raise ValueError(f"Unexpected artifact identifier {identifier!r}")
        names[identifier] = f"<{label}>"
        checks[label] = normalize(row, names)
        return row

    sid = "ses_artifact_fixture"
    with server(daemon, state, workspace, env) as (port, _, _):
        call("authentication", "GET", ARTIFACTS, 401, auth=None)
        call("disabled", "GET", scoped(ARTIFACTS, disabled), 403)
        call("missing location", "GET", scoped(ARTIFACTS, state / "missing"), 404)
        call("providers", "GET", ARTIFACTS + "/providers")
        call("empty", "GET", ARTIFACTS)
        call("invalid ID", "GET", ARTIFACTS + "/invalid", 400)
        call("invalid query", "GET", ARTIFACTS + "?sessionID=invalid", 400)
        call("invalid body", "POST", ARTIFACTS, 400, {"title": "Unsupported", "files": {"main": True}})
        for label, override in (
            ("empty title", {"title": "  "}),
            ("empty files", {"files": {}}),
            ("relative paths", {"files": {"../outside": "blocked"}}),
            ("missing entry", {"entry": "absent.html"}),
            ("ambiguous entry", {"files": {"a": "", "b": ""}}),
            ("missing provider", {"provider": "unknown"}),
            ("missing session", {"sessionID": "ses_artifact_missing"}),
        ):
            code = 404 if label in ("missing provider", "missing session") else 400
            call(label, "POST", ARTIFACTS, code, {"title": "Fixture", "files": FILES, **override})

        call("create owner", "POST", SESSION, body={"id": sid, "location": {"directory": str(nested)}}, save=False)
        original = create("session artifact", {"title": "  Wait stats  ", "sessionID": sid, "files": FILES})
        key = ARTIFACTS + "/" + original["id"]
        check("fallback preview URL", original["url"], key + "/view/")
        check("trimmed title", original["title"], "Wait stats")
        call("stored location", "GET", key)
        call("per-session listing", "GET", ARTIFACTS + "?sessionID=" + sid)
        call("unrelated project list", "GET", scoped(ARTIFACTS, other))
        call("unrelated project read", "GET", scoped(key, other), 404)
        call("unrelated project update", "PATCH", scoped(key, other), 404, {"files": FILES})
        call("unrelated project delete", "DELETE", scoped(key, other), 404)
        redirect = view(port, key + "/view?fixture=1")
        check("redirect", redirect, {"status": 308, "body": "", "headers": {"Location": key + "/view/?fixture=1"}})
        for label, filename, mime in (("html", "index.html", "text/html"), ("script", "assets/app.js", ""),
                                      ("json", "assets/data.json", "application/json")):
            reply = view(port, key + "/view/" + ("" if label == "html" else filename))
            check(label + " body and status", (reply["body"], reply["status"]), (FILES[filename], 200))
            if mime and not reply["headers"]["Content-Type"].startswith(mime):
                raise ValueError(f"Unexpected preview MIME: {reply!r}")
            check(label + " CSP", reply["headers"]["Content-Security-Policy"], "sandbox allow-scripts")
            checks[label + " headers"] = reply["headers"]
        call("missing asset", "GET", key + "/view/absent.css", 404)

        changed = call("replace", "PATCH", key, body={"files": {"index.md": "# Latest", "./assets/tool.js": "export {}"}})
        check("updated artifact URL", changed["url"], original["url"])
        check("updated artifact ID", changed["id"], original["id"])
        check("preserved creation time", changed["time"]["created"] == original["time"]["created"], True)
        call("replaced asset removed", "GET", key + "/view/assets/app.js", 404)
        standalone = create("standalone", {"title": "Standalone", "entry": "plain.txt",
                                           "files": {"./plain.txt": "earlier", "/plain.txt": "\ufeffnewer"}}, workspace)
        check("normalized path and preview bytes", view(port, standalone["url"])["body"], "\ufeffnewer")
        standalone_body = call("decoded standalone text", "GET", ARTIFACTS + "/" + standalone["id"])
        check("BOM removed from UTF-8 text", standalone_body["files"], {"plain.txt": "newer"})
        call("remove owner", "DELETE", SESSION + "/" + sid, 204)
        call("artifact retained after session removal", "GET", key)
        call("removed session filter", "GET", ARTIFACTS + "?sessionID=" + sid, 404)

    with server(daemon, state, workspace, env) as (port, _, _):
        call("read after restart", "GET", key)
        check("preview after restart", view(port, key + "/view/")["body"], "# Latest")
        call("delete", "DELETE", key, 204)
        call("deleted artifact", "GET", key, 404)
        call("removed asset", "GET", key + "/view/", 404)
        call("delete standalone", "DELETE", ARTIFACTS + "/" + standalone["id"], 204)
        call("empty after delete", "GET", ARTIFACTS)
    checks.update(console_artifacts(daemon, state / "console"))
    checks.update(plugin_artifacts(daemon, state / "plugin"))
    return {**daemon.evidence(), "checks": checks}


def console_artifacts(daemon, state):
    env = isolated_environment(state)
    env.update(HTTP_PROXY="http://127.0.0.1:1", HTTPS_PROXY="http://127.0.0.1:1", NO_PROXY="127.0.0.1")
    workspace, *_ = prepare(state, env)
    (workspace / "opencode.json").write_text('{"experimental":{"artifacts":true}}')
    checks, requests, authorized = {}, [], []
    objects, publications = {}, {}
    shared = {"conflict": False}
    api = "/console/api/artifacts"

    class Console(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def reply(self, status, value):
            binary = isinstance(value, bytes)
            body = value if binary else json.dumps(value).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/octet-stream" if binary else "application/json")
            self.send_header("Content-Length", str(len(body)))
            if self.path == "/console/api/v2/config":
                self.send_header("X-Opencode-Artifacts", "1")
            self.end_headers()
            self.wfile.write(body)

        def allow(self):
            headers = (self.headers.get("Authorization"), self.headers.get("X-Org-Id"))
            if headers != ("Bearer artifact-fixture", "artifact-workspace"):
                self.reply(403, {"message": "Wrong fixture credential"})
                return False
            authorized.append(headers)
            return True

        def do_GET(self):
            if self.path == "/console/api/v2/config":
                if self.allow():
                    self.reply(200, {})
                return
            if not self.path.startswith(api + "/"):
                self.reply(404, {})
                return
            if not self.allow():
                return
            parsed = urlsplit(self.path)
            slug, _, action = parsed.path.removeprefix(api + "/").partition("/")
            item = publications.get(slug)
            if item is None:
                self.reply(404, {})
            elif action == "files":
                self.reply(200, {"revision": item["revision"], "files": [
                    ({**file, "text": objects[file["sha256"]].decode()} if file["path"].endswith(".html") else file)
                    for file in item["files"]
                ]})
            elif action.startswith("blobs/") and parsed.query == f"revision={item['revision']}":
                digest = action.removeprefix("blobs/")
                requests.append(("revision read", item["revision"]))
                self.reply(200, objects[digest])
            else:
                self.reply(404, {})

        def do_POST(self):
            if self.path != api + "/prepare":
                self.reply(404, {})
                return
            if not self.allow():
                return
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            requests.append(("prepare", body))
            if shared["conflict"]:
                self.reply(409, {"owner": "Fixture member"})
            else:
                self.reply(200, {"missing": [file["sha256"] for file in body["files"] if file["sha256"] not in objects]})

        def do_PUT(self):
            if not self.allow():
                return
            body = self.rfile.read(int(self.headers["Content-Length"]))
            key = self.path.removeprefix(api + "/")
            if key.startswith("blobs/"):
                digest = key.removeprefix("blobs/")
                if sha256(body).hexdigest() != digest:
                    self.reply(400, {"message": "Incorrect file digest"})
                    return
                requests.append(("upload", digest))
                objects[digest] = body
                self.reply(200, {})
                return
            item = json.loads(body)
            publications[key] = {**item, "revision": publications.get(key, {}).get("revision", 0) + 1}
            requests.append(("publish", key))
            self.reply(200, {"url": origin + "/preview/" + key})

        def do_DELETE(self):
            if self.allow():
                slug = self.path.removeprefix(api + "/")
                requests.append(("delete", slug))
                self.reply(200 if publications.pop(slug, None) else 404, {})

    def call(label, method, route=ARTIFACTS, status=200, payload=None):
        reply = probe(port, method, route, USER, payload, password=PASSWORD)
        if reply["status"] != status:
            raise ValueError(f"{daemon.source} {label}: expected {status}, got {reply!r}")
        checks["console " + label] = normalize(reply, names)
        return (reply.get("body") or {}).get("data")

    names = {str(workspace): "<console workspace>"}
    with loopback_http(Console) as origin:
        names[origin] = "<console origin>"
        with server(daemon, state, workspace, env) as (port, _, _):
            call("credential", "POST", "/api/credential", payload={
                "id": "fixture-console", "integrationID": "opencode", "value": {
                    "type": "key", "key": "artifact-fixture",
                    "metadata": {"server": origin + "/console", "orgID": "artifact-workspace"},
                },
            })
            for _ in range(80):
                providers = probe(port, "GET", ARTIFACTS + "/providers", USER, password=PASSWORD)
                if (providers.get("body", {}).get("data", [{}])[0]).get("id") == "console":
                    break
                time.sleep(0.05)
            else:
                raise ValueError(f"{daemon.source}: Console artifact provider did not become active: {providers!r}")
            call("providers", "GET", ARTIFACTS + "/providers")

            files = {"index.html": "<h1>Shared</h1>", "assets/a.txt": "one digest", "assets/b.txt": "one digest"}
            row = call("publish", "POST", payload={"title": "Shared report", "files": files})
            key = ARTIFACTS + "/" + row["id"]
            slug = row["url"].rsplit("/", 1)[1]
            if slug != "shared-report-" + row["id"][-6:].lower() or row["provider"] != "console":
                raise ValueError(f"Unexpected publication {row!r}")
            names.update({row["id"]: "<shared artifact>", slug: "<shared slug>"})
            checks["console publish"] = normalize(row, names)
            uploaded = sorted(digest for operation, digest in requests if operation == "upload")
            expected = sorted({sha256(value.encode()).hexdigest() for value in files.values()})
            if uploaded != expected:
                raise ValueError(f"Expected one upload per missing digest: {uploaded!r}")
            checks["console unique uploads"] = [len(uploaded), len(files)]
            if call("read revision one", "GET", key)["files"] != files:
                raise ValueError("Console changed the original artifact contents")
            call("remote view unavailable", "GET", key + "/view/", 400)

            replacement = {"index.html": "<h1>Renamed</h1>", "assets/a.txt": "one digest"}
            updated = call("replace", "PATCH", key, payload={"title": "Renamed", "files": replacement})
            if updated["url"] != row["url"] or publications[slug]["revision"] != 2 or not publications[slug]["replace"]:
                raise ValueError(f"Console replacement changed the slug: {updated!r}")
            shared["conflict"] = True
            call("failed replacement", "PATCH", key, 503, {"title": "Blocked", "files": files})
            shared["conflict"] = False
            content = call("previous revision after failure", "GET", key)
            if content != {"files": replacement, "info": updated}:
                raise ValueError("A refused replacement changed the artifact")
            checks["console revision reads"] = sorted({revision for op, revision in requests if op == "revision read"})
            if checks["console revision reads"] != [1, 2]:
                raise ValueError("Console files were fetched outside their revision")
        with server(daemon, state, workspace, env) as (port, _, _):
            for _ in range(80):
                providers = probe(port, "GET", ARTIFACTS + "/providers", USER, password=PASSWORD)
                if (providers.get("body", {}).get("data", [{}])[0]).get("id") == "console":
                    break
                time.sleep(0.05)
            if call("read after restart", "GET", key)["files"] != replacement:
                raise ValueError("Console artifact could not be read after restart")
            publications.pop(slug)
            call("delete already removed publication", "DELETE", key, 204)
            call("deleted record", "GET", key, 404)
        if not authorized:
            raise ValueError("Console artifact requests never carried the selected credential")
        checks["console requests authorized"] = True
    return checks


def plugin_artifacts(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    plugin = state / "artifact-provider"
    plugin.mkdir()
    (plugin / "package.json").write_text('{"name":"artifact-fixture","type":"module","exports":"./index.js"}')
    (plugin / "index.js").write_text("""
export default {
  id: "artifact-fixture",
  async setup(ctx) {
    const decoder = new TextDecoder()
    const encoder = new TextEncoder()
    const location = (id) => "https://artifacts.example.invalid/" + id + "/"
    await ctx.experimental.artifact.transform((editor) => {
      async function save(id, { files }) {
        for (const bytes of Object.values(files)) {
          if (!(bytes instanceof Uint8Array)) throw new Error("files must be Uint8Arrays")
        }
        await ctx.storage.set(id, Object.fromEntries(Object.entries(files).map(([path, bytes]) => [path, decoder.decode(bytes)])))
        return { url: location(id) }
      }
      editor.add({
        id: "fixture-share",
        name: "Fixture Share",
        capabilities: ["static"],
        prompt: "Publishes files to an isolated fixture.",
        create: (input) => save(input.id, input),
        update: save,
        async read(id) {
          const files = await ctx.storage.get(id)
          return Object.fromEntries(Object.entries(files).map(([path, text]) => [path, encoder.encode(text)]))
        },
        delete: (id) => ctx.storage.remove(id),
      })
      editor.remove("local")
      editor.default.set("fixture-share")
    })
  },
}
""")
    (workspace / "opencode.json").write_text(json.dumps({
        "experimental": {"artifacts": True}, "plugins": [{"package": str(plugin)}],
    }))
    checks, names = {}, {str(workspace): "<plugin workspace>"}

    def call(label, method, route=ARTIFACTS, status=200, body=None):
        reply = probe(port, method, route, USER, body, password=PASSWORD)
        if reply["status"] != status:
            raise ValueError(f"{daemon.source} {label}: expected {status}, got {reply!r}")
        checks["plugin " + label] = normalize(reply, names)
        return (reply.get("body") or {}).get("data")

    def ready():
        for _ in range(80):
            reply = probe(port, "GET", ARTIFACTS + "/providers", USER, password=PASSWORD)
            if reply.get("body", {}).get("data", [{}])[0].get("id") == "fixture-share":
                return
            time.sleep(0.05)
        raise ValueError(f"{daemon.source}: Plugin artifact provider missing: {reply!r}")

    with server(daemon, state, workspace, env) as (port, _, _):
        ready()
        providers = call("providers", "GET", ARTIFACTS + "/providers")
        if providers != [
            {"id": "fixture-share", "name": "Fixture Share", "capabilities": ["static"], "default": True},
            {"id": "local", "name": "Local", "capabilities": ["static"], "default": False},
        ]:
            raise ValueError(f"Artifact transform returned unexpected providers: {providers!r}")
        item = call("publish", "POST", body={"title": "Fixture shared", "files": FILES})
        key = ARTIFACTS + "/" + item["id"]
        names[item["id"]] = "<plugin artifact>"
        checks["plugin publish"] = normalize(checks["plugin publish"], names)
        if item["provider"] != "fixture-share" or item["url"] != "https://artifacts.example.invalid/" + item["id"] + "/":
            raise ValueError(f"Artifact was published to the wrong provider: {item!r}")
        if call("read", "GET", key)["files"] != FILES:
            raise ValueError("The plugin round trip changed UTF-8 file content")
        update = call("replace", "PATCH", key, body={"files": {"index.html": "New λ"}})
        if update["url"] != item["url"]:
            raise ValueError("Plugin update changed the URL")
        call("view rejects remote", "GET", key + "/view/", 400)
    with server(daemon, state, workspace, env) as (port, _, _):
        ready()
        if call("read after restart", "GET", key)["files"] != {"index.html": "New λ"}:
            raise ValueError("Plugin files were lost after restart")
        call("delete", "DELETE", key, 204)
        call("deleted", "GET", key, 404)
    return checks


if __name__ == "__main__":
    pair_checks(exercise, "V2 artifacts", __doc__)
