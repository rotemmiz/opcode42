#!/usr/bin/env python3
"""Capture Android push from pinned OpenCode or use 'pair' to compare Go over HTTPS."""

import argparse
import base64
from contextlib import contextmanager
import json
import queue
import ssl
import subprocess
import sys
from http.server import ThreadingHTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Event, Thread
import time

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.kdf.hkdf import HKDF

from capture import normalize, probe
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import (FixtureHTTPHandler, PASSWORD, USER, initialize_repository,
                                  pair_checks, server)
from v2_daemon import ORACLE, select_daemon
from v2_instruction_fixture import provider

DEVICE = "10000000-0000-4000-8000-000000000045"
SESSION = "ses_android_push_fixture"
REQUEST = "per_android_push_fixture"
PUSH = "/api/experimental/push"
DEVICE_PATH = f"{PUSH}/device/{DEVICE}"
DEVICE_BELL = f"{DEVICE_PATH}/session/{SESSION}"
SESSION_BELL = f"{PUSH}/session/{SESSION}"
SESSION_PATH = f"/api/session/{SESSION}"
PERMISSION = SESSION_PATH + "/permission"
CONTEXT = b"OpenCode mobile notifications v2"
PHONE_SCALAR = 7
EXPIRY = int(time.time() * 1000) + 3_600_000


@contextmanager
def callback(state):
    cert, key = state / "cert.pem", state / "cert.key"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-keyout", key, "-out", cert, "-subj", "/CN=Disposable Push Fixture",
                    "-addext", "subjectAltName=IP:127.0.0.1"],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    receipts = queue.Queue()

    class Relay(FixtureHTTPHandler):
        def do_POST(self):
            box = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            receipts.put((self.path, box))
            self.send_response(204)
            self.end_headers()

    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    with ThreadingHTTPServer(("127.0.0.1", 0), Relay) as listener:
        listener.socket = tls.wrap_socket(listener.socket, server_side=True)
        thread = Thread(target=listener.serve_forever, daemon=True)
        thread.start()
        try:
            yield cert, f"https://127.0.0.1:{listener.server_port}/fixture-callback", receipts
        finally:
            listener.shutdown()
            thread.join()


def public_key(private):
    value = private.public_key().public_bytes(serialization.Encoding.X962, serialization.PublicFormat.UncompressedPoint)
    return base64.b64encode(value).decode()


def receive(receipts, private, peer, kind, identifier):
    path, envelope = receipts.get(timeout=12)
    assert path == "/fixture-callback", path
    assert set(envelope) == ({"box", "silent"} if kind == "clear" else {"box"}), envelope
    public = ec.EllipticCurvePublicKey.from_encoded_point(ec.SECP256R1(), base64.b64decode(peer))
    secret = HKDF(algorithm=hashes.SHA256(), length=32, salt=DEVICE.encode(), info=CONTEXT).derive(private.exchange(ec.ECDH(), public))
    box = base64.b64decode(envelope["box"])
    plaintext = json.loads(AESGCM(secret).decrypt(box[:12], box[12:], CONTEXT + b":" + DEVICE.encode()))
    assert plaintext["type"] == kind and plaintext["v"] == 1 and plaintext["time"] > 0, plaintext
    if kind == "clear":
        assert envelope["silent"] and plaintext["ids"] == [identifier], plaintext
    else:
        assert plaintext["id"] == identifier and plaintext["sessionID"] == SESSION, plaintext
    return {"body": envelope, "decrypted": plaintext}


