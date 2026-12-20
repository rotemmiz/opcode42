#!/usr/bin/env python3
"""Compare OpenCode's native decision protocols with a loopback provider."""

from contextlib import contextmanager
import json
from pathlib import Path
import sys
from urllib.parse import urlencode

sys.dont_write_bytecode = True

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import FixtureHTTPHandler, PASSWORD, loopback_http, pair_checks, prepare, server


URL = "/api/experimental/generate/decisions"
SAMPLE = [
    {"type": "text", "text": "A cat"},
    {"type": "json", "value": {"label": "cat"}},
    {"type": "file", "mime": "image/png", "data": "aW1hZ2U="},
]
QUESTIONS = [
    {"type": "predicate", "name": "photo", "instructions": "Is this a photo?", "criteria": {"true": "Photo"}},
    {"type": "choice", "name": "category", "instructions": "Choose", "choices": [{"value": True}, {"value": "cat", "description": "Cat"}]},
    {"type": "score", "name": "urgency", "instructions": "Score", "levels": [{"label": "Low"}, {"label": "High", "description": "Soon"}]},
    {"type": "predicate", "name": "declined", "instructions": "Decline"},
]
SYSTEM = {
    "model": "provider-model",
    "id": "decision-fixture",
    "provider": "provider",
    "answers": {
        "declined": {"type": "refusal", "message": "No answer"},
        "urgency": {"type": "score", "score": 0.8, "confidence": 0.8, "probabilities": {"1": 0.8, "0": 0.2}},
        "category": {"type": "choice", "choice": "true", "confidence": 0.8, "probabilities": {"cat": 0.2, "true": 0.8}},
        "photo": {"type": "noul", "noul": 0.7},
    },
    "usage": {"input_tokens": 12, "output_tokens": 3, "cost": 0.000012},
}
OPENAI = {
    "model": "provider-model",
    "answers": [
        {"type": "refusal", "name": "declined", "message": "No answer"},
        {"type": "score", "name": "urgency", "score": 0.8, "confidence": 0.8, "probabilities": [{"value": 0, "label": "Low", "probability": 0.2}, {"value": 1, "label": "High", "probability": 0.8}]},
        {"type": "choice", "name": "category", "choice": True, "confidence": 0.8, "probabilities": [{"value": True, "probability": 0.8}, {"value": "cat", "probability": 0.2}]},
        {"type": "predicate", "name": "photo", "probability": 0.7},
    ],
    "usage": {"input_tokens": 12, "output_tokens": 3, "total_tokens": 15, "input_tokens_details": {"cached_tokens": 2}},
}
GOOGLE = {
    "answers": SYSTEM["answers"],
    "usage": {"total_input_tokens": 12, "total_output_tokens": 3, "total_tokens": 15},
}
PROVIDERS = {
    "local": "openai-compatible/decisions",
    "router": "openrouter/decisions",
    "type-safe": "typesafe-ai/decisions",
    "baseten": "baseten/decisions",
    "google": "google/decisions",
    "vercel": "vercel-ai-gateway/decisions",
    "workers": "cloudflare-workers-ai/decisions",
    "gateway": "cloudflare-ai-gateway/decisions",
    "zen": "opencode/decisions",
    "digitalocean": "digitalocean/decisions",
    "wrong-package": "anthropic",
}
HEADERS = {"authorization", "x-goog-api-key", "typesafe-danger-zone-images", "cf-aig-gateway-id", "x-fixture-variant"}


@contextmanager
def provider():
    calls = []
    throttled = False

    class Handler(FixtureHTTPHandler):
        def do_POST(self):
            nonlocal throttled
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            headers = {key.lower(): value for key, value in self.headers.items() if key.lower() in HEADERS}
            calls.append({"path": self.path, "body": json.loads(raw), "headers": headers})
            status = 200
            if b"reject this decision" in raw:
                status, answer = 400, {"error": {"message": "Fixture rejected", "type": "invalid_request_error"}}
            elif b"ambiguous failure" in raw:
                status, answer = 500, {"error": {"message": "Fixture already processed the request", "type": "server_error"}}
            elif b"retry this decision" in raw and not throttled:
                throttled = True
                status, answer = 429, {"error": {"message": "Fixture rate limit", "type": "rate_limit_error"}}
            elif b"invalid probability" in raw:
                answer = {**SYSTEM, "answers": {"photo": {"type": "noul", "noul": 1.5}}}
            elif b"missing answer" in raw:
                answer = {**SYSTEM, "answers": {}}
            elif self.path.startswith("/google/"):
                answer = GOOGLE
            elif self.path.startswith("/vercel/"):
                answer = OPENAI
            elif self.path == "/gateway/ai/run":
                answer = {"result": {"state": "Completed", "result": SYSTEM}}
            elif self.path == "/workers/ai/run":
                answer = {"result": SYSTEM}
            else:
                answer = SYSTEM
            self.reply(status, answer)

    with loopback_http(Handler) as base:
        yield base, calls


