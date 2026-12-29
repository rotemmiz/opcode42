#!/usr/bin/env python3
"""Verify V2 browser pairing and HTTP authentication against pinned OpenCode."""

import argparse
from contextlib import contextmanager, suppress
import http.client
from http.cookies import CookieError, SimpleCookie
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from released_server_transport_fixture import loopback_arguments, require_identity, require_listener_closed
from v2_bootstrap_fixture import CHALLENGE, HOST, INFO, UNAUTHORIZED, USER, credential
from v2_daemon import select_daemon


PAIR = "/api/pair"
CONNECT = "/auth/connect/"
MISSING_CODE = "A" * 22
TTL = 30 * 24 * 60 * 60
HTML = {"Accept": "text/html,application/xhtml+xml,application/json;q=0.9"}
EXPIRED = {"_tag": "UnauthorizedError", "message": "Pairing link expired or already used"}
EXPIRED_HTML = "This pairing link expired or was already used. Run `opencode pair` to get a new one."
COOKIE_ATTRIBUTES = {"path": "/", "httponly": True, "samesite": "lax", "max-age": str(TTL)}


class ContractMismatch(ValueError):
    pass


def request(port, method, path, headers=None):
    connection = http.client.HTTPConnection(HOST, port, timeout=4)
    try:
        connection.request(method, path, headers={"Accept": "application/json", **(headers or {})})
        response = connection.getresponse()
        raw = response.read(65537)
        if len(raw) > 65536:
            raise ContractMismatch("Unexpected response larger than the pairing fixture limit")
        media = response.headers.get_content_type() if response.getheader("Content-Type") else None
        try:
            body = json.loads(raw) if raw and media == "application/json" else raw.decode("utf-8") or None
        except (json.JSONDecodeError, UnicodeDecodeError):
            raise ContractMismatch("Pairing response included invalid JSON or UTF-8") from None
        result = {"status": response.status, "media_type": media, "body": body}
        for header in ("WWW-Authenticate", "Location"):
            if value := response.getheader(header):
                result[header.lower()] = value
        if cookies := response.headers.get_all("Set-Cookie"):
            result["set-cookie"] = cookies
        return result
    finally:
        connection.close()


def basic(secret, user=USER):
    return {"Authorization": "Basic " + credential(user, secret)}


@contextmanager
def launch(daemon, state, password):
    env = isolated_environment(state / "home")
    password_env = daemon.settings["password_env"]
    if password_env in env:
        raise ValueError("Daemon password variable conflicts with the private fixture environment")
    env[password_env] = password
    workspace = state / "workspace"
    workspace.mkdir()
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
        listener.bind((HOST, 0))
        port = listener.getsockname()[1]
    args = loopback_arguments(daemon.settings["arguments"], required_host=HOST)
    args[args.index("--port") + 1] = str(port)
    # Requests contain transient credentials. The fixture never retains daemon logs.
    with subprocess.Popen([daemon.binary, *args], cwd=workspace, env=env, stdin=subprocess.DEVNULL,
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True) as process:
        try:
            deadline = time.monotonic() + 15
            while process.poll() is None and time.monotonic() < deadline:
                try:
                    ready = request(port, "GET", INFO, basic(password))
                except (OSError, http.client.HTTPException):
                    time.sleep(0.05)
                    continue
                if ready["status"] == 503:
                    time.sleep(0.05)
                    continue
                if ready["status"] != 200 or not isinstance(ready["body"], dict):
                    raise ContractMismatch(f"Discovery did not return a JSON object (HTTP {ready['status']})")
                require_identity(ready["body"], process.pid, daemon.settings["version"], "Pairing fixture discovery")
                yield port, process.pid
                return
            raise ContractMismatch(f"Pairing fixture daemon did not become ready (exit {process.poll()})")
        finally:
            if process.poll() is None:
                with suppress(ProcessLookupError):
                    os.killpg(process.pid, signal.SIGTERM)
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    with suppress(ProcessLookupError):
                        os.killpg(process.pid, signal.SIGKILL)
                    process.wait(timeout=5)
            require_listener_closed((HOST, port))


def success(body, **headers):
    return {"status": 200, "media_type": "application/json", "body": body, **headers}


def unauthorized(body=UNAUTHORIZED, *, challenge=True, plain=False):
    result = {"status": 401, "media_type": "text/plain" if plain else "application/json", "body": body}
    if challenge:
        result["www-authenticate"] = CHALLENGE
    return result


def require_token(label, token, started):
    match = re.fullmatch(r"([0-9]{10})\.[A-Za-z0-9_-]{43}", token) if isinstance(token, str) else None
    if not match or not started + TTL <= int(match[1]) <= int(time.time()) + TTL:
        raise ContractMismatch(f"{label}: expected a signed session token with a 30-day lifetime")


