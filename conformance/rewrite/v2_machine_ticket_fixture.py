#!/usr/bin/env python3
"""Compare credential-free Machine file URLs against the pinned release."""

import base64
from hashlib import sha256
import hmac
from time import time
from urllib.parse import parse_qs, quote_plus, urlsplit

from capture import probe
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, pair_checks, server

TICKET = "/api/experimental/machine/file/ticket"
READ = "/api/experimental/machine/file/read"


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace = state / "workspace"
    workspace.mkdir()
    checks = {}

    def query(path):
        return "?path=" + quote_plus(path).replace("~", "%7E").replace("%2A", "*")

    def call(label, suffix, status, *, user=USER):
        response = probe(port, "POST", TICKET + suffix, user, password=PASSWORD)
        if response["status"] != status or response["media_type"] != "application/json":
            raise AssertionError(f"{label} returned HTTP {response['status']} ({response['media_type']})")
        if status != 200:
            checks[label] = {key: response.get(key) for key in ("status", "body", "www_authenticate")}
        return response["body"]

    def ticket(label, path, *, authenticated):
        before = int(time())
        suffix = query(path)
        result = call(label, suffix, 200, user=USER if authenticated else None)["data"]
        route = READ + suffix
        if not authenticated:
            if result != {"url": route}:
                raise AssertionError("An unprotected listener included a ticket or changed the path")
            checks[label] = result
            return
        url, marker, credential = result["url"].partition("&ticket=")
        supplied_path = parse_qs(urlsplit(url).query).get("path")
        if not marker or url != route or supplied_path != [path] or set(result) != {"expires", "url"}:
            raise AssertionError("A signed URL changed the requested path or response shape")
        seconds, signature = credential.split(".")
        expiry = int(seconds)
        if expiry not in range(before + 3600, int(time()) + 3601) or result["expires"] != expiry * 1000:
            raise AssertionError("A file ticket did not expire on the expected hour boundary")

        def signature_for(label, text):
            key = hmac.digest(PASSWORD.encode(), label, sha256)
            mac = hmac.digest(key, text.encode(), sha256)
            return base64.urlsafe_b64encode(mac).decode().rstrip("=")

        signed = signature_for(b"opencode-machine-file-v1", f"{seconds}\n{path}")
        if not hmac.compare_digest(signed, signature):
            raise AssertionError("A file ticket did not sign the exact path under the Machine file key")
        if hmac.compare_digest(signature_for(b"opencode-session-v1", seconds), signature):
            raise AssertionError("A file ticket also works as an API session credential")
        checks[label] = {"url": route, "lifetime_seconds": 3600, "valid_path_signature": True}

    path = "offline:/media/a λ~*+&.png"
    env["OPENCODE_FLAGS"] = "-machines"
    with server(daemon, state, workspace, env) as (port, _, _):
        call("disabled", query(path), 403)
        call("disabled query still validated", "", 400)

    env.pop("OPENCODE_FLAGS")
    env["OPENCODE_CONFIG_CONTENT"] = '{"experimental":{"machines":true}}'
    with server(daemon, state, workspace, env) as (port, _, _):
        call("authentication required", query(path), 401, user=None)
        call("missing path", "", 400)
        call("duplicate path", query(path) + "&path=other", 400)
        for invalid in ("/a", "local:/a", "GPU:/a", "gpu://host/a", "gpu:relative", "wrk_:/a", "gpu:/a\0"):
            call("reject " + repr(invalid), query(invalid), 400)
        for name, filename in (
            ("offline with escaped file", path),
            ("workspace", "wrk_Ez-9:/workspace/x"),
            ("home", "gpu:~/x"),
            ("windows drive", "win:C:/a"),
            ("windows share", r"win:\\host\share\a"),
        ):
            ticket(name, filename, authenticated=True)

    report = {**daemon.evidence(), "checks": checks}
    # Stock's serve command always sets a password. Go can explicitly run
    # without one on loopback, when the URL should omit the ticket entirely.
    if daemon.source == "candidate-executable":
        with server(daemon, state, workspace, env, password="") as (port, _, _):
            ticket("unprotected URL", path, authenticated=False)
        report["unprotected_url"] = checks.pop("unprotected URL")
    return report


if __name__ == "__main__":
    pair_checks(exercise, "V2 Machine file tickets", __doc__)
