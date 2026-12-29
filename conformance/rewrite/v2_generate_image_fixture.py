#!/usr/bin/env python3
"""Compare native image generation and edits with a loopback provider."""

import base64
from contextlib import contextmanager
from email import policy
from email.parser import BytesParser
import json
from pathlib import Path
import sys
from urllib.parse import urlencode

sys.dont_write_bytecode = True

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import FixtureHTTPHandler, PASSWORD, loopback_http, pair_checks, prepare, server


IMAGE = "/api/experimental/generate/image"
PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aW4cAAAAASUVORK5CYII="
FILE = {"data": PNG, "mime": "image/png", "name": "sample.png"}
PROVIDERS = {
    "native": "openai",
    "local": "openai-compatible",
    "router": "openrouter",
    "vercel": "vercel-ai-gateway",
    "azure-fixture": "azure",
    "digitalocean": "digitalocean",
    "google-fixture": "google",
    "vertex-fixture": "google-vertex",
    "xai-fixture": "xai",
    "zai-fixture": "zai",
    "alibaba-fixture": "alibaba",
    "minimax-fixture": "minimax",
    "meta-fixture": "meta",
    "workers": "cloudflare-workers-ai",
}
HEADERS = {"authorization", "x-goog-api-key", "api-key", "openai-organization", "x-image-variant"}


def form_fields(content_type, raw):
    header = f"Content-Type: {content_type}\r\nMIME-Version: 1.0\r\n\r\n".encode()
    message = BytesParser(policy=policy.default).parsebytes(header + raw)
    items = {}
    for part in message.iter_parts():
        name = part.get_param("name", header="content-disposition")
        filename = part.get_filename()
        buf = part.get_payload(decode=True)
        if filename is None:
            items[name] = buf.decode()
        else:
            items.setdefault(name, []).append({
                "name": filename, "mime": part.get_content_type(), "data": base64.b64encode(buf).decode(),
            })
    return items


@contextmanager
def provider():
    observations = []
    throttled = False

    class Handler(FixtureHTTPHandler):
        def record(self, payload=None):
            headers = {key.lower(): value for key, value in self.headers.items() if key.lower() in HEADERS}
            observations.append({"method": self.command, "path": self.path, "body": payload, "headers": headers})

        def do_GET(self):
            self.record()
            if self.path == "/asset.png":
                self.reply(200, base64.b64decode(PNG), "application/octet-stream")
            else:
                self.reply(503, {"error": {"message": "The fixture asset is unavailable"}})

        def do_POST(self):
            nonlocal throttled
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            content_type = self.headers.get("Content-Type", "")
            payload = form_fields(content_type, raw) if content_type.startswith("multipart/") else json.loads(raw)
            self.record(payload)
            if b"not yet processed" in raw and not throttled:
                throttled = True
                return self.reply(429, {"error": {"message": "Retry once", "type": "rate_limit_error"}})
            if b"already processed" in raw:
                return self.reply(500, {"error": {"message": "Provider lost the reply", "type": "server_error"}})
            if b"malformed image" in raw:
                return self.reply(200, {"data": [{"b64_json": "$$"}]})
            if b"asset unavailable" in raw:
                return self.reply(200, {"data": [{"url": base + "/unavailable.png"}]})
            if self.path.startswith(("/google-fixture/", "/vertex-fixture/")):
                return self.reply(200, {
                    "candidates": [{"content": {"parts": [
                        {"text": "draft", "thought": True},
                        {"inlineData": {"mimeType": "image/png", "data": PNG}},
                    ]}, "finishReason": "STOP"}],
                    "usageMetadata": {"promptTokenCount": 3, "candidatesTokenCount": 5, "thoughtsTokenCount": 2},
                    "modelVersion": "fixture-version", "responseId": "fixture-id",
                })
            if self.path.startswith("/zai-fixture/"):
                return self.reply(200, {"data": [{"url": base + "/asset.png"}], "created": 7, "request_id": "zai-request"})
            if self.path.startswith("/alibaba-fixture/"):
                return self.reply(200, {
                    "output": {"choices": [{"message": {"content": [{"image": base + "/asset.png"}]}}]},
                    "usage": {"image_count": 1}, "request_id": "alibaba-request",
                })
            if self.path.startswith("/minimax-fixture/"):
                return self.reply(200, {
                    "data": {"image_base64": [PNG]}, "id": "minimax-reply",
                    "base_resp": {"status_code": 0}, "metadata": {"success_count": 1, "failed_count": "0"},
                })
            if self.path.startswith("/workers/"):
                if b"raw image" in raw:
                    return self.reply(200, base64.b64decode(PNG), "image/jpeg")
                return self.reply(200, {"result": {"image": PNG, "usage": {"steps": 4}}})
            if self.path.startswith("/xai-fixture/"):
                return self.reply(200, {"data": [{"b64_json": PNG, "mime_type": "image/png"}],
                                        "usage": {"cost_in_usd_ticks": 20}})
            return self.reply(200, {"data": [{"b64_json": PNG}], "output_format": "png", "size": "1024x1024",
                                    "usage": {"input_tokens": 4, "output_tokens": 6}})

    with loopback_http(Handler) as base:
        yield base, observations


