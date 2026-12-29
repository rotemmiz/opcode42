#!/usr/bin/env python3
"""Compare Console allowance, budgets, and credential refresh with OpenCode 2.4.5."""

from contextlib import ExitStack
from datetime import datetime, timezone
import http.server
import json
from pathlib import Path
import sys
import time
from urllib.parse import urlsplit

sys.dont_write_bytecode = True

from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import loopback_http, pair_checks, prepare, request, server
from v2_mcp_fixture import scoped
from v2_session_reads_fixture import AUTH_REQUIRED, BASIC, response
from v2_session_write_fixture import post


ROUTE = "/api/experimental/usage/limits"
CREDENTIALS = "/api/credential"
DEVICE = "/api/integration/opencode/connect/oauth"
RESET = datetime(2026, 12, 13, 18, tzinfo=timezone.utc)
RESET_MS = int(RESET.timestamp() * 1000)

BUDGET = {
    "policyID": "fixture-policy", "ruleID": "budget-law", "limitDollars": 20.5, "spentDollars": 4.25,
    "scope": "each", "per": "model", "coverage": "models",
    "models": [{"providerID": "opencode", "modelID": "fixture", "name": "Model", "spentDollars": 4.25}],
    "vendors": [{"id": "vendor-1", "name": "Vendor"}], "picked": True, "shared": False,
    "inputPriceAtLeast": 3, "resetsAt": RESET.isoformat(),
}
EXPECTED_BUDGET = {
    "id": "budget-law", "limit": 20.5, "spent": 4.25, "scope": "each", "per": "model", "coverage": "models",
    "models": [{"providerID": "opencode", "modelID": "fixture", "name": "Model", "spent": 4.25}],
    "vendors": ["Vendor"], "picked": True, "shared": False, "inputPriceAtLeast": 3, "resetsAt": RESET_MS,
}
WINDOWS = {"rolling": 42.5, "weekly": 100, "monthly": 0}
METERS = {key: {"percent": value, "status": "rate-limited" if value == 100 else "ok", "resetsAt": RESET.isoformat()}
          for key, value in WINDOWS.items()}
EXPECTED_METERS = {key: {"percent": value, "limited": value == 100, "resetsAt": RESET_MS}
                   for key, value in WINDOWS.items()}


