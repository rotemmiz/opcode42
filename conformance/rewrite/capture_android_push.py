#!/usr/bin/env python3
"""Capture synthetic push registration, permission delivery and clear from OpenCode 2.4.5.

Requires Python cryptography, Git and OpenSSL. Uses an isolated daemon and a
trusted loopback HTTPS receiver. No Firebase project or external relay is used.
"""

import argparse
import base64
import json
import os
import platform
import queue
import socket
import ssl
import subprocess
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.kdf.hkdf import HKDF

from capture import PASSWORD, ROOT, install_binary, probe, sha256

ORACLE = "v2.4.5"
USER = "opencode"
device = "10000000-0000-4000-8000-000000000045"
session = "ses_android_push_fixture"
request_id = "per_android_push_fixture"
push = "/api/experimental/push"
device_path = f"{push}/device/{device}"
device_bell = f"{device_path}/session/{session}"
session_bell = f"{push}/session/{session}"
permission = f"/api/session/{session}/permission"
context = b"OpenCode mobile notifications v2"
callback_requests = queue.Queue()


class Relay(BaseHTTPRequestHandler):
    def do_POST(self):
        box = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        callback_requests.put((self.path, box))
        self.send_response(204)
        self.end_headers()

    def log_message(self, *args):
        pass


def b64(data):
    return base64.b64encode(data).decode()


