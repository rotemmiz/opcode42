#!/usr/bin/env python3
"""Pair V2 voice discovery and all broker transports with stock OpenCode."""

from datetime import datetime, timedelta
from email import policy
from email.parser import BytesParser
import json
import sys
from urllib.parse import urlsplit

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_v2_persistent_restart import until
from loopback_tls_fixture import loopback_tls_proxy
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import FixtureHTTPHandler, PASSWORD, USER, loopback_http, pair_checks, prepare, server
from v2_mcp_fixture import scoped

BASE = "/api/experimental/voice"
MODELS, SESSION = BASE + "/models", BASE + "/session"
HOSTS = ("api.openai.com", "api.x.ai", "generativelanguage.googleapis.com", "opencode.ai")
LIVE = "gpt-live-1.1"
REALTIME = "gpt-realtime-2.1"
GROK = "grok-voice-3.0"
GEMINI = "gemini-3.8-live"
OFFER = "v=0\r\no=fixture-offer\r\n"
ANSWER = "v=0\r\no=fixture-answer\r\n"


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, linked, *_ = prepare(state, env)
    (linked / "opencode.json").write_text('{"providers":{"openai":{"activation":"disabled"}}}')
    env["OPENCODE_CONFIG_CONTENT"] = json.dumps({"providers": {
        "openai": {"models": {LIVE: {"name": "Lab GPT-Live"}, "gpt-realtime-1.5": {"disabled": True}}},
    }})
    checks, requests, console_requests = {}, [], []
    names = {}

    class VoiceProvider(FixtureHTTPHandler):
        def do_POST(self):
            host = self.headers["Host"]
            route = urlsplit(self.path)
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            content_type = self.headers["Content-Type"]
            request_headers = {key.lower(): self.headers[key] for key in
                               ("Authorization", "X-Goog-Api-Key", "X-Opencode-Org-Id") if self.headers.get(key)}
            if content_type.startswith("multipart/form-data;"):
                multipart = BytesParser(policy=policy.default).parsebytes(
                    f"Content-Type: {content_type}\r\n\r\n".encode() + raw)
                fields = {part.get_param("name", header="content-disposition"): part.get_content()
                          for part in multipart.iter_parts()}
                body = {"sdp": fields["sdp"], "session": json.loads(fields["session"])}
            else:
                body = json.loads(raw)
            if "newSessionExpireTime" in body:
                start = datetime.fromisoformat(body["newSessionExpireTime"].replace("Z", "+00:00"))
                expires = datetime.fromisoformat(body["expireTime"].replace("Z", "+00:00"))
                if expires - start != timedelta(minutes=29):
                    raise ValueError("Gemini token expiration times have the wrong interval")
                body["expireTime"], body["newSessionExpireTime"] = "<token deadline>", "<connect deadline>"
            requests.append({"host": host, "route": route.path, "query": route.query,
                             "headers": request_headers, "body": body})
            if route.path.endswith("/live/sessions"):
                offer = body["transport"]["sdp"]
                if offer == "bad offer":
                    return self.reply(400, {"error": {"message": "Fixture SDP rejected", "code": "invalid_request_error"}})
                if offer == "upstream unavailable":
                    return self.reply(503, {"error": {"message": "Fixture backend unavailable"}})
                if offer == "unusable reply":
                    return self.reply(200, {"transport": {"type": "webrtc"}})
                return self.reply(200, {"transport": {"sdp": ANSWER}})
            if route.path.endswith("/realtime/calls"):
                return self.reply(200, ANSWER.encode(), "application/sdp")
            if route.path.endswith("/realtime/client_secrets"):
                return self.reply(200, {"value": "fixture-" + host, "expires_at": 1800000000})
            if route.path == "/v1beta/auth_tokens":
                return self.reply(200, {"name": "auth_tokens/fixture-gemini"})
            self.reply(404, {})

    class Console(FixtureHTTPHandler):
        def do_GET(self):
            console_requests.append((self.path, self.headers.get("Authorization"), self.headers.get("X-Org-Id")))
            if self.path != "/console/api/v2/config":
                return self.reply(404, {})
            self.reply(200, {"providers": {"opencode": {"models": {
                LIVE: {"name": "Workspace GPT-Live", "settings": {"baseURL": "https://opencode.ai/voice-fixture/v1"}},
                "gpt-live-1": {"disabled": True},
            }}}})

    def call(label, method, route, *, body=None, status=200, auth=USER, record=True):
        reply = probe(port, method, route, auth, body, password=PASSWORD)
        if reply["status"] != status:
            raise ValueError(f"{daemon.source} {label}: expected status {status}, got {reply!r}")
        if record:
            checks[label] = normalize(reply, names)
        return (reply.get("body") or {}).get("data")

    def catalog(label, expected_provider=None, expected_default=None, expected_name=None):
        if expected_provider is not None:
            def available():
                actual = call("poll models", "GET", MODELS, record=False)
                return any(row["provider"] == expected_provider and row["available"]
                           and (expected_name is None or row["name"] == expected_name) for row in actual["models"])

            until(available, f"{daemon.source} {expected_provider} voice models ready")
        result = call(label, "GET", MODELS)
        if result.get("default") != expected_default:
            raise ValueError(f"{daemon.source} unexpected default in {result!r}")
        return result

    def save(identifier, provider_id, value, activate=True):
        call("save " + identifier, "POST", "/api/credential", record=False, body={
            "id": identifier, "integrationID": provider_id, "activate": activate, "value": value,
        })

    def start(label, model, transport, session=None, status=200, *, record=True):
        body = {"model": model, "transport": transport}
        if session is not None:
            body["session"] = session
        return call(label, "POST", SESSION, status=status, body=body, record=record)

    rtc, ws = {"type": "webrtc", "sdp": OFFER, "dcid": 4}, {"type": "websocket"}
    with loopback_tls_proxy(state, HOSTS, VoiceProvider) as proxy, loopback_http(Console) as console:
        env.update(proxy)
        with server(daemon, state, workspace, env) as (port, _, _):
            call("list authentication", "GET", MODELS, status=401, auth=None)
            call("session authentication", "POST", SESSION, status=401, auth=None, body={"model": LIVE, "transport": rtc})
            initial = catalog("catalog without credentials")
            if not initial["models"] or any(item["available"] for item in initial["models"]):
                raise ValueError("Unauthenticated providers should have unavailable catalog entries")
            checks["catalog excludes retired and translation-only models"] = not any(
                item["model"] in ("gpt-realtime-mini", "gpt-realtime-translate", "gemini-3.5-live-translate-preview")
                for item in initial["models"])
            call("missing model", "POST", SESSION, status=400, body={"transport": rtc})
            call("missing SDP", "POST", SESSION, status=400, body={"model": LIVE, "transport": {"type": "webrtc"}})
            call("invalid transport", "POST", SESSION, status=400, body={"model": LIVE, "transport": {"type": "udp"}})
            start("unsupported model", "unlisted-voice", rtc, status=400)
            for model, transport in ((LIVE, rtc), (REALTIME, ws), (GROK, ws), (GEMINI, ws)):
                start("missing access " + model, model, transport, status=503)
            save("voice-chatgpt", "openai", {"type": "oauth", "methodID": "chatgpt-browser",
                 "access": "fixture-chatgpt", "refresh": "fixture-refresh", "expires": 0})
            start("ChatGPT sign-in is not a provider API key", LIVE, rtc, status=503)
            save("voice-console", "opencode", {"type": "oauth", "methodID": "device", "access": "fixture-console",
                 "refresh": "fixture-refresh", "expires": 0,
                 "metadata": {"server": console + "/console", "orgID": "fixture-workspace"}})
            catalog("Console fallback", "opencode", LIVE, "Workspace GPT-Live")
            start("hosted live", LIVE, rtc, {"voice": "marin", "model": "caller-override"})
            start("Console workspace disabled model", "gpt-live-1", rtc, status=400)
            start("Console sign-in is not an OpenAI realtime key", REALTIME, ws, status=503)

            save("voice-openai", "openai", {"type": "key", "key": "fixture-openai"}, activate=False)
            catalog("active ChatGPT restricts the OpenAI model catalog")
            call("activate OpenAI key", "POST", "/api/credential/voice-openai/activate", status=204, record=False)
            save("voice-xai", "xai", {"type": "key", "key": "fixture-xai"})
            save("voice-google", "google", {"type": "key", "key": "fixture-google"})
            direct = catalog("direct provider catalog", "openai", LIVE, "Lab GPT-Live")
            if any(row["model"] == "gpt-realtime-1.5" or row["provider"] == "opencode" for row in direct["models"]):
                raise ValueError(f"{daemon.source}: unwanted models in direct catalog {direct!r}")
            call("catalog uses global config", "GET", scoped(MODELS, linked))
            start("direct live", LIVE, rtc, {"voice": "marin"})
            start("direct realtime WebRTC", REALTIME, rtc, {"type": "realtime", "instructions": "Brief."})
            start("direct realtime WebSocket", REALTIME, ws, {"type": "realtime", "voice": "ash"})
            start("grok WebSocket", GROK, ws, {"voice": "ara"})
            gemini = start("gemini WebSocket", GEMINI, ws,
                           {"generationConfig": {"responseModalities": ["AUDIO"]}}, record=False)["transport"]
            if not isinstance(gemini["expiresAt"], int):
                raise ValueError("Gemini returned an invalid connect deadline")
            checks["gemini WebSocket"] = {**gemini, "expiresAt": "<connect deadline>"}
            start("unsupported live WebSocket", LIVE, ws, status=400)
            start("unsupported grok WebRTC", GROK, rtc, status=400)
            start("unsupported gemini WebRTC", GEMINI, rtc, status=400)
            for label, offer, status in (("provider validation failure", "bad offer", 400),
                                         ("provider unavailable", "upstream unavailable", 503),
                                         ("invalid provider response", "unusable reply", 503)):
                start(label, LIVE, {**rtc, "sdp": offer}, status=status)
            call("remove xAI key", "DELETE", "/api/credential/voice-xai", status=204, record=False)
            call("remove Google key", "DELETE", "/api/credential/voice-google", status=204, record=False)

        env.update(XAI_API_KEY="fixture-env-xai", GEMINI_API_KEY="fixture-env-gemini")
        with server(daemon, state, workspace, env) as (port, _, _):
            catalog("environment credential catalog", "openai", LIVE, "Lab GPT-Live")
            start("environment xAI key", GROK, ws)
            start("environment Google key", GEMINI, ws, record=False)
    checks["console workspace credential used"] = any(
        path == "/console/api/v2/config" and key == "Bearer fixture-console" and org == "fixture-workspace"
        for path, key, org in console_requests)
    checks["provider requests"] = requests
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 voice", __doc__)