def exercise(daemon, state):
    records, checks = [], {}
    env = isolated_environment(state / "home")
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    (workspace / "fixture.txt").write_text("Synthetic review document.\n")
    names = {str(workspace): "<workspace>"}
    phone = ec.derive_private_key(PHONE_SCALAR, ec.SECP256R1())
    rotated = ec.derive_private_key(PHONE_SCALAR + 1, ec.SECP256R1())

    def get(name, method, path, body=None, expected=200, user=USER, compare=True):
        wire = probe(port, method, path, user, body, password=PASSWORD)
        assert wire["status"] == expected, (name, wire)
        records.append(dict(name=name, method=method, path=path, request=body, status=wire["status"],
                            body=wire.get("body"), mediaType=wire.get("media_type")))
        if compare:
            checks[name] = normalize(wire, names)
        return wire.get("body", {})

    def listen(name, private, peer, kind, identifier):
        receipt = receive(receipts, private, peer, kind, identifier)
        data = receipt["decrypted"]
        checks[name] = normalize({key: value for key, value in data.items() if key != "time"}, names)
        return receipt

    with callback(state) as (cert, url, receipts), provider(*(Event() for _ in range(4))) as (model, _, _):
        names[url] = "<callback>"
        env.update(SSL_CERT_FILE=str(cert), NODE_EXTRA_CA_CERTS=str(cert), OPENCODE_CONFIG_CONTENT=json.dumps(model))
        registration = {"callbackURL": url, "expiresAt": EXPIRY, "publicKey": public_key(phone),
                        "platform": "android", "name": "Disposable Android push fixture"}
        with server(daemon, state, workspace, env) as (port, pid, ready):
            assert ready.get("body", {}).get("pid") == pid and ready["body"]["version"] == daemon.settings["version"], ready
            get("unauthorized-info", "GET", PUSH, expected=401, user=None)
            get("empty-info", "GET", PUSH)
            get("reject-http-callback", "PUT", DEVICE_PATH, {**registration, "callbackURL": url.replace("https:", "http:")}, expected=400)
            get("reject-invalid-public-key", "PUT", DEVICE_PATH, {**registration, "publicKey": "AA=="}, expected=400)
            get("reject-expired-registration", "PUT", DEVICE_PATH, {**registration, "expiresAt": 1}, expected=400)
            get("unknown-device", "PATCH", DEVICE_PATH, {"paused": True}, expected=404)
            remote = get("register", "PUT", DEVICE_PATH, registration, compare=False)["data"]["publicKey"]
            names[remote] = "<server-key>"
            get("patch-device", "PATCH", DEVICE_PATH, {"paused": True, "settings": {"default": "attention"}})
            get("set-device-bell", "PUT", DEVICE_BELL, {"level": "all"})
            get("set-shared-bell", "PUT", SESSION_BELL, {"level": "none"})
            assert get("renew-same-key", "PUT", DEVICE_PATH, registration)["data"]["publicKey"] == remote
            info = get("info-with-bells", "GET", PUSH)["data"]
            assert info["devices"][0]["sessions"][SESSION]["level"] == "all"
            assert info["sessions"][SESSION]["level"] == "none"
            assert info["devices"][0]["paused"] and info["devices"][0]["settings"]["default"] == "attention"
            assert "callbackURL" not in str(info) and "publicKey" not in str(info)
            get("unpause-device", "PATCH", DEVICE_PATH, {"paused": False})
            get("create-session", "POST", "/api/session",
                {"id": SESSION, "location": {"directory": str(workspace)}, "title": "Push fixture",
                 "permissions": [{"action": "read", "resource": "*", "effect": "ask"}]}, compare=False)
            raised = get("raise-permission", "POST", PERMISSION,
                         {"id": REQUEST, "action": "read", "resources": [str(workspace / "fixture.txt")],
                          "save": [str(workspace / "fixture.txt")]}, compare=False)
            assert raised["data"]["effect"] == "ask", raised
            notification = listen("permission alert", phone, remote, "permission", REQUEST)
            data = notification["decrypted"]
            assert data["data"]["replySessionID"] == SESSION and data["attention"]
            get("settle-permission", "POST", f"{PERMISSION}/{REQUEST}/reply", {"decision": "once"}, expected=204)
            clear = listen("permission clear", phone, remote, "clear", REQUEST)

        with server(daemon, state, workspace, env) as (port, pid, ready):
            assert ready.get("body", {}).get("pid") == pid, ready
            info = get("settings after restart", "GET", PUSH)["data"]
            assert info["devices"][0]["sessions"][SESSION]["level"] == "all"
            assert get("same key after restart", "PUT", DEVICE_PATH, registration)["data"]["publicKey"] == remote
            new_remote = get("rotate key", "PUT", DEVICE_PATH,
                             {**registration, "publicKey": public_key(rotated)}, compare=False)["data"]["publicKey"]
            assert new_remote != remote
            names[new_remote] = "<rotated-key>"
            assert get("renew rotated key", "PUT", DEVICE_PATH,
                       {**registration, "publicKey": public_key(rotated)})["data"]["publicKey"] == new_remote
            question = "frm_android_push_question"
            form = {"id": question, "title": "Choose an option", "metadata": {"kind": "question"},
                    "fields": [{"key": "target", "type": "string", "title": "Where?", "description": "Choose a target",
                                "options": [{"label": "Android", "value": "android"}, {"label": "Web", "value": "Web"}]}]}
            get("ask a question", "POST", SESSION_PATH + "/form", form, compare=False)
            listen("question alert", rotated, new_remote, "form", question)
            get("answer a question", "POST", f"{SESSION_PATH}/form/{question}/reply", {"answer": {"target": "android"}}, expected=204, compare=False)
            listen("question clear", rotated, new_remote, "clear", question)
            prompt = SESSION_PATH + "/prompt"
            wait = f"/api/experimental/session/{SESSION}/wait"
            get("submit prompt", "POST", prompt, {"text": "Reply to the push fixture."}, compare=False)
            get("wait for completion", "POST", wait, expected=204, compare=False)
            history = get("durable transcript", "GET", SESSION_PATH + "/message", compare=False)["data"]
            assistant = next(row["id"] for row in history if row["type"] == "assistant")
            idle = next(row["id"] for row in history if row["type"] == "idle")
            names.update({assistant: "<assistant>", idle: "<idle>"})
            turn = listen("turn alert", rotated, new_remote, "turn", SESSION)["decrypted"]
            assert turn["data"] == {"outcome": "succeeded", "messageID": assistant, "idleMessageID": idle,
                                    "text": "Fixture response."}, turn
            get("pause-every-device", "PUT", f"{PUSH}/settings", {"paused": True})
            get("new prompt clears previous turn", "POST", prompt, {"text": "Run with phone alerts paused."}, compare=False)
            get("wait while paused", "POST", wait, expected=204, compare=False)
            listen("turn clear while paused", rotated, new_remote, "clear", SESSION)
            try:
                unexpected = receipts.get(timeout=.5)
            except queue.Empty:
                checks["paused turn had no alert"] = True
            else:
                raise AssertionError(f"Paused relay received an unexpected delivery: {unexpected!r}")
            get("clear-device-bell", "DELETE", DEVICE_BELL, expected=204)
            get("clear-shared-bell", "DELETE", SESSION_BELL, expected=204)
            get("revoke", "DELETE", DEVICE_PATH, expected=204)
            get("repeat revocation", "DELETE", DEVICE_PATH, expected=204)
            assert get("info-after-revoke", "GET", PUSH)["data"]["devices"] == []

    evidence = daemon.evidence()
    return {**evidence, "binarySha256": evidence["binary_sha256"],
            "checks": checks, "http": records,
            "relay": {"phoneTestPrivateScalar": PHONE_SCALAR, "serverPublicKey": remote, "deviceID": DEVICE,
                      "callbackPath": "/fixture-callback", "notification": notification, "clear": clear}}


def main():
    if sys.argv[1:2] == ["pair"]:
        del sys.argv[1]
        pair_checks(exercise, "Android push", __doc__)
        return
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("oracle_file", type=Path, help="Pinned release archive or digest-verified executable")
    parser.add_argument("output", type=Path, help="Destination for the Android replay capture")
    args = parser.parse_args()
    with TemporaryDirectory(prefix="opcode42-push-oracle.") as temporary:
        state = Path(temporary).resolve()
        daemon = select_daemon(args.oracle_file, None, state)
        capture = exercise(daemon, state)
        data = {key: capture[key] for key in ("oracle", "binarySha256", "http", "relay")}
        url = next(record["request"]["callbackURL"] for record in capture["http"] if record["name"] == "register")
        args.output.write_text(json.dumps(data, indent=2).replace(url, "https://127.0.0.1:443/fixture-callback") + "\n")


if __name__ == "__main__":
    main()
