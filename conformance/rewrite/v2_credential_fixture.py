#!/usr/bin/env python3
"""Pair native credential selection, migration, and model requests with OpenCode."""

import argparse
from contextlib import ExitStack
import json
from pathlib import Path
import re
import tempfile
from threading import Event
import time
from urllib.parse import quote, urlencode

from capture import probe
from capture_v2_persistent_restart import require
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, initialize_repository, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream
from v2_instruction_fixture import provider


ROUTE = "/api/credential"
SESSION = "/api/session/ses_credential_fixture"
INTEGRATION = "fixture"
LEGACY = "legacy-fixture-key"
FIRST = "fixture-key-first"
SECOND = "fixture-key-second"
TOKEN = "fixture-token-access"


def payload(id, value, integration=INTEGRATION, **fields):
    return {"id": id, "integrationID": integration, "value": value, **fields}


def events(stream, *expected):
    actual = []
    deadline = time.monotonic() + 4
    for kind, integration, selected in expected:
        frame = stream.frame(deadline)
        while frame is None:
            frame = stream.frame(deadline)
        data = frame["data"]
        require(frame["type"] == "credential." + kind and
                data == {"integrationID": integration, "credentialID": selected} and
                "location" not in frame and "durable" not in frame, f"unexpected credential event {frame!r}")
        actual.append({"type": frame["type"], "data": data})
    return actual


