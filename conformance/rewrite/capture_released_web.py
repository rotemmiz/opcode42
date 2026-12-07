#!/usr/bin/env python3
"""Run the released OpenCode web client with a disposable browser and provider."""

import argparse
from contextlib import ExitStack
from dataclasses import replace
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
from v2_scripted_model import scripted_model

PROJECT = "Released Web Fixture"
PROMPT = "Released web browser prompt λ"
REPLY = "scripted turn complete"


def verify_history(port, session, workspace, password):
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
    return {"messages": 2, "user_text": user["text"], "reply": contents,
            "finish": assistant["finish"], "outcome": idle["outcome"]}


def run_browser(state, output, playwright, browser, port, reference_port, pair, version):
    settings = {
        "origin": f"http://127.0.0.1:{port}",
        "referenceOrigin": f"http://127.0.0.1:{reference_port}",
        "pairingCode": pair["code"], "version": version, "project": PROJECT, "prompt": PROMPT, "reply": REPLY,
        "output": str(output), "playwright": str(playwright), "browser": str(browser),
    }
    with fixture_process(shutil.which("node"), [ROOT / "released_web_browser.cjs"], state, isolated_environment(state / "browser"),
                         state / "browser.stderr") as process:
        try:
            stdout, _ = process.communicate(json.dumps(settings).encode(), timeout=90)
        except subprocess.TimeoutExpired:
            raise RuntimeError("Released web browser fixture timed out") from None
        if process.returncode != 0:
            diagnostic = (state / "browser.stderr").read_text(errors="replace")
            diagnostic = diagnostic.replace(pair["code"], "<pairing-code>")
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
        model = stack.enter_context(scripted_model(state / "provider", output / "provider.log"))
        port, workspace, _ = stack.enter_context(server(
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
        observed = run_browser(state, output, playwright, browser, port, reference_port, pair, daemon.settings["version"])
        session = observed.pop("session_id")
        report["browser"] = observed
        report["history"] = verify_history(port, session, workspace, password)
        evidence = output / "evidence.json"
        evidence.write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n")
    print(evidence)


if __name__ == "__main__":
    main()
