"""Pair existing Codex OAuth credential routing without contacting a real provider."""

from datetime import datetime, timezone
import json
from pathlib import Path
from threading import Event

from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import initialize_repository, server
from v2_instruction_fixture import NATIVE_REPLY, provider

API = "/api/provider/openai"
MODEL = {"providerID": "openai", "id": "gpt-6.2-sol-fast", "variant": "high"}
CODEX_URL = "https://chatgpt.com/backend-api/codex"
ROOT = "ses_codex_source"
CHILD = "ses_codex_child"
RELEVANT_HEADERS = ("authorization", "content-encoding", "originator", "chatgpt-account-id",
                    "session-id", "x-codex-beta-features")
CODEX_HEADERS = {
    "originator": "opencode", "chatgpt-account-id": "fixture-account",
    "x-codex-beta-features": "remote_compaction_v2",
}


def record_codex_catalog(models, output):
    rows = []
    for model in models:
        capability = model["capabilities"]
        row = {
            "id": model["id"], "name": model["name"], "family": model.get("family", ""),
            "release_date": datetime.fromtimestamp(model["time"]["released"] / 1000, tz=timezone.utc).date().isoformat(),
            "status": model["status"], "limit": model["limit"], "attachment": "image" in capability["input"],
            "reasoning": bool(model["variants"]), "temperature": capability.get("temperature", False),
            "tool_call": capability["tools"], "modalities": {"input": capability["input"], "output": capability["output"]},
        }
        if model["modelID"] != model["id"]:
            row["modelID"] = model["modelID"]
        if tier := model.get("body", {}).get("service_tier"):
            row["serviceTier"] = tier
        if freeform := capability.get("freeform"):
            row["freeform"] = freeform
        if model.get("compatibility", {}).get("supportsEffortUpdates"):
            row["effortUpdates"] = True
        if model["variants"]:
            row["efforts"] = [variant["id"] for variant in model["variants"]]
        rows.append(row)
    lines = ["  " + json.dumps(row, separators=(",", ":")) for row in rows]
    output.write_text("[\n" + ",\n".join(lines) + "\n]\n")
    print(f"Captured {len(rows)} stock Codex chat models")