def exercise(daemon, state):
    env = isolated_environment(state / "home")
    env.update(HTTP_PROXY="http://127.0.0.1:1", HTTPS_PROXY="http://127.0.0.1:1")
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    legacy_file = Path(env["XDG_DATA_HOME"]) / "opencode" / "auth.json"
    legacy_file.parent.mkdir(parents=True)
    legacy_file.write_text(json.dumps({"legacy-fixture/": {"type": "api", "key": LEGACY,
                                                           "metadata": {"source": "legacy"}}}))
    legacy_file.chmod(0o600)
    initial = legacy_file.read_bytes()
    result, authorization = {}, []
    legacy_id = None
    filter_query = urlencode([("types", "credential.updated"), ("types", "credential.switched")])

    def call(label, method, path, expected, body=None, *, actor=USER, record=True):
        reply = probe(port, method, path, actor, body, password=PASSWORD)
        require(reply["status"] == expected, f"{label}: expected {expected}, got {reply!r}")
        if record:
            result[label] = reply
        return reply.get("body")

    def listing(label):
        reply = call(label, "GET", ROUTE, 200, record=False)
        result[label] = json.loads(json.dumps(reply).replace(legacy_id, "<legacy-id>"))
        return reply["data"]

    def generate(label, expected_key):
        before = len(authorization)
        body = call(label, "POST", SESSION + "/generate", 200, {"prompt": "Verify credential selection."}, record=False)
        require(body["data"]["text"] == "Fixture response.", f"{label}: unexpected model response")
        observed = authorization[before:]
        require(observed == [f"Bearer {expected_key}"], f"{label}: wrong credential in model request")
        result[label] = {"request_authenticated": True, "text": body["data"]["text"]}

    with provider(Event(), Event(), Event(), Event(), authorization=authorization) as (config, _, _):
        config["policies"] = [{"action": "integration.connect", "resource": "blocked-fixture", "effect": "deny"}]
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
        with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
            call("unauthorized", "GET", ROUTE, 401, actor=None)
            call("create-unauthorized", "POST", ROUTE, 401, {"value": "invalid"}, actor=None)
            check = call("legacy", "GET", ROUTE, 200, record=False)["data"]
            require(len(check) == 1 and re.fullmatch(r"cred_[0-9a-f]{12}[0-9A-Za-z]{14}", check[0]["id"]), check)
            legacy_id = check[0]["id"]
            require(check[0] == {"id": legacy_id, "active": True, "integrationID": "legacy-fixture", "label": "API key",
                                 "value": {"type": "key", "key": LEGACY, "metadata": {"source": "legacy"}}}, check)
            listing("legacy-import")
            call("session", "POST", "/api/session", 200, {"id": SESSION.rsplit("/", 1)[1]}, record=False)
            generate("configured-key", "fixture")
            stream = Stream(stack, port, "credential events", query=filter_query)
            first = payload("first", {"type": "key", "key": FIRST, "metadata": {"marker": True}}, activate=False)
            second = payload("second", {"type": "key", "key": SECOND}, activate=False, label="Second")
            call("first", "POST", ROUTE, 200, first)
            result["first-events"] = events(stream, ("updated", INTEGRATION, "first"), ("switched", INTEGRATION, "first"))
            generate("first-over-config", FIRST)
            call("second", "POST", ROUTE, 200, second)
            result["second-events"] = events(stream, ("updated", INTEGRATION, "second"))
            generate("inactive-key-keeps-selection", FIRST)
            call("duplicate", "POST", ROUTE, 409, second)
            call("invalid-value", "POST", ROUTE, 400, payload("invalid", {"type": "api", "key": "invalid"}))
            call("invalid-update", "PATCH", ROUTE + "/first", 400, {})
            call("policy-denied", "POST", ROUTE, 400, payload("blocked", {"type": "key", "key": "invalid"}, "blocked-fixture"))
            call("activate-second", "POST", ROUTE + "/second/activate", 204)
            result["second-selected"] = events(stream, ("switched", INTEGRATION, "second"))
            generate("selected-key-changed", SECOND)
            call("rename-second", "PATCH", ROUTE + "/second", 204, {"label": "Saved label λ"})
            result["rename-event"] = events(stream, ("updated", INTEGRATION, "second"))
            call("rename-unchanged", "PATCH", ROUTE + "/second", 204, {"label": "Saved label λ"})
            call("activate-unchanged", "POST", ROUTE + "/second/activate", 204)
            call("delete-missing", "DELETE", ROUTE + "/missing", 204)
            call("activate-missing", "POST", ROUTE + "/missing/activate", 204)
            call("update-missing", "PATCH", ROUTE + "/missing", 204, {"label": "unused"})
            call("create-external", "POST", ROUTE, 200, payload(
                "external", {"type": "external", "methodID": "fixture-method", "metadata": {"ok": True}}, "external-fixture"))
            result["external-events"] = events(stream, ("updated", "external-fixture", "external"),
                                                ("switched", "external-fixture", "external"))
            call("create-token", "POST", ROUTE, 200, payload("token", {"type": "oauth", "methodID": "fixture-issuer",
                                                                     "access": TOKEN, "refresh": "fixture-refresh", "expires": 0}))
            result["token-events"] = events(stream, ("updated", INTEGRATION, "token"), ("switched", INTEGRATION, "token"))
            generate("selected-oauth-token", TOKEN)
            expected = listing("before-restart")
            database = Path(env["XDG_DATA_HOME"]) / ("opencode/opencode.db" if daemon.source == "pinned-release"
                                                    else "opcode42/opcode42.db")
            for path in (database, *database.parent.glob(database.name + "-*")):
                require(path.stat().st_mode & 0o077 == 0, f"credential database is not owner-only: {path.name}")

        with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
            require(listing("restarted") == expected, "credentials changed on restart")
            generate("token-survives-restart", TOKEN)
            stream = Stream(stack, port, "credential removal events", query=filter_query)
            call("delete-token", "DELETE", ROUTE + "/token", 204)
            result["fallback-events"] = events(stream, ("updated", INTEGRATION, "token"),
                                               ("switched", INTEGRATION, "second"))
            generate("fallback-key-used", SECOND)
            call("delete-legacy", "DELETE", ROUTE + "/" + quote(legacy_id, safe=""), 204)
            removed = events(stream, ("updated", "legacy-fixture", legacy_id), ("switched", "legacy-fixture", None))
            result["legacy-removed"] = json.loads(json.dumps(removed).replace(legacy_id, "<legacy-id>"))
            expected = listing("after-removal")
        with server(daemon, state, workspace, env) as (port, _, _):
            require(listing("removal-survives-restart") == expected, "legacy credential was imported again")
            generate("fallback-key-survives-restart", SECOND)

    require(legacy_file.read_bytes() == initial, "legacy credential file changed")
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("oracle", "candidate", "candidate-config", "output"):
        parser.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args()
    report = {}
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-credential-") as tmp:
        root = Path(tmp).resolve()
        for label, path, config in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            state = root / label
            state.mkdir()
            daemon = select_daemon(path, config, state)
            report[label] = {**daemon.evidence(), "checks": exercise(daemon, state)}
    stock, go = (report[label]["checks"] for label in ("oracle", "candidate"))
    failures = [f"{key}: stock {stock.get(key)!r}, Go {go.get(key)!r}"
                for key in sorted(stock.keys() | go.keys()) if stock.get(key) != go.get(key)]
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": failures}, indent=2) + "\n")
    if failures:
        raise SystemExit("\n".join(failures))
    print(f"V2 credentials passed {len(stock)} paired checks. Evidence: {args.output}")


if __name__ == "__main__":
    main()