def run(oracle_file, output):
    key = f"{platform.system().lower()}-{platform.machine().lower()}"
    platform_key = {"linux-x86_64": "linux-x64"}.get(key, key)
    archives = json.loads((ROOT / "oracles.json").read_text())[ORACLE]["archives"]
    archive = archives.get(platform_key)
    if archive is None:
        raise ValueError(f"No pinned {ORACLE} archive for {platform_key}.")
    with TemporaryDirectory(prefix="opcode42-push-oracle.") as temporary:
        root = Path(temporary)
        digest = sha256(oracle_file)
        if digest == archive.get("binary_sha256"):
            binary = oracle_file.resolve()
        else:
            binary = install_binary(oracle_file, archive, root)
        cert = root / "cert.pem"
        key = root / "cert.key"
        config = root / "openssl.cnf"
        config.write_text("""[req]
distinguished_name=dn
x509_extensions=ext
prompt=no
[dn]
CN=Opcode42 Disposable Push Oracle
[ext]
subjectAltName=IP:127.0.0.1
basicConstraints=critical,CA:TRUE
keyUsage=critical,digitalSignature,keyEncipherment,keyCertSign
extendedKeyUsage=serverAuth
""")
        subprocess.run(
            ["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
             "-keyout", key, "-out", cert, "-config", config],
            check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        with ThreadingHTTPServer(("127.0.0.1", 0), Relay) as relay:
            relay.socket = tls.wrap_socket(relay.socket, server_side=True)
            thread = threading.Thread(target=relay.serve_forever, daemon=True)
            thread.start()
            try:
                run_daemon(binary, root, cert, relay.server_port, output)
            finally:
                relay.shutdown()
                thread.join()


def run_daemon(binary, root, cert, relay_port, output):
    records = []
    workspace = root / "workspace"
    workspace.mkdir()
    (workspace / "fixture.txt").write_text("Synthetic review document.\n")
    subprocess.run(["git", "init", "--quiet", str(workspace)], check=True)
    subprocess.run(["git", "-C", str(workspace), "-c", "user.name=Push Fixture", "-c",
                    "user.email=fixture@example.invalid", "commit", "--quiet", "--allow-empty", "-m", "fixture"], check=True)
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(root),
        "CI": "1",
        "OPENCODE_SERVER_PASSWORD": PASSWORD,
        "OPENCODE_DISABLE_AUTOUPDATE": "true",
        "OPENCODE_DISABLE_MODELS_FETCH": "true",
        "NODE_EXTRA_CA_CERTS": str(cert),
        "SSL_CERT_FILE": str(cert),
        **{f"XDG_{key}_HOME": str(root / key.lower()) for key in ("CONFIG", "DATA", "STATE", "CACHE")},
    }

    def get(name, method, path, body=None, expected=200, auth=USER):
        wire = probe(port, method, path, auth, body)
        if wire["status"] != expected:
            raise AssertionError((name, wire))
        records.append(dict(name=name, method=method, path=path, request=body, status=wire["status"],
                            body=wire.get("body"), mediaType=wire.get("media_type")))
        return wire.get("body")

    with (root / "daemon.log").open("wb") as log, subprocess.Popen(
        [binary, "serve", "--hostname", "127.0.0.1", "--port", str(port)],
        env=env, cwd=workspace, stdout=log, stderr=log,
    ) as daemon:
        try:
            for _ in range(100):
                try:
                    ready = probe(port, "GET", "/api/info", USER)
                except OSError:
                    time.sleep(.1)
                    continue
                if ready["status"] == 200:
                    assert ready["body"]["version"] == ORACLE.lstrip("v"), ready
                    assert ready["body"]["pid"] == daemon.pid, ready
                    break
                time.sleep(.1)
            else:
                raise RuntimeError("Released daemon did not become ready")
            phone = ec.derive_private_key(7, ec.SECP256R1())
            public = phone.public_key().public_bytes(serialization.Encoding.X962, serialization.PublicFormat.UncompressedPoint)
            registration = {
                "callbackURL": f"https://127.0.0.1:{relay_port}/fixture-callback",
                "expiresAt": int(time.time() * 1000) + 3_600_000,
                "publicKey": b64(public),
                "platform": "android",
                "name": "Disposable Android push fixture",
            }
            get("unauthorized-info", "GET", push, expected=401, auth=None)
            get("empty-info", "GET", push)
            get("reject-http-callback", "PUT", device_path,
                {**registration, "callbackURL": "http://127.0.0.1/fixture-callback"}, expected=400)
            get("reject-invalid-public-key", "PUT", device_path, {**registration, "publicKey": "AA=="}, expected=400)
            remote_key = get("register", "PUT", device_path, registration)["data"]["publicKey"]
            assert get("renew-same-key", "PUT", device_path, registration)["data"]["publicKey"] == remote_key
            get("patch-device", "PATCH", device_path, {"paused": False, "settings": {"default": "attention"}})
            get("set-device-bell", "PUT", device_bell, {"level": "all"})
            get("set-shared-bell", "PUT", session_bell, {"level": "none"})
            info = get("info-with-bells", "GET", push)["data"]
            assert info["devices"][0]["sessions"][session]["level"] == "all"
            assert info["sessions"][session]["level"] == "none"
            assert "callbackURL" not in str(info) and "publicKey" not in str(info)
            get("create-session", "POST", "/api/session",
                {"id": session, "location": {"directory": str(workspace)}, "title": "Push fixture",
                 "permissions": [{"action": "read", "resource": "*", "effect": "ask"}]})
            raised = get("raise-permission", "POST", permission,
                         {"id": request_id, "action": "read", "resources": [str(workspace / "fixture.txt")],
                          "save": [str(workspace / "fixture.txt")]}, expected=200)
            assert raised["data"]["effect"] == "ask", raised
            send_path, envelope = callback_requests.get(timeout=12)
            get("settle-permission", "POST", f"{permission}/{request_id}/reply", {"decision": "once"}, expected=204)
            clear_path, clear_envelope = callback_requests.get(timeout=12)
            assert send_path == clear_path == "/fixture-callback"

            peer = ec.EllipticCurvePublicKey.from_encoded_point(ec.SECP256R1(), base64.b64decode(remote_key))
            secret = HKDF(algorithm=hashes.SHA256(), length=32, salt=device.encode(), info=context).derive(phone.exchange(ec.ECDH(), peer))
            def plaintext(value):
                box = base64.b64decode(value["box"])
                return json.loads(AESGCM(secret).decrypt(box[:12], box[12:], context + b":" + device.encode()))
            decoded = plaintext(envelope)
            assert decoded["sessionID"] == session and decoded["type"] == "permission" and decoded["id"] == request_id
            assert decoded["data"]["replySessionID"] == session and decoded["attention"]
            cleared = plaintext(clear_envelope)
            assert clear_envelope["silent"] and cleared["type"] == "clear" and cleared["ids"] == [request_id]
            get("clear-device-bell", "DELETE", device_bell, expected=204)
            get("clear-shared-bell", "DELETE", session_bell, expected=204)
            get("pause-every-device", "PUT", f"{push}/settings", {"paused": True})
            get("revoke", "DELETE", device_path, expected=204)
            assert get("info-after-revoke", "GET", push)["data"]["devices"] == []
            # Keep full wire JSON. Only the random localhost callback port is normalized.
            record = {"oracle": ORACLE, "binarySha256": sha256(binary),
                      "http": records,
                      "relay": {"phoneTestPrivateScalar": 7, "serverPublicKey": remote_key,
                                "deviceID": device, "callbackPath": send_path,
                                "notification": {"body": envelope, "decrypted": decoded},
                                "clear": {"body": clear_envelope, "decrypted": cleared}}}
            output.write_text(json.dumps(record, indent=2).replace(
                f"https://127.0.0.1:{relay_port}/", "https://127.0.0.1:443/") + "\n")
        except Exception:
            print((root / "daemon.log").read_text())
            raise
        finally:
            if daemon.poll() is None:
                daemon.terminate()
                try:
                    daemon.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    daemon.kill()
                    daemon.wait(timeout=5)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("oracle_file", type=Path, help="Pinned release archive or digest-verified binary")
    parser.add_argument("output", type=Path, help="Destination for the synthetic JSON capture")
    args = parser.parse_args()
    run(args.oracle_file, args.output)


if __name__ == "__main__":
    main()