class PairingFixture:
    def __init__(self, port, pid, version):
        self.port, self.pid, self.version = port, pid, version
        self.observations = {}

    def observe(self, label, method, path, headers=None, normalize=None):
        headers = headers or {}
        result = request(self.port, method, path, headers)
        extra = normalize(result) if normalize else None
        route, query_separator, _ = path.partition("?")
        if route.startswith(CONNECT):
            route = CONNECT + ("<missing-code>" if route.endswith(MISSING_CODE) else "<pair-code>")
        if query_separator:
            route += "?auth_token=<credential>"
        # Keep request shape useful without including any contents of auth headers.
        observed_headers = {key: value for key, value in headers.items() if key in {"Accept", "Sec-Fetch-Mode", "Origin"}}
        if "Origin" in observed_headers:
            observed_headers["Origin"] = re.sub(r":[0-9]+$", ":<port>" if observed_headers["Origin"].endswith(f":{self.port}")
                                                else ":<other-port>", observed_headers["Origin"])
        self.observations[label] = {
            "method": method, "path": route, "headers": observed_headers,
            "authorization_sent": "Authorization" in headers, "cookie_sent": "Cookie" in headers,
            "response": result,
        }
        return result, extra

    def check(self, label, method, path, expected, headers=None, normalize=None):
        actual, extra = self.observe(label, method, path, headers, normalize)
        if actual != expected:
            # Malformed responses might reflect request credentials. Drop them before reporting.
            self.observations.pop(label)
            raise ContractMismatch(f"{label}: expected HTTP {expected['status']} with the pinned response, got HTTP {actual['status']}")
        return extra

    def identify(self, label, headers=None, path=INFO):
        def normalize(response):
            if not isinstance(response.get("body"), dict):
                raise ContractMismatch(f"{label}: expected authenticated discovery JSON")
            require_identity(response["body"], self.pid, self.version, label)
            response["body"] = {"pid": "<launched-pid>", "version": "<launched-version>"}

        self.check(label, "GET", path, success({"pid": "<launched-pid>", "version": "<launched-version>"}), headers, normalize)

    def issue(self, label, headers=None):
        def normalize(response):
            body = response.get("body")
            code = body.get("code") if isinstance(body, dict) else None
            if not isinstance(code, str) or code == MISSING_CODE or not re.fullmatch(r"[A-Za-z0-9_-]{22}", code):
                raise ContractMismatch(f"{label}: expected a newly generated 128-bit base64url pairing code")
            body["code"] = "<pair-code>"
            return code

        return self.check(label, "POST", PAIR, success({"code": "<pair-code>", "expires_in": 300}), headers, normalize)

    def redeem(self, label, code, browser=False):
        started = int(time.time())

        def api_token(response):
            body = response.get("body")
            token = body.get("token") if isinstance(body, dict) else None
            require_token(label, token, started)
            body["token"] = "<session-token>"
            return token

        def browser_cookie(response):
            jar = SimpleCookie()
            name = f"opencode_session_{self.port}"
            cookies = response.get("set-cookie", [])
            if len(cookies) == 1:
                try:
                    jar.load(cookies[0])
                except CookieError:
                    raise ContractMismatch(f"{label}: expected a valid session cookie") from None
            if set(jar) != {name}:
                raise ContractMismatch(f"{label}: expected one port-scoped session cookie")
            cookie = jar[name]
            require_token(label, cookie.value, started)
            attributes = {key: value for key, value in cookie.items() if value}
            if "samesite" in attributes:
                attributes["samesite"] = attributes["samesite"].lower()
            response["set-cookie"] = {"name": "opencode_session_<port>", "value": "<session-token>", "attributes": attributes}
            return cookie.value

        if browser:
            expected = {"status": 302, "media_type": None, "body": None, "location": "/", "set-cookie": {
                "name": "opencode_session_<port>", "value": "<session-token>", "attributes": COOKIE_ATTRIBUTES,
            }}
            normalize, headers = browser_cookie, HTML
        else:
            expected, normalize, headers = success({"token": "<session-token>"}), api_token, None
        return self.check(label, "GET", CONNECT + code, expected, headers, normalize)

    def expired(self, label, code, browser=False):
        expected = unauthorized(EXPIRED_HTML if browser else EXPIRED, challenge=False, plain=browser)
        self.check(label, "GET", CONNECT + code, expected, HTML if browser else None)


def auth_query(*values):
    return INFO + "?" + urlencode([("auth_token", value) for value in values])


