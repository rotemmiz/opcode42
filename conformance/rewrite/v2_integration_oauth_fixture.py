"""OAuth lifecycle and credential use against the same upstream Promise plugin."""

from concurrent.futures import ThreadPoolExecutor
import json
import re
from threading import Event
from urllib.parse import urlencode

from capture_v2_persistent_restart import require, until
from v2_bootstrap_fixture import USER, initialize_repository, server
from v2_instruction_fixture import provider


def exercise_oauth(daemon, state, plugin, env, request):
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    nested = workspace / "another workspace"
    nested.mkdir()
    scope = "?" + urlencode({"location[directory]": str(nested)})
    manual_started, manual_gate, browser_gate = (state / name for name in ("manual-started", "manual-go", "browser-go"))
    env.update(FIXTURE_OAUTH_MANUAL_STARTED=str(manual_started), FIXTURE_OAUTH_MANUAL_GATE=str(manual_gate),
               FIXTURE_OAUTH_BROWSER_GATE=str(browser_gate))
    base = "/api/integration/fixture"
    route = base + "/connect/oauth"
    session = "/api/session/ses_oauth_fixture"
    checks, ids, times, observed = {}, {}, {}, []

    def normalize(value):
        if isinstance(value, list):
            return [normalize(item) for item in value]
        if isinstance(value, dict):
            return {key: normalize(item) for key, item in value.items()}
        if isinstance(value, str):
            for id, alias in ids.items():
                value = value.replace(id, alias)
            return value.replace(str(workspace), "<workspace>")
        return value

    def call(label, method, path, expected, payload=None, *, user=USER, record=True):
        reply = request(port, method, path, payload, user)
        require(reply["status"] == expected, f"{label}: expected {expected}, got {reply!r}")
        if expected == 500:
            ref = reply.get("body", {}).get("ref", "")
            require(re.fullmatch(r"err_[0-9a-f]{8}", ref), f"unexpected error reference: {reply!r}")
            ids[ref] = "<error>"
        if record:
            checks[label] = normalize(reply)
        return reply.get("body")

    def ready(path=base):
        def available():
            reply = request(port, route=path)
            require(reply["status"] in (200, 404), f"unexpected OAuth discovery: {reply!r}")
            if reply["status"] == 200:
                entry = reply["body"]["data"]
                if entry["name"] == "Fixture" and any(method.get("id") == "code" for method in entry["methods"]):
                    return reply["body"]
            return None
        return until(available, "OAuth plugin registration")

    def start(case_name, method, **payload):
        body = call(case_name, "POST", route, 200, {"methodID": method, **payload}, record=False)
        data = body["data"]
        attempt = data["attemptID"]
        require(re.fullmatch(r"con_[0-9a-f]{12}[A-Za-z0-9]{14}", attempt), f"invalid OAuth attempt ID: {body!r}")
        clock = data["time"]
        duration = clock["expires"] - clock["created"]
        require(clock.keys() == {"created", "expires"} and
                (0 < duration <= 300 if method == "expiry" else duration == 600_000),
                f"unexpected authorization window: {clock!r}")
        ids[attempt] = f"<{case_name}>"
        times[case_name] = clock
        data["time"] = "short" if method == "expiry" else "default"
        checks[case_name + "-start"] = normalize(body)
        return route + "/" + attempt

    def status(label, path, expected, message=None, timeout=5):
        def settled():
            body = call(label, "GET", path, 200, record=False)
            data = body["data"]
            if data["status"] == "pending" and expected != "pending":
                return None
            require(data == {"status": expected, "time": times[label],
                             **({"message": message} if message is not None else {})},
                    f"{label}: unexpected status {body!r}")
            data["time"] = "same-as-start"
            return body
        checks[label + "-" + expected] = normalize(until(settled, f"{label} {expected}", timeout=timeout))

    def generate(label, method):
        before = len(observed)
        result = call(label, "POST", session + "/generate", 200, {"prompt": "Check OAuth selection."}, record=False)
        require(observed[before:] == ["Bearer fixture-access-" + method], f"{label}: incorrect OAuth token")
        checks[label] = result["data"]["text"]

    with provider(Event(), Event(), Event(), Event(), authorization=observed) as (config, _, _):
        config["providers"]["fixture"]["name"] = "Fixture"
        config.update(plugins=[{"package": str(plugin)}],
                      policies=[{"action": "integration.connect", "resource": "xai", "effect": "deny"}])
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
        with server(daemon, state, workspace, env) as (port, _, _):
            checks["discovery"] = normalize(ready())
            ready(base + scope)
            call("unauthenticated", "POST", route, 401, {"methodID": "code"}, user=None)
            call("policy", "POST", "/api/integration/xai/connect/oauth", 400, {"methodID": "device"})
            call("unknown-method", "POST", route, 500, {"methodID": "absent"})
            call("unknown-integration", "POST", "/api/integration/absent/connect/oauth", 500, {"methodID": "code"})
            call("invalid-form", "POST", route, 400, {"methodID": "code"})
            call("authorize-rejected", "POST", route, 500, {"methodID": "code", "answer": {"tenant": "rejected"}})
            manual = start("manual", "code", answer={"tenant": "sample"})
            status("manual", manual, "pending")
            call("wrong-location-status", "GET", manual + scope, 404)
            call("wrong-location-cancel", "DELETE", manual + scope, 204)
            call("missing-code", "POST", manual + "/complete", 400, {})
            call("complete", "POST", manual + "/complete", 204, {"code": "accepted"})
            status("manual", manual, "complete")
            call("replay-complete", "POST", manual + "/complete", 204, {"code": "accepted"})
            call("create-session", "POST", "/api/session", 200, {"id": session.rsplit("/", 1)[1]}, record=False)
            generate("model-with-code-token", "code")

            rejected = start("rejected", "code", answer={"tenant": "sample"})
            call("callback-rejected", "POST", rejected + "/complete", 500, {"code": "rejected"})
            status("rejected", rejected, "failed", "Fixture code rejected")

            paste = start("paste", "paste", label="Pasted sign-in", answer={"ignored": "no-form"})
            call("paste-rejected", "POST", paste + "/complete", 400, {"code": "invalid-paste"})
            status("paste", paste, "pending")
            call("paste-accepted", "POST", paste + "/complete", 204, {"code": "https://example.invalid/redirect?code=fixture"})
            status("paste", paste, "complete")

            browser = start("browser", "browser")
            call("browser-has-no-paste", "POST", browser + "/complete", 500, {"code": "unexpected"})
            status("browser", browser, "pending")
            browser_gate.touch()
            status("browser", browser, "complete")

            once = start("once", "once")
            with ThreadPoolExecutor(max_workers=1) as pool:
                finish = pool.submit(call, "callback-first", "POST", once + "/complete", 204, {"code": "first"})
                try:
                    until(manual_started.is_file, "the first OAuth completion")
                    call("callback-concurrent", "POST", once + "/complete", 500, {"code": "second"})
                finally:
                    manual_gate.touch()
                finish.result(timeout=6)
            status("once", once, "complete")
            generate("model-with-selected-token", "once")

            manual_started.unlink()
            manual_gate.unlink()
            running = start("running", "once")
            with ThreadPoolExecutor(max_workers=1) as pool:
                finish = pool.submit(call, "complete-cancelled-callback", "POST",
                                     running + "/complete", 204, {"code": "accepted"})
                try:
                    until(manual_started.is_file, "the running callback before cancellation")
                    call("cancel-running", "DELETE", running, 204)
                    call("status-after-cancelling-running", "GET", running, 404)
                finally:
                    manual_gate.touch()
                finish.result(timeout=6)

            cancelled = start("cancelled", "paste")
            call("cancel", "DELETE", cancelled, 204)
            call("status-after-cancel", "GET", cancelled, 404)
            call("complete-after-cancel", "POST", cancelled + "/complete", 404, {"code": "anything"})
            expired = start("expired", "expiry")
            status("expired", expired, "expired", timeout=40)
            call("complete-after-expiry", "POST", expired + "/complete", 204, {"code": "anything"})

            saved = call("saved", "GET", "/api/credential", 200, record=False)
            expected = [("code", "Fixture sample"), ("paste", "Pasted sign-in"),
                        ("browser", "Fixture"), ("once", "Fixture 2")]
            require([(item["value"]["methodID"], item["label"]) for item in saved["data"]] == expected,
                    f"OAuth credentials duplicated or lost: {saved!r}")
            for item in saved["data"]:
                ids[item["id"]] = "<credential-" + item["value"]["methodID"] + ">"
            checks["saved"] = normalize(saved)
            call("connections", "GET", base, 200)
            require("fixture-refresh-" not in json.dumps(checks["connections"]), "catalog leaked an OAuth refresh token")

        with server(daemon, state, workspace, env) as (port, _, _):
            ready()
            call("restart-old-attempt", "GET", manual, 404)
            call("restart-connections", "GET", base, 200)
            generate("restart-with-selected-token", "once")
    return {"oauth-" + name: value for name, value in checks.items()}
