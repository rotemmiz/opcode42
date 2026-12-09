#!/usr/bin/env python3
"""Run the released OpenCode web client with a disposable browser and provider."""

import argparse
import base64
from contextlib import ExitStack
from dataclasses import replace
from hashlib import sha256 as sha256_bytes
import json
from pathlib import Path
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import ROOT, sha256
from released_process_fixture import fixture_process, isolated_environment
from released_server_transport_fixture import loopback_arguments
from v2_daemon import ORACLE, select_daemon

sys.path.insert(0, str(ROOT.parents[1] / "android" / "e2e"))
from v2_fixture import request, server
from released_web_decisions import seed_decisions, verify_decisions
from released_web_workspace import seed_workspace, verify_workspace
from v2_scripted_model import scripted_model

PROJECT = "Released Web Fixture"
PROMPT = "Released web browser prompt λ"
REPLY = "scripted turn complete"
IMAGE = ROOT.parents[1] / "android/app/src/androidTest/assets/v2-media-fixture.png"


def verify_attachment(files, expected_digest):
    if expected_digest is None:
        if files:
            raise RuntimeError("The text-only browser journey unexpectedly stored an attachment")
        return None
    if len(files) != 1:
        raise RuntimeError("The browser did not store exactly one image")
    image, = files
    if (image["name"], image["mime"], image["source"]) != (IMAGE.name, "image/png", {"type": "inline"}):
        raise RuntimeError("The stored browser attachment changed its filename, media type, or source")
    digest = sha256_bytes(base64.b64decode(image["data"], validate=True)).hexdigest()
    if digest != expected_digest:
        raise RuntimeError("The stored browser attachment changed the fixture bytes")
    return {"filename": IMAGE.name, "mime": "image/png", "source": "inline", "sha256": digest}


def verify_history(port, session, workspace, password, image_digest):
    scope = urlencode({"location[directory]": str(workspace), "order": "asc"})
    history = request(port, "GET", f"/api/session/{session}/message?{scope}", password=password)
    messages = history["data"]
    if [message["type"] for message in messages] != ["user", "assistant", "idle"]:
        raise RuntimeError("Expected one user message, one assistant reply and one durable idle record")
    user, assistant, idle = messages
    contents = "".join(part["text"] for part in assistant["content"] if part["type"] == "text")
    if (user["type"], user["text"], assistant["type"], contents, assistant["finish"]) != (
        "user", PROMPT, "assistant", REPLY, "stop",
    ) or idle["outcome"] != "succeeded":
        raise RuntimeError("The browser turn did not persist as one user message and one completed reply")
    evidence = {"messages": 2, "user_text": user["text"], "reply": contents,
                "finish": assistant["finish"], "outcome": idle["outcome"]}
    attachment = verify_attachment(user.get("files", []), image_digest)
    if attachment is not None:
        evidence["attachment"] = attachment
    return evidence


def run_browser(state, settings):
    with fixture_process(shutil.which("node"), [ROOT / "released_web_browser.cjs"], state, isolated_environment(state / "browser"),
                         state / "browser.stderr") as process:
        try:
            stdout, _ = process.communicate(json.dumps(settings).encode(), timeout=90)
        except subprocess.TimeoutExpired:
            raise RuntimeError("Released web browser fixture timed out") from None
        if process.returncode != 0:
            diagnostic = (state / "browser.stderr").read_text(errors="replace")
            diagnostic = diagnostic.replace(settings["pairingCode"], "<pairing-code>")
            raise RuntimeError(f"Released browser journey failed:\n{diagnostic}")
    return json.loads(stdout)


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="checksum-pinned OpenCode 2.4.5 archive")
    parser.add_argument("output", type=Path, help="directory for browser evidence")
    parser.add_argument("--playwright", required=True, type=Path, help="path to playwright-core package directory")
    parser.add_argument("--browser", required=True, type=Path, help="path to a Chromium browser executable")
    parser.add_argument("--journey", choices=("stream", "image", "decisions", "workspace"), default="stream")
    parser.add_argument("--candidate", type=Path, help="local V2 executable serving the unmodified web assets")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for --candidate")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    if shutil.which("node") is None:
        parser.error("Node.js is required for the browser driver")
    playwright, browser = args.playwright.resolve(), args.browser.resolve()
    if not (playwright / "package.json").is_file() or not browser.is_file():
        parser.error("--playwright and --browser must identify installed local files")
    signal.signal(signal.SIGTERM, stop)

    args.output.mkdir(parents=True, exist_ok=True)
    output = Path(tempfile.mkdtemp(prefix="released-web-", dir=args.output.resolve()))
    with tempfile.TemporaryDirectory(prefix="opcode42-released-web-") as temporary, ExitStack() as stack:
        state = Path(temporary).resolve()
        try:
            released = select_daemon(args.archive, None, state)
            if released.binary == args.archive.resolve():
                parser.error("the browser reference must be the released archive")
            daemon = select_daemon(args.candidate, args.candidate_config, state) if args.candidate else released
            arguments = loopback_arguments(daemon.settings["arguments"], required_host="127.0.0.1")
            daemon = replace(daemon, settings={**daemon.settings, "arguments": arguments})
        except (OSError, ValueError) as error:
            parser.error(str(error))
        password = secrets.token_urlsafe(32)
        report = {"oracle": ORACLE, "reference_archive_sha256": sha256(args.archive),
                  "reference_binary_sha256": sha256(released.binary), "server": daemon.evidence()}
        image = IMAGE if args.journey == "image" else None
        image_digest = sha256(image) if image else None
        provider_log = output / "provider.log"
        model = stack.enter_context(scripted_model(state / "provider", provider_log, image_sha256=image_digest))
        port, workspace, environment = stack.enter_context(server(
            daemon.binary, daemon.settings, state / "daemon", state / "daemon.log", PROJECT,
            model_config=model, password=password,
        ))
        reference_port = port
        if args.candidate:
            reference_port, _, _ = stack.enter_context(server(
                released.binary, released.settings, state / "reference", state / "reference.log", PROJECT,
                password=password,
            ))
        pair = request(port, "POST", "/api/pair", password=password)
        if not pair["code"] or pair["expires_in"] <= 0:
            raise RuntimeError("The launched daemon did not issue a live pairing code")
        decisions = seed_decisions(port, workspace, password) if args.journey == "decisions" else None
        review = seed_workspace(port, workspace, environment, password) if args.journey == "workspace" else None
        settings = {
            "origin": f"http://127.0.0.1:{port}", "referenceOrigin": f"http://127.0.0.1:{reference_port}",
            "pairingCode": pair["code"], "version": daemon.settings["version"], "project": PROJECT,
            "prompt": PROMPT, "reply": REPLY, "output": str(output), "playwright": str(playwright),
            "browser": str(browser), "image": str(image) if image else None, "decisions": decisions, "workspace": review,
        }
        report["browser"] = run_browser(state, settings)
        if decisions:
            report["decisions"] = verify_decisions(port, decisions, password)
        elif review:
            terminal_id = report["browser"]["terminal"].pop("id")
            report["workspace"] = verify_workspace(port, workspace, environment, password, review, terminal_id)
        else:
            session = report["browser"].pop("session_id")
            report["history"] = verify_history(port, session, workspace, password, image_digest)
        if image_digest:
            marker = f"verified provider PNG SHA-256 {image_digest}"
            if marker not in provider_log.read_text():
                raise RuntimeError("The scripted provider did not record receiving the exact PNG bytes")
            report["provider_image_sha256"] = image_digest
        evidence = output / "evidence.json"
        evidence.write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n")
    print(evidence)


if __name__ == "__main__":
    main()