def config(base):
    providers = {}
    for alias, package in PROVIDERS.items():
        version = "ai/v1" if alias == "workers" else "v1"
        settings = {"baseURL": f"{base}/{alias}/{version}", "apiKey": "fixture-key"}
        if alias == "native":
            settings.update({"organization": "image-org", "queryParams": {"fixture": "native"}})
        if alias == "vertex-fixture":
            settings.update({"project": "fixture-project", "location": "global"})
        adapter = "@opencode/ai/providers/" + package + "/images"
        model = "image-01" if alias == "minimax-fixture" else "gpt-image-1"
        if alias == "workers":
            model = "@cf/black-forest-labs/flux-2-klein-9b"
        providers[alias] = {
            "package": adapter, "settings": settings,
            "models": {"image": {
                "type": "image", "modelID": model,
                "variants": [{"id": "vivid", "headers": {"x-image-variant": "vivid"}}],
            }},
        }
    providers["native"]["models"]["chat"] = {"name": "Chat"}
    providers["native"]["models"]["unsupported"] = {"type": "image", "package": "@opencode/ai/providers/anthropic"}
    providers["workers"]["models"]["json"] = {"type": "image", "modelID": "@cf/stabilityai/stable-diffusion-xl-base-1.0"}
    for name, package in (("keyless-native", "openai"), ("missing-key", "openai-compatible")):
        providers[name] = {
            "package": "@opencode/ai/providers/" + package + "/images",
            "settings": {"baseURL": f"{base}/{name}/v1"},
            "models": {"image": {"type": "image", "modelID": "gpt-image-1"}},
        }
    providers["zai"] = {"settings": {"baseURL": base + "/zai-fixture/v1", "apiKey": "fixture-key"}}
    providers["openai"] = {"settings": {"baseURL": base + "/bundled/v1", "apiKey": "fixture-key"}}
    return {"providers": providers, "enabled_providers": list(providers)}