def exercise_codex(daemon, state, request, *, record_catalog=None):
    env = isolated_environment(state / "home")
    env.update(HTTP_PROXY="http://127.0.0.1:1", HTTPS_PROXY="http://127.0.0.1:1", NO_PROXY="127.0.0.1,localhost")
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    legacy = Path(env["XDG_DATA_HOME"]) / "opencode" / "auth.json"
    legacy.parent.mkdir(parents=True)
    legacy.write_text(json.dumps({"openai": {"type": "oauth", "access": "fixture-codex-access",
                                            "refresh": "fixture-refresh", "expires": 0,
                                            "accountId": "fixture-account"}}))
    legacy.chmod(0o600)
    original = legacy.read_bytes()
    checks = {}

    def call(method, path, status, body=None):
        reply = request(port, method, path, body)
        require(reply["status"] == status, f"{method} {path}: expected {status}, got {reply!r}")
        return reply.get("body")

    def projection(codex, base=None):
        def read():
            reply = request(port, route=API)
            if reply["status"] == 404:
                return None
            require(reply["status"] == 200, f"unexpected provider projection: {reply!r}")
            info = reply["body"]["data"]
            headers = info.get("headers", {})
            if (headers.get("originator") == "opencode") != codex:
                return None
            if base is not None and info["settings"]["baseURL"] != base:
                return None
            return info
        return until(read, "OpenAI credential projection")

    def save(id, value):
        call("POST", "/api/credential", 200, {"id": id, "integrationID": "openai", "label": id, "value": value})

    def oauth(method):
        save("cred_fixture_" + method, {
            "type": "oauth", "methodID": method, "access": "fixture-codex-access", "refresh": "fixture-refresh",
            "expires": 0, "metadata": {"accountID": "fixture-account"},
        })

    def create(id, parent=None):
        body = {"id": id, "model": MODEL}
        if parent is not None:
            body["parentID"] = parent
        call("POST", "/api/session", 200, body)

    with server(daemon, state, workspace, env) as (port, _, _):
        info = projection(True, CODEX_URL)
        entries = call("GET", "/api/credential", 200)["data"]
        require(len(entries) == 1 and entries[0]["active"] and entries[0]["label"] == "OAuth"
                and entries[0]["value"] == {"type": "oauth", "methodID": "chatgpt-browser", "access": "fixture-codex-access",
                                            "refresh": "fixture-refresh", "expires": 0,
                                            "metadata": {"accountID": "fixture-account"}},
                "legacy Codex credential did not migrate correctly")
        checks["legacy-credential"] = {key: entries[0][key] for key in ("integrationID", "label", "active", "value")}
        checks["default-provider"] = info
        catalog = [model for model in call("GET", "/api/model?types=chat", 200)["data"] if model["providerID"] == "openai"]
        if record_catalog:
            record_codex_catalog(catalog, record_catalog)
            return
        selected = {}
        for model in catalog:
            selected[model["id"]] = {key: model[key] for key in
                                     ("id", "modelID", "family", "name", "limit", "cost", "capabilities", "variants")}
            if "body" in model:
                selected[model["id"]]["body"] = model["body"]
        require("gpt-6.2-sol-fast" in selected and "gpt-4o" not in selected, "unexpected Codex model availability")
        checks["subscription-models"] = selected

    wire = []
    with provider(Event(), Event(), Event(), Event(), wire=wire) as (cfg, requests, _):
        base = cfg["providers"]["fixture-responses"]["settings"]["baseURL"]
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps({
            "providers": {"openai": {"package": "@opencode/ai/providers/openai/responses",
                                     "settings": {"baseURL": base, "transport": "http", "encoding": "gzip"},
                                     "models": {"gpt-5.5": {"name": "API key control", "limit": {"context": 32768, "output": 4096}}}}},
            "model": "openai/" + MODEL["id"],
            "policies": [{"action": "integration.use", "resource": "opencode", "effect": "deny"}],
        })

        def generate(name, id, affinity, token="fixture-codex-access"):
            before = len(wire)
            data = call("POST", f"/api/session/{id}/generate", 200, {"prompt": "Check Codex request routing."})["data"]
            require(len(wire) == before + 1 and data["text"] == NATIVE_REPLY, f"{name}: incorrect model response")
            sent = wire[-1]
            req = requests[-1]
            headers = {key: sent["headers"][key] for key in RELEVANT_HEADERS if key in sent["headers"]}
            require(headers.get("authorization") == "Bearer " + token and sent["path"] == "/v1/responses",
                    f"{name}: request did not use the local Responses gateway")
            if affinity is not None:
                require(headers == {**CODEX_HEADERS, "content-encoding": "gzip", "session-id": affinity,
                                    "authorization": "Bearer " + token}, f"{name}: wrong Codex request headers")
                require(req.get("service_tier") == "priority" and req.get("model") == "gpt-6.2-sol",
                        f"{name}: incorrect wire model or service tier")
                require(req.get("reasoning", {}).get("effort") == "high", f"{name}: missing reasoning variant")
                require(data["cost"] == 0 and "max_output_tokens" not in req, f"{name}: wrong usage or request limit")
            checks[name] = {"headers": headers, "path": sent["path"], "text": data["text"]}
            if affinity is not None:
                checks[name]["response"] = data
                checks[name]["selection"] = {key: req[key] for key in ("model", "service_tier", "reasoning")}

        with server(daemon, state, workspace, env) as (port, _, _):
            info = projection(True, base)
            checks["gateway-provider"] = {**info, "settings": {**info["settings"], "baseURL": "<loopback>"}}
            create(ROOT)
            create(CHILD, ROOT)
            generate("root-generation", ROOT, ROOT)
            generate("child-affinity", CHILD, ROOT)
            before = len(wire)
            call("POST", f"/api/session/{ROOT}/prompt", 200, {"text": "Fixture source message."})

            def primary():
                return next((entry for entry in wire[before:] if entry["body"].get("model") == "gpt-6.2-sol"
                             and "Fixture source message." in json.dumps(entry["body"].get("input"))), None)

            streamed = until(primary, "the primary Codex streaming request")
            call("POST", f"/api/experimental/session/{ROOT}/wait", 204)
            require(streamed["headers"].get("session-id") == ROOT and "max_output_tokens" not in streamed["body"],
                    f"streaming request missed Codex defaults: {streamed['headers'].get('session-id')!r}, "
                    f"output limit {streamed['body'].get('max_output_tokens')!r}")
            checks["streamed-root"] = {"model": streamed["body"]["model"], "affinity": streamed["headers"]["session-id"]}
            fork = call("POST", f"/api/session/{ROOT}/fork", 200, {})["data"]["id"]
            generate("fork-affinity", fork, ROOT)
            oauth("chatgpt-headless")
            projection(True)
            generate("device-credential", ROOT, ROOT)
            save("cred_fixture_api", {"type": "key", "key": "fixture-openai-key"})
            projection(False, base)
            call("POST", "/api/session", 200, {"id": "ses_api_after_codex", "model": {"providerID": "openai", "id": "gpt-5.5"}})
            generate("key-fallback", "ses_api_after_codex", None, token="fixture-openai-key")
    require(legacy.read_bytes() == original, "V2 changed the rollback credential file")
    return {"codex-" + name: data for name, data in checks.items()}