def provider_config(base):
    models = {}
    for alias, package in PROVIDERS.items():
        route = "ai/v1" if alias in ("workers", "gateway") else "v1"
        settings = {"baseURL": f"{base}/{alias}/{route}"}
        if alias != "local":
            settings["apiKey"] = "fixture-key"
        if alias == "gateway":
            settings["gatewayId"] = "fixture-gateway"
        models[alias] = {
            "package": f"@opencode/ai/providers/{package}", "settings": settings,
            "models": {
                "check": {"type": "decision", "modelID": "fixture-wire",
                          "variants": [{"id": "alt", "headers": {"x-fixture-variant": "alt"}}]},
                "chat": {"name": "Chat"},
            },
        }
    models["type-safe"]["models"]["root"] = {"type": "decision", "modelID": "fixture-wire",
                                           "compatibility": {"mediaInput": "root"}}
    models["typesafe"] = {"settings": {"baseURL": f"{base}/bundled/v1", "apiKey": "fixture-key"}}
    return {"providers": models, "enabled_providers": list(models)}


def exercise(daemon, state):
    results = {}
    with provider() as (base, calls):
        env = isolated_environment(state)
        workspace, *_ = prepare(state, env)
        directory = Path(env["XDG_CONFIG_HOME"]) / "opencode"
        directory.mkdir(parents=True)
        env.update({
            "OPENCODE_CONFIG_DIR": str(directory), "OPENCODE_DISABLE_FREE_MODELS": "true",
            "HTTP_PROXY": base, "HTTPS_PROXY": base, "NO_PROXY": "127.0.0.1,localhost",
        })
        (directory / "opencode.json").write_text(json.dumps(provider_config(base)))
        (workspace / "opencode.json").write_text(json.dumps(
            {"providers": {"local": {"settings": {"baseURL": base + "/wrong/v1"}}}}))
        location = "?" + urlencode({"location[directory]": str(workspace)})
        with server(daemon, state, workspace, env) as (port, _, _):
            def request(ref, parts=SAMPLE, questions=QUESTIONS, auth=True):
                return probe(port, "POST", URL + location, "opencode",
                             {"model": ref, "input": parts, "questions": questions}, password=PASSWORD if auth else None)

            basic = {"providerID": "local", "id": "check"}
            until(lambda: request(basic)["status"] == 200, "configured decision model", timeout=12)

            def case(label, status, ref=basic, *, parts=SAMPLE, questions=QUESTIONS, auth=True, expected_calls=0):
                calls.clear()
                response = request(ref, parts, questions, auth)
                require(response["status"] == status, f"{label}: expected {status}, got {response!r}")
                require(len(calls) == expected_calls, f"{label}: expected {expected_calls} model calls, got {calls!r}")
                results[label] = {"response": response, "provider": calls.copy()}
                if status == 200:
                    answers = response["body"]["data"]["answers"]
                    require([answer["name"] for answer in answers] == [question["name"] for question in questions] and
                            answers[1]["choice"] is True and answers[-1]["reason"] == "refusal",
                            f"{label}: invalid typed answers {answers!r}")

            for alias in PROVIDERS:
                if alias != "wrong-package":
                    case(alias, 200, {"providerID": alias, "id": "check", "variant": "alt"}, expected_calls=1)
            case("model media placement override", 200, {"providerID": "type-safe", "id": "root"}, expected_calls=1)
            case("bundled decision model", 200, {"providerID": "typesafe", "id": "jev-1.14.0"}, expected_calls=1)
            require(results["local"]["provider"][0]["path"] == "/local/v1/systemone" and
                    "authorization" not in results["local"]["provider"][0]["headers"],
                    "the keyless route used project configuration or credentials")
            case("auth required", 401, auth=False)
            case("missing", 404, {**basic, "id": "missing"})
            case("chat model", 422, {**basic, "id": "chat"})
            case("unsupported provider package", 422, {**basic, "providerID": "wrong-package"})
            case("unknown variant", 400, {**basic, "variant": "missing"})
            case("duplicate name", 400, questions=[QUESTIONS[0], QUESTIONS[0]])
            case("empty questions", 400, questions=[])
            case("colliding choice values", 400, questions=[{**QUESTIONS[1], "choices": [{"value": True}, {"value": "true"}]}])
            case("unsupported media", 400, {**basic, "providerID": "vercel"},
                 parts=[{"type": "file", "mime": "application/pdf", "data": "aW1hZ2U="}])
            for label, status, count in (
                ("reject this decision", 502, 1), ("invalid probability", 502, 1), ("missing answer", 502, 1),
                ("ambiguous failure", 502, 1), ("retry this decision", 200, 2),
            ):
                case(label, status, parts=[{"type": "text", "text": label}], expected_calls=count)

            def catalog_model():
                query = urlencode({"types": "decision", "location[directory]": str(directory)})
                reply = probe(port, "GET", "/api/model?" + query, "opencode", password=PASSWORD)
                require(reply["status"] == 200, f"cannot read decision catalog: {reply!r}")
                return next((row for row in reply["body"]["data"]
                             if row["providerID"] == "typesafe" and row["id"] == "jev-1.14.0"), None)

            model = until(catalog_model, daemon.source + " bundled decision model discovery", timeout=12)
            require(model["type"] == "decision", f"unexpected bundled model {model!r}")
            results["bundled catalog identity"] = {key: model[key] for key in ("id", "providerID", "type", "package")}
            listing = probe(port, "GET", "/api/session", "opencode", password=PASSWORD)
            require(listing["status"] == 200 and listing["body"]["data"] == [], "stateless decision persisted a session")
            results["no stored session"] = []
    return {**daemon.evidence(), "checks": results}


if __name__ == "__main__":
    pair_checks(exercise, "V2 decisions", __doc__)
