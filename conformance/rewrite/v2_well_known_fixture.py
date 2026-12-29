#!/usr/bin/env python3
"""Compare well-known integration discovery, sign-in and config consumption."""

import json
import sys
from threading import Event
from urllib.parse import quote

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_v2_persistent_restart import until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import FixtureHTTPHandler, PASSWORD, USER, loopback_http, pair_checks, prepare, server
from v2_instruction_fixture import message_text, provider
from v2_mcp_fixture import scoped

BASE = "/api/experimental/integration/wellknown"
AUTH_TOKEN = "well-known-fixture-token"
LOGIN_LABEL = "Fixture login"
MODEL = {"providerID": "fixture", "id": "scripted"}
PROMPT = "Confirm the well-known fixture."
ANSWER = "The well-known provider responded."


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, linked, *_ = prepare(state, env)
    checks, requests, authorizations = {}, [], []
    names = {str(workspace): "<workspace>", str(linked): "<linked>"}
    remote = {"available": True}

    class Source(FixtureHTTPHandler):
        def do_GET(self):
            requests.append((self.path, self.headers.get("Authorization")))
            if not remote["available"]:
                self.reply(503, {})
            elif self.path == "/team/.well-known/opencode":
                self.reply(200, {
                    "auth": {"command": ["/usr/bin/printf", "%s", AUTH_TOKEN], "env": "FIXTURE_TOKEN"},
                    "config": {"username": "Remote defaults"},
                    "remote_config": {
                        "url": origin + "/configuration/{env:FIXTURE_TOKEN}",
                        "headers": {"Authorization": "Bearer {env:FIXTURE_TOKEN}"},
                    },
                })
            elif self.path == "/configuration/" + AUTH_TOKEN and self.headers.get("Authorization") == "Bearer " + AUTH_TOKEN:
                self.reply(200, {"config": model_config})
            elif self.path == "/no-auth/.well-known/opencode":
                self.reply(200, {"config": {"username": "Unavailable source"}})
            elif self.path == "/bad/.well-known/opencode":
                self.reply(200, {"auth": {"command": "", "env": "FIXTURE_TOKEN"}})
            else:
                self.reply(404, {})

    def call(label, method, route, *, status=200, body=None, auth=USER, record=True):
        reply = probe(port, method, route, auth, body, password=PASSWORD)
        if reply["status"] != status:
            raise ValueError(f"{daemon.source} {label}: expected {status}, got {reply!r}")
        if record:
            checks[label] = normalize(reply, names)
        return reply.get("body")

    def source_ready():
        response = probe(port, "GET", integration, USER, password=PASSWORD)
        return response["body"]["data"] if response["status"] == 200 else None

    def supplied():
        documents = call("config read", "GET", "/api/config", record=False)
        return [entry["info"] for entry in documents if entry["type"] == "document" and "path" not in entry]

    def wait_config(label):
        def present():
            documents = supplied()
            return documents if any("fixture" in item.get("providers", {}) for item in documents) else None

        try:
            documents = until(present, label)
        except RuntimeError as error:
            snapshot = call("diagnostic config read", "GET", "/api/config", record=False)
            raise RuntimeError(f"{daemon.source} {label}: {requests!r} config={snapshot!r}") from error
        credential = next(item for item in documents if "providers" in item)["providers"]["fixture"]["settings"]["apiKey"]
        if credential != AUTH_TOKEN or documents[0].get("username") != "Remote defaults":
            raise ValueError(f"{daemon.source}: incorrect supplied documents")
        checks[label] = normalize(documents, names)

    def chat(text, _request):
        if text != PROMPT:
            raise RuntimeError(f"Unexpected model request: {text!r}")
        return {"role": "assistant", "content": ANSWER}, "stop"

    with provider(*(Event() for _ in range(4)), authorization=authorizations, chat_override=chat) as (config, _, _),             loopback_http(Source) as origin:
        root = origin + "/team"
        integration = "/api/integration/" + quote(root, safe="")
        base = config["providers"]["fixture"]
        names.update({origin: "<source>", base["settings"]["baseURL"]: "<model-server>"})
        model_config = {"model": config["model"], "providers": {"fixture": {
            **base, "settings": {**base["settings"], "apiKey": "{env:FIXTURE_TOKEN}"},
            "models": {"scripted": base["models"]["scripted"]},
        }}}
        (workspace / "opencode.json").write_text('{"username":"Local override"}')
        (linked / "opencode.json").write_text(json.dumps({"policies": [{
            "action": "integration.connect", "resource": origin + "/blocked", "effect": "deny",
        }]}))
        with server(daemon, state, workspace, env) as (port, _, _):
            call("authentication", "POST", BASE, status=401, body={"url": root}, auth=None)
            call("invalid payload", "POST", BASE, status=400, body={"url": 42})
            call("invalid manifest", "POST", BASE, status=400, body={"url": origin + "/bad"})
            call("missing manifest", "POST", BASE, status=400, body={"url": origin + "/missing"})
            call("missing auth", "POST", BASE, status=400, body={"url": origin + "/no-auth"})
            call("missing location", "POST", scoped(BASE, state / "missing"), status=404, body={"url": root}, record=False)
            checks["missing location"] = True
            before = len(requests)
            call("managed connection denial", "POST", scoped(BASE, linked), status=400, body={"url": origin + "/blocked/"})
            if len(requests) != before:
                raise ValueError("Denied discovery contacted the source")
            call("discovery", "POST", BASE, status=204, body={"url": root + "/"})
            until(source_ready, "source exposed as an integration")
            call("source registered", "GET", integration)
            call("repeat discovery", "POST", BASE, status=204, body={"url": root})
            all_entries = call("read integrations", "GET", "/api/integration", record=False)["data"]
            if sum(item["id"] == root for item in all_entries) != 1:
                raise ValueError("Repeated discovery registered duplicate entries")
            if any(path.startswith("/configuration/") for path, _ in requests) or supplied():
                raise ValueError("Discovery loaded configuration before sign-in")
            checks["discovery is idempotent and does not connect"] = True

            command = integration + "/connect/command"
            attempt = call("start sign-in", "POST", command, body={"methodID": "login", "label": LOGIN_LABEL},
                           record=False)["data"]["attemptID"]
            def signed_in():
                result = call("poll sign-in", "GET", command + "/" + attempt, record=False)["data"]
                return result if result["status"] != "pending" else None

            status = until(signed_in, "command sign-in completed")["status"]
            if status != "complete":
                raise ValueError(f"{daemon.source}: command sign-in {status}")
            checks["sign-in complete"] = True
            saved = call("credentials", "GET", "/api/credential", record=False)["data"]
            entry, = [item for item in saved if item["integrationID"] == root]
            names[entry["id"]] = "<credential>"
            checks["saved credential"] = normalize(entry, names)
            call("connected integration", "GET", integration)
            wait_config("signed-in config")
            documents = call("config order", "GET", "/api/config", record=False)
            last = [item["info"]["username"] for item in documents if "username" in item.get("info", {})][-1]
            if last != "Local override":
                raise ValueError("A supplied default overrode the project config")
            checks["local config overrides supplied defaults"] = last

            session = "ses_well_known_fixture"
            call("create session", "POST", "/api/session",
                 body={"id": session, "title": "Well-known fixture", "model": MODEL}, record=False)
            call("prompt supplied model", "POST", "/api/session/" + session + "/prompt", body={"text": PROMPT}, record=False)
            def answered():
                messages = call("model result", "GET", "/api/session/" + session + "/message", record=False)["data"]
                return any(message_text(item) == ANSWER for item in messages)

            until(answered, "supplied model completed the prompt")
            if authorizations != ["Bearer " + AUTH_TOKEN]:
                raise ValueError(f"Unexpected model authorization: {authorizations!r}")
            checks["supplied model completed one authenticated turn"] = True

            model_config["providers"]["fixture"]["models"]["scripted"]["name"] = "Updated fixture model"
            call("rediscovery while signed in", "POST", BASE, status=204, body={"url": root})
            def refreshed():
                return any(item.get("providers", {}).get("fixture", {}).get("models", {}).get("scripted", {}).get("name")
                           == "Updated fixture model" for item in supplied())

            until(refreshed, "rediscovery refreshed the config without another sign-in")
            checks["rediscovery updated supplied config"] = True

        remote["available"] = False
        with server(daemon, state, workspace, env) as (port, _, _):
            until(source_ready, "offline integration available after restart")
            call("offline rediscovery uses saved manifest", "POST", BASE, status=204, body={"url": root})
            call("offline integration", "GET", integration)
            wait_config("offline cache")
            call("remove credential", "DELETE", "/api/credential/" + quote(entry["id"], safe=""), status=204)
            until(lambda: not supplied(), "signed-out source stopped supplying config")
            call("signed-out integration", "GET", integration)
        with server(daemon, state, workspace, env) as (port, _, _):
            until(source_ready, "source discovery persisted independently of credential")
            if supplied():
                raise ValueError("Signing out did not discard the remote config")
            call("source persists after sign-out and restart", "GET", integration)

    if not any(path == "/configuration/" + AUTH_TOKEN and header == "Bearer " + AUTH_TOKEN for path, header in requests):
        raise ValueError("The manifest authorization template was not applied")
    checks["remote config used the command credential"] = True
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 well-known integration", __doc__)