def exercise(daemon, state):
    checks = {}
    with provider() as (base, observations):
        env = isolated_environment(state)
        workspace, *_ = prepare(state, env)
        root = Path(env["XDG_CONFIG_HOME"]) / "opencode"
        root.mkdir(parents=True)
        env.update({"OPENCODE_CONFIG_DIR": str(root), "OPENCODE_DISABLE_FREE_MODELS": "true",
                    "HTTP_PROXY": base, "HTTPS_PROXY": base, "NO_PROXY": "127.0.0.1,localhost"})
        (root / "opencode.json").write_text(json.dumps(config(base)))
        (workspace / "opencode.json").write_text(json.dumps(
            {"providers": {"native": {"settings": {"baseURL": base + "/wrong/v1"}}}}))
        scope = "?" + urlencode({"location[directory]": str(workspace)})
        with server(daemon, state, workspace, env) as (port, _, _):
            ref = {"providerID": "native", "id": "image"}

            def call(model, data=None, auth=True):
                return probe(port, "POST", IMAGE + scope, "opencode",
                             {"model": model, **({"prompt": "A red square"} if data is None else data)},
                             password=PASSWORD if auth else None)

            until(lambda: call(ref)["status"] == 200, "configured image model", timeout=15)

            def case(label, status=200, model=ref, data=None, *, count=1, auth=True):
                observations.clear()
                response = call(model, data, auth)
                require(response["status"] == status, f"{daemon.source} {label}: expected HTTP {status}, got {response!r}")
                require(len(observations) == count, f"{label}: expected {count} provider calls, got {observations!r}")
                if status == 200:
                    require(response["body"]["data"]["images"] == [{"type": "image", "data": PNG, "mime": "image/png"}],
                            f"{label}: returned wrong image bytes or MIME {response!r}")
                checks[label] = {"response": response, "provider": observations.copy()}

            for name in PROVIDERS:
                params = {"prompt": "A red square", "aspect": "1:1", "resolution": "1K"}
                if name != "zai-fixture":
                    params["images"] = [FILE]
                case(name, model={**ref, "providerID": name, "variant": "vivid"}, data=params,
                     count=2 if name in ("alibaba-fixture", "zai-fixture") else 1)
            case("bundled catalog model", model={"providerID": "zai", "id": "glm-image"}, count=2)
            case("bundled OpenAI model", model={"providerID": "openai", "id": "gpt-image-2.6-flare"})
            case("deprecated OpenAI model", 404, {"providerID": "openai", "id": "gpt-image-2"}, count=0)
            case("raw Workers AI image", model={**ref, "providerID": "workers"}, data={"prompt": "raw image"})
            case("Workers AI JSON", model={"providerID": "workers", "id": "json"},
                 data={"prompt": "A red square", "images": [FILE], "resolution": "1K"})
            case("configured keyless OpenAI", model={**ref, "providerID": "keyless-native"})
            case("missing provider key", 502, {**ref, "providerID": "missing-key"}, count=0)
            case("count and aspect", data={"prompt": "A red square", "n": 2, "aspect": "3:2", "resolution": "2K"})
            case("unknown model", 404, {**ref, "id": "missing"}, count=0)
            case("chat model", 422, {**ref, "id": "chat"}, count=0)
            case("unsupported provider", 422, {**ref, "id": "unsupported"}, count=0)
            case("unknown variant", 400, {**ref, "variant": "missing"}, count=0)
            case("auth", 401, count=0, auth=False)
            case("invalid reference data", 400, data={"prompt": "square", "images": [{**FILE, "data": "$$"}]}, count=0)
            case("unsupported output count", 400, {**ref, "providerID": "google-fixture"},
                 data={"prompt": "square", "n": 2}, count=0)
            case("retry rate limit", data={"prompt": "not yet processed"}, count=2)
            case("no retry on ambiguous response", 502, data={"prompt": "already processed"})
            case("bad provider image", 502, data={"prompt": "malformed image"})
            case("asset fetch never repeats generation", 502, data={"prompt": "asset unavailable"}, count=2)

            def catalog_model():
                query = urlencode({"types": "image", "location[directory]": str(root)})
                reply = probe(port, "GET", "/api/model?" + query, "opencode", password=PASSWORD)
                require(reply["status"] == 200, f"cannot read image catalog: {reply!r}")
                return next((model for model in reply["body"]["data"]
                             if model["providerID"] == "zai" and model["id"] == "glm-image"), None)

            found = until(catalog_model, daemon.source + " bundled image model discovery", timeout=12)
            checks["bundled image discovery"] = {key: found[key] for key in ("providerID", "id", "type", "package")}
            sessions = probe(port, "GET", "/api/session", "opencode", password=PASSWORD)
            require(sessions["status"] == 200 and sessions["body"]["data"] == [], "stateless generation created a session")
            checks["no stored session"] = []
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 images", __doc__)
