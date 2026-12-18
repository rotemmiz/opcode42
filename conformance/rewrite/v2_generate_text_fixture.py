#!/usr/bin/env python3
"""Compare both stateless text routes with the pinned OpenCode release."""

from copy import deepcopy
import json
from pathlib import Path
import sys
from threading import Event
from urllib.parse import urlencode

sys.dont_write_bytecode = True

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, pair_checks, prepare, server
from v2_instruction_fixture import GENERATION_RESULT, message_text, provider


ALIAS = "/api/experimental/generate"
TEXT = ALIAS + "/text"
MODEL = {"providerID": "fixture", "id": "scripted"}
COMPATIBLE_TEXT = "Fixture response."
FAILURE = "The fixture lost its answer after processing."
QUOTA = "This account has no remaining credits."
CONFIG_PROMPT = "Generate from initial instructions."


def post(port, body, path=TEXT, auth=True):
    return probe(port, "POST", path, "opencode", body, password=PASSWORD if auth else None)


def start_config(state, config):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    root = Path(env["XDG_CONFIG_HOME"]) / "opencode"
    root.mkdir(parents=True)
    (root / "opencode.json").write_text(json.dumps(config))
    env.update({
        "OPENCODE_CONFIG_DIR": str(root),
        "OPENCODE_DISABLE_FREE_MODELS": "true",
    })
    (workspace / "opencode.json").write_text(json.dumps({"model": "fixture/alternate", "instructions": ["AGENTS.md"]}))
    (workspace / "AGENTS.md").write_text("The project must not be added to stateless provider requests.\n")
    return workspace, env


def exercise(daemon, state):
    observed = {}
    wire = []

    def reject(prompt):
        if prompt == FAILURE:
            return 500, {"error": {"message": FAILURE, "type": "server_error"}}
        if prompt == QUOTA:
            return 429, {"error": {"message": QUOTA, "code": "insufficient_quota"}}
        return None

    def ready(port):
        until(lambda: post(port, {"prompt": "Ready", "model": MODEL})["status"] == 200, "the fixture model", timeout=15)
        wire.clear()

    def case(port, label, expected, body, *, path=TEXT, auth=True, model=None, variant=None, times=1):
        wire.clear()
        result = post(port, body, path, auth=auth)
        require(result["status"] == expected, f"{label}: expected HTTP {expected}, got {result!r}")
        requests = []
        if model is not None:
            require(len(wire) == times, f"{label}: expected {times} model requests, got {len(wire)}")
            affinities = set()
            for packet in wire:
                sent, headers = packet["body"], packet["headers"]
                messages = sent["messages"]
                require(packet["path"] == "/v1/chat/completions" and sent["stream"] and len(messages) == 1 and
                        messages[0]["role"] == "user" and message_text(messages[0]) == body["prompt"] and
                        sent["model"] == model and not sent.get("tools") and
                        headers.get("authorization") == "Bearer fixture" and
                        headers.get("x-fixture-variant") == variant and headers.get("x-opencode-session", "").startswith("ses_"),
                        f"{label}: unexpected provider request {packet!r}")
                affinities.add(headers["x-opencode-session"])
                requests.append({"model": model, "prompt": message_text(messages[0]), "variant": variant})
            require(len(affinities) == 1, f"{label}: retry lost request affinity")
        else:
            require(not wire, f"{label}: rejected request reached the provider")
        observed[label] = {**result, "provider": requests}
        return result.get("body")

    with provider(*(Event() for _ in range(4)), wire=wire, chat_failure=reject) as (config, _, _):
        config["enabled_providers"] = list(config["providers"])
        config["disabled_providers"] = ["opencode", "opencode-go", "openai", "anthropic"]
        models = config["providers"]["fixture"]["models"]
        models["alternate"]["variants"] = [{"id": "fast", "headers": {"x-fixture-variant": "fast"}}]
        models["image"] = {**models["scripted"], "name": "Image fixture", "type": "image"}
        first = state / "configured"
        work, env = start_config(first, config)
        with server(daemon, first, work, env) as (port, _, _):
            ready(port)
            scoped = TEXT + "?" + urlencode({"location[directory]": str(work)})
            generated = case(port, "base configuration", 200, {"prompt": CONFIG_PROMPT, "ignored": True},
                             path=scoped, model="scripted")
            require(generated == {"data": {"text": GENERATION_RESULT["text"]}}, f"wrong buffered result: {generated!r}")
            require(case(port, "deprecated alias", 200, {"prompt": "", "model": None}, path=ALIAS,
                         model="scripted") == {"data": {"text": COMPATIBLE_TEXT}}, "alias returned a different result")
            case(port, "explicit variant", 200, {"prompt": "Variant", "model": {**MODEL, "id": "alternate", "variant": "fast"}},
                 model="alternate", variant="fast")
            case(port, "explicit disabled chat model", 200, {"prompt": "Named model", "model": {**MODEL, "id": "hidden-route"}},
                 path=ALIAS, model="routed-wire-model")
            case(port, "missing model", 404, {"prompt": "Missing", "model": {**MODEL, "id": "missing"}})
            case(port, "missing provider", 404, {"prompt": "Missing", "model": {**MODEL, "providerID": "missing"}}, path=ALIAS)
            case(port, "wrong model kind", 422, {"prompt": "Wrong kind", "model": {**MODEL, "id": "image"}}, path=ALIAS)
            case(port, "unknown variant", 400, {"prompt": "Wrong variant", "model": {**MODEL, "variant": "missing"}})
            case(port, "incomplete reference", 400, {"prompt": "Model", "model": {"id": "scripted"}})
            case(port, "invalid prompt", 400, {"prompt": 1}, path=ALIAS)
            case(port, "missing prompt", 400, {})
            case(port, "auth required", 401, {"prompt": "Anonymous"}, auth=False)
            case(port, "alias auth required", 401, {"prompt": "Anonymous"}, path=ALIAS, auth=False)
            case(port, "provider rejection", 502, {"prompt": "Reject this generation."}, model="scripted")
            case(port, "no repeat on ambiguous failure", 502, {"prompt": FAILURE}, path=ALIAS, model="scripted")
            case(port, "no repeat on exhausted quota", 502, {"prompt": QUOTA}, model="scripted")
            case(port, "retry unprocessed rate limit", 200, {"prompt": "Retry this generation."}, model="scripted", times=2)
            listed = probe(port, "GET", "/api/session", "opencode", password=PASSWORD)
            require(listed["status"] == 200 and listed["body"]["data"] == [], f"generation persisted sessions: {listed!r}")
            observed["session list stays empty"] = []

        recent = state / "recent"
        fallback = deepcopy(config)
        del fallback["model"]
        work, env = start_config(recent, fallback)
        with server(daemon, recent, work, env) as (port, _, _):
            ready(port)
            created = probe(port, "POST", "/api/session", "opencode", {
                "id": "ses_recent_stateless_model",
                "model": {**MODEL, "id": "sized"},
            }, password=PASSWORD)
            require(created["status"] == 200, f"failed to seed recent session model: {created!r}")
            case(port, "recent session fallback", 200, {"prompt": "Use recent selection"}, model="sized")

        empty = state / "empty"
        no_model = {"enabled_providers": [], "disabled_providers": config["disabled_providers"]}
        work, env = start_config(empty, no_model)
        with server(daemon, empty, work, env) as (port, _, _):
            case(port, "no model available", 503, {"prompt": "Missing default"}, path=ALIAS)
    return {**daemon.evidence(), "checks": observed}


if __name__ == "__main__":
    pair_checks(exercise, "V2 stateless text", __doc__)