def exercise(daemon, state):
    env = isolated_environment(state)
    env.update({"HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1", "NO_PROXY": "127.0.0.1"})
    workspace, _, nested, *_ = prepare(state, env)
    checks, requests = {}, []
    behavior = {"budgets": (200, [BUDGET]), "allowance": (200, {"usage": METERS})}
    polls = []

    class Console(http.server.BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def reply(self, status, body):
            raw = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self):
            paths = {"/console/api/policies/current-budgets": ("budgets", "X-Org-Id"),
                     "/zen/go/v1/usage": ("allowance", "X-Opencode-Org-Id")}
            if match := paths.get(urlsplit(self.path).path):
                kind, header = match
                requests.append((kind, self.headers.get("Authorization"), header, self.headers.get(header)))
                self.reply(*behavior[kind])
            elif self.path == "/console/api/user":
                requests.append(("account", self.headers.get("Authorization")))
                self.reply(200, {"id": "account", "email": "viewer@example.invalid"})
            elif self.path == "/console/api/orgs":
                requests.append(("organizations", self.headers.get("Authorization")))
                self.reply(200, [{"id": "unselected-org", "name": "A different org"},
                                 {"id": "fixture-org", "name": "Fixture Org"}])
            else:
                self.reply(404, {})

        def do_POST(self):
            payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            if self.path == "/console/auth/device/code":
                requests.append(("device start", payload))
                self.reply(200, {"device_code": "fixture-device", "user_code": "FIXTURE",
                                 "verification_uri_complete": "verify?user_code=FIXTURE", "interval": 0.03,
                                 "expires_in": 600})
                return
            if self.path != "/console/auth/device/token":
                self.reply(404, {})
                return
            if payload.get("grant_type") == "urn:ietf:params:oauth:grant-type:device_code":
                polls.append(payload)
                if behavior.get("device_declined"):
                    self.reply(400, {"error": "access_denied"})
                elif len(polls) == 1:
                    self.reply(400, {"error": "authorization_pending"})
                else:
                    self.reply(200, {"access_token": "device-access", "refresh_token": "device-refresh",
                                     "expires_in": 3600, "org_id": "fixture-org"})
                return
            requests.append(("refresh", payload))
            if payload.get("refresh_token") == "rejected-refresh":
                self.reply(400, {"error": "invalid_grant"})
                return
            self.reply(200, {"access_token": "rotated-access", "refresh_token": "rotated-refresh", "expires_in": 3600,
                             "org_id": "fixture-org"})

    def check(label, actual, expected):
        if actual != expected:
            raise ValueError(f"{daemon.source} {label}: expected {expected!r}, received {actual!r}")
        checks[label] = actual

    def create(id, value):
        reply = post(port, CREDENTIALS, {"id": id, "integrationID": "opencode", "value": value})
        check("create " + id, reply["status"], 200)

    def usage(label, expected, directory=workspace):
        reply = request(port, scoped(ROUTE, directory), BASIC)
        check(label, reply, response({"location": {"directory": str(directory)}, "data": expected}))
        checks[label]["body"]["location"]["directory"] = "<scope>"
        if expected is not None:
            reply["body"]["data"]["workspace"]["usageURL"] = reply["body"]["data"]["workspace"]["usageURL"].replace(origin, "<console>")

    def observed(label, token, organization, *, refresh=False):
        expected = [("allowance", "Bearer " + token, "X-Opencode-Org-Id", organization),
                    ("budgets", "Bearer " + token, "X-Org-Id", organization)]
        if refresh:
            expected.append(("refresh", {"grant_type": "refresh_token", "refresh_token": "initial-refresh",
                                         "client_id": "opencode-cli"}))
        check(label, sorted(requests), sorted(expected))
        requests.clear()

    def device_result(attempt):
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            outcome = request(port, scoped(f"{DEVICE}/{attempt}", nested), BASIC)
            result = outcome.get("body", {}).get("data", {})
            if result.get("status") != "pending":
                return result
            time.sleep(0.04)
        raise ValueError("device sign-in did not finish")

    with loopback_http(Console) as origin, ExitStack() as servers:
        port, _, _ = servers.enter_context(server(daemon, state, workspace, env))
        check("authentication", request(port, ROUTE), AUTH_REQUIRED)
        usage("signed out", None)
        missing = state / "absent"
        reply = request(port, scoped(ROUTE, missing), BASIC)
        check("missing scope", reply["status"], 404)
        check("invalid query", request(port, ROUTE + "?location=invalid", BASIC)["status"], 400)

        create("usage_unscoped", {"type": "key", "key": "unscoped", "metadata": {"server": origin + "/console"}})
        usage("key without workspace", None)
        check("no upstream usage without workspace", requests[:], [])

        metadata = {"server": origin + "/console", "orgID": "fixture-org", "orgName": "Fixture Org"}
        create("usage_member", {"type": "key", "key": "fixture-key", "metadata": metadata})
        organization = {"id": "fixture-org", "name": "Fixture Org",
                        "usageURL": origin + "/console/fixture-org/activity/overview"}
        usage("allowance and budgets", {"workspace": organization, "go": EXPECTED_METERS, "budgets": [EXPECTED_BUDGET]}, nested)
        observed("selected key headers", "fixture-key", "fixture-org")

        behavior.update(budgets=(403, {}), allowance=(403, {}))
        usage("no allowance or budgets", {"workspace": organization, "budgets": []})
        observed("403 requests", "fixture-key", "fixture-org")

        behavior.update(budgets=(502, {}), allowance=(403, {}))
        problem = request(port, ROUTE, BASIC)
        detail = problem.get("body", {})
        check("upstream status", problem["status"], 503)
        check("upstream tag", {k: detail.get(k) for k in ("_tag", "service")},
              {"_tag": "ServiceUnavailableError", "service": "opencode"})
        if not detail.get("message", "").startswith("OpenCode Console budgets are unavailable:"):
            raise ValueError(problem)
        checks["upstream error"] = detail["message"].replace(origin, "<console>")
        requests.clear()

        behavior.update(budgets=(200, []), allowance=(200, {"usage": METERS}))
        create("usage_oauth", {"type": "oauth", "methodID": "device", "access": "initial-access", "refresh": "initial-refresh",
                              "expires": 1, "metadata": metadata})
        usage("refreshed console credential", {"workspace": organization, "go": EXPECTED_METERS, "budgets": []})
        observed("refresh and usage headers", "rotated-access", "fixture-org", refresh=True)
        usage("rotation reused", {"workspace": organization, "go": EXPECTED_METERS, "budgets": []})
        observed("rotated token retained", "rotated-access", "fixture-org")

        create("usage_expired", {"type": "oauth", "methodID": "device", "access": "expired-access",
                                 "refresh": "rejected-refresh", "expires": 1, "metadata": metadata})
        check("refresh rejected", request(port, ROUTE, BASIC), response({
            "_tag": "ServiceUnavailableError", "service": "opencode",
            "message": "Reconnect OpenCode Console to continue.",
        }, 503))
        check("rejected credential reached no meters", requests[:], [
            ("refresh", {"grant_type": "refresh_token", "refresh_token": "rejected-refresh", "client_id": "opencode-cli"}),
        ])
        requests.clear()

        started = post(port, scoped(DEVICE, nested), {"methodID": "device", "answer": {"server": origin + "/console/"}})
        check("device sign-in status", started["status"], 200)
        flow = started["body"]["data"]
        attempt = flow["attemptID"]
        check("device authorization", {key: flow[key] for key in ("mode", "url", "instructions")}, {
            "mode": "auto", "url": origin + "/console/verify?user_code=FIXTURE", "instructions": "Enter code: FIXTURE",
        })
        checks["device authorization"]["url"] = checks["device authorization"]["url"].replace(origin, "<console>")
        check("device completed", device_result(attempt).get("status"), "complete")
        check("started and looked up authorized account", sorted(requests), [
            ("account", "Bearer device-access"),
            ("device start", {"client_id": "opencode-cli", "supports_org_scope": True}),
            ("organizations", "Bearer device-access"),
        ])
        check("polled past authorization pending", polls, [{
            "grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": "fixture-device",
            "client_id": "opencode-cli",
        }] * 2)
        credentials = request(port, CREDENTIALS, BASIC)["body"]["data"]
        chosen = next(entry for entry in credentials if entry.get("active") and entry["integrationID"] == "opencode")
        check("device credential label", chosen["label"], "Fixture Org")
        value = chosen["value"]
        check("device access saved", value["access"], "device-access")
        check("device workspace saved", {k: value["metadata"].get(k) for k in ("accountID", "email", "orgID", "orgName")},
              {"accountID": "account", "email": "viewer@example.invalid", "orgID": "fixture-org", "orgName": "Fixture Org"})
        requests.clear()
        usage("new sign-in supplies usage", {"workspace": organization, "go": EXPECTED_METERS, "budgets": []})
        observed("device sign-in headers", "device-access", "fixture-org")

        behavior["device_declined"] = True
        declined = post(port, scoped(DEVICE, nested), {"methodID": "device", "answer": {"server": origin + "/console"}})
        check("declined sign-in admitted", declined["status"], 200)
        result = device_result(declined["body"]["data"]["attemptID"])
        check("declined sign-in", [result.get("status"), result.get("message")],
              ["failed", "Device authorization failed: access_denied"])
        check("decline read no account", requests[:], [
            ("device start", {"client_id": "opencode-cli", "supports_org_scope": True}),
        ])
        requests.clear()
        servers.close()
        port, _, _ = servers.enter_context(server(daemon, state, workspace, env))
        usage("selected device credential survives restart", {"workspace": organization, "go": EXPECTED_METERS, "budgets": []})
        observed("headers after restart", "device-access", "fixture-org")

    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 usage limits", __doc__)