def protected(fixture, password):
    client_auth = basic(password)
    fixture.check("anonymous API", "GET", INFO, unauthorized())
    fixture.check("anonymous browser fetch", "GET", INFO, unauthorized(challenge=False), {"Sec-Fetch-Mode": "cors"})
    fixture.check("anonymous browser navigation", "GET", INFO, unauthorized(), {"Sec-Fetch-Mode": "navigate"})
    fixture.check("wrong Basic username", "GET", INFO, unauthorized(), basic(password, "wrong-user"))
    fixture.check("anonymous pair", "POST", PAIR, unauthorized())
    fixture.check("anonymous pair fetch", "POST", PAIR, unauthorized(challenge=False), {"Sec-Fetch-Mode": "same-origin"})
    fixture.identify("password Basic", client_auth)
    fixture.identify("password query", path=auth_query(credential(USER, password)))
    fixture.expired("missing JSON code", MISSING_CODE)
    fixture.expired("missing browser code", MISSING_CODE, browser=True)

    head_code = fixture.issue("issue code for HEAD", client_auth)
    fixture.check("HEAD consumes code like GET", "HEAD", CONNECT + head_code,
                  {"status": 200, "media_type": "application/json", "body": None})
    fixture.expired("GET after HEAD consumption", head_code)

    code = fixture.issue("issue code with password", client_auth)
    token = fixture.redeem("redeem JSON without credentials", code)
    fixture.expired("replay JSON code", code)
    fixture.identify("session Basic", basic(token))
    token_credential = credential(USER, token)
    invalid = credential(USER, "deliberately-invalid-fixture-credential")
    fixture.identify("session query", path=auth_query(token_credential))
    fixture.identify("valid query precedes invalid Basic", basic("invalid"), auth_query(token_credential))
    fixture.check("invalid query precedes valid Basic", "GET", auth_query(invalid), unauthorized(), client_auth)
    fixture.identify("empty query falls through to Basic", client_auth, auth_query(""))
    fixture.identify("first valid query wins", path=auth_query(token_credential, invalid))
    fixture.check("first invalid query wins", "GET", auth_query(invalid, token_credential), unauthorized())

    code = fixture.issue("issue code with session Basic", basic(token))
    cookie_token = fixture.redeem("redeem browser without credentials", code, browser=True)
    fixture.expired("replay browser code", code, browser=True)
    fixture.expired("browser code replay as JSON", code)
    port = fixture.port
    other_port = port + 1 if port < 65535 else port - 1
    cookie = {"Cookie": f"opencode_session_{port}={cookie_token}"}
    origin = {"Origin": f"http://{HOST}:{port}"}
    cross_port = {"Origin": f"http://{HOST}:{other_port}", "Sec-Fetch-Mode": "cors"}
    fixture.identify("session cookie without Origin", cookie)
    fixture.identify("session cookie same Origin host and port", {**cookie, **origin})
    fixture.identify("session cookie same host and port different scheme", {**cookie, "Origin": f"https://{HOST}:{port}"})
    fixture.check("session cookie cross-port Origin", "GET", INFO, unauthorized(challenge=False), {**cookie, **cross_port})
    fixture.check("session cookie different Origin host", "GET", INFO, unauthorized(), {**cookie, "Origin": f"http://localhost:{port}"})
    fixture.check("other port cookie name", "GET", INFO, unauthorized(), {"Cookie": f"opencode_session_{other_port}={cookie_token}"})
    fixture.identify("Basic independent of Origin", {**basic(token), **cross_port})
    fixture.identify("valid cookie after invalid query", {**cookie, **origin}, auth_query(invalid))


def collect(daemon, state):
    # The released CLI generates a password when none is supplied.
    password = "fixture:" + secrets.token_urlsafe(24)
    with launch(daemon, state, password) as (port, pid):
        fixture = PairingFixture(port, pid, daemon.settings["version"])
        protected(fixture, password)
    return {"protected": fixture.observations}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True, help="pinned OpenCode executable or platform archive")
    parser.add_argument("--candidate", type=Path, help="native V2 executable to pair against the oracle")
    parser.add_argument("--candidate-config", type=Path, help="native daemon launch settings")
    parser.add_argument("--output", type=Path, required=True, help="write observations with credentials redacted")
    args = parser.parse_args()
    if bool(args.candidate) != bool(args.candidate_config):
        parser.error("--candidate and --candidate-config must be supplied together")
    failures = []
    results = {}
    inputs = [("oracle", args.oracle, None)]
    if args.candidate:
        inputs.append(("candidate", args.candidate, args.candidate_config))
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-pairing-") as folder:
        root = Path(folder).resolve()
        for name, executable, config in inputs:
            try:
                daemon = select_daemon(executable, config, root)
                results[name] = {**daemon.evidence(), "observations": collect(daemon, root / name)}
            except (ValueError, RuntimeError, OSError, http.client.HTTPException, subprocess.TimeoutExpired) as error:
                # Network exception messages can include request data, so expose only fixture-owned reasons.
                reason = str(error) if isinstance(error, ContractMismatch) else type(error).__name__
                failures.append(f"{name}: {reason}")
    count = 0
    if not failures:
        oracle = results["oracle"]["observations"]
        count = sum(len(records) for records in oracle.values())
        if args.candidate:
            for mode, records in oracle.items():
                candidate = results["candidate"]["observations"][mode]
                for label in sorted(records.keys() | candidate.keys()):
                    if records.get(label) != candidate.get(label):
                        failures.append(f"{mode} / {label}: response does not match the released oracle")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "cases": count, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 pairing passed {count} {'paired' if args.candidate else 'pinned-release'} probes. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
