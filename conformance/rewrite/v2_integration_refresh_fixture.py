"""Pair credential refresh, persistence, and remote sign-out with stock V2."""

from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
from threading import Event
import time
from urllib.parse import urlencode

from capture_v2_persistent_restart import require, until
from v2_bootstrap_fixture import initialize_repository, server
from v2_instruction_fixture import provider

CREDENTIAL = "/api/credential"
INTEGRATION = "/api/integration/fixture"
FALLBACK = "fixture"


def exercise_refresh(daemon, state, plugin, env, request):
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    log, gate = state / "oauth-callbacks", state / "refresh-release"
    env.update(FIXTURE_REFRESH_LOG=str(log), FIXTURE_REFRESH_GATE=str(gate))
    global_config = Path(env["XDG_CONFIG_HOME"]) / "opencode"
    global_config.mkdir(parents=True, exist_ok=True)
    checks, observed = {}, []

    def call(label, method, path, expected, body=None):
        reply = request(port, method, path, body)
        require(reply["status"] == expected, f"{label}: expected {expected}, got {reply!r}")
        return reply.get("body")

    def ready(path=INTEGRATION):
        def available():
            reply = request(port, route=path)
            require(reply["status"] in (200, 404), f"unexpected refresh connector discovery: {reply!r}")
            if reply["status"] == 200:
                return any(row.get("id") == "refreshable" for row in reply["body"]["data"]["methods"])
            return False
        until(available, "refresh connector activation")

    def callbacks():
        return log.read_text().splitlines() if log.exists() else []

    def seed(scenario, expires, method="refreshable"):
        id = "cred_fixture_" + scenario
        entry = call(scenario + "-create", "POST", CREDENTIAL, 200, {
            "id": id, "integrationID": "fixture", "label": scenario,
            "value": {"type": "oauth", "methodID": method, "access": "fixture-access-" + scenario,
                      "refresh": "fixture-initial-refresh", "expires": expires, "metadata": {"scenario": scenario}},
        })["data"]
        require(entry["id"] == id and entry["active"], f"credential selection failed: {entry!r}")
        return id

    def rows():
        return call("read-credentials", "GET", CREDENTIAL, 200)["data"]

    def open_session(name):
        id = "ses_refresh_" + name
        call("create-session", "POST", "/api/session", 200, {"id": id})
        return "/api/session/" + id + "/generate"

    def generate(path):
        return call("generate", "POST", path, 200, {"prompt": "Check selected bearer credential."})["data"]["text"]

    def generate_with(name, access):
        before = len(observed)
        checks[name] = generate(open_session(name))
        require(observed[before:] == ["Bearer " + access], f"{name}: wrong authorization {observed[before:]!r}")

    def remove(id):
        call("remove", "DELETE", CREDENTIAL + "/" + id, 204)
        require(all(row["id"] != id for row in rows()), f"credential still exists after removal: {id}")

    with provider(Event(), Event(), Event(), Event(), authorization=observed) as (config, _, _):
        config["plugins"] = [{"package": str(plugin)}]
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
        with server(daemon, state, workspace, env) as (port, _, _):
            ready()
            normal = seed("normal", int(time.time() * 1000) + 60_000)
            first, second = open_session("first"), open_session("second")
            with ThreadPoolExecutor(max_workers=2) as pool:
                checks["concurrent-result"] = list(pool.map(generate, (first, second)))
            require(callbacks() == ["refresh:normal"], f"expected one refresh, got {callbacks()!r}")
            require(observed == ["Bearer fixture-rotated"] * 2, f"unexpected rotated authorization: {observed!r}")
            saved = rows()
            require(len(saved) == 1 and saved[0]["id"] == normal and saved[0]["active"]
                    and saved[0]["value"]["refresh"] == "fixture-rotated-refresh", f"unexpected refresh storage: {saved!r}")
            checks["rotated"] = saved

        with server(daemon, state, workspace, env) as (port, _, _):
            ready()
            generate_with("restart-with-rotation", "fixture-rotated")
            require(rows() == checks["rotated"], "refresh changed credential identity or value on restart")
            ready(INTEGRATION + "?" + urlencode({"location[directory]": str(global_config)}))
            remove(normal)
            require(callbacks() == ["refresh:normal", "revoke:normal:fixture-rotated"], "revocation used the stale token")
            generate_with("fallback-after-revoke", FALLBACK)

            immortal = seed("no-lifetime", 0)
            generate_with("no-lifetime", "fixture-access-no-lifetime")
            require(not any(line == "refresh:no-lifetime" for line in callbacks()), "unknown lifetime triggered refresh")
            remove(immortal)

            plain = seed("no-refresh-hook", 1, method="browser")
            generate_with("no-refresh-hook", "fixture-access-no-refresh-hook")
            require(not any(line == "refresh:no-refresh-hook" for line in callbacks()), "another method refreshed the token")
            remove(plain)

            remote = seed("remote-failure", 0)
            remove(remote)
            require("revoke:remote-failure:fixture-access-remote-failure" in callbacks(), "revoke failure did not run")
            generate_with("fallback-after-revoke-failure", FALLBACK)

            failed = seed("refresh-failure", 1)
            before = len(observed)
            previous = rows()
            failure = call("failed-refresh", "POST", open_session("failed"), 500, {"prompt": "Check refresh failure."})
            require(failure.get("_tag") == "UnknownError" and failure.get("ref", "").startswith("err_"),
                    f"unexpected refresh error: {failure!r}")
            require(rows() == previous and len(observed) == before, "refresh failure changed the credential or sent a model request")
            checks["failed-refresh"] = {**failure, "ref": "<error>"}
            remove(failed)

            removed = seed("removed", 1)
            path = open_session("remove_during_refresh")
            before = len(observed)
            with ThreadPoolExecutor(max_workers=1) as pool:
                in_flight = pool.submit(generate, path)
                try:
                    until(lambda: "refresh:removed" in callbacks(), "the held refresh callback")
                    remove(removed)
                finally:
                    gate.touch()
                checks["remove-during-refresh"] = in_flight.result(timeout=8)
            require(not rows(), "in-flight refresh restored the removed credential")
            require(observed[before:] == ["Bearer " + FALLBACK], "removed credential reached the model")
    checks["callbacks"] = callbacks()
    return {"refresh-" + name: value for name, value in checks.items()}
