#!/usr/bin/env python3
"""Verify a recorded native shell tool turn through the TUI on released OpenCode."""

import argparse
import base64
from contextlib import contextmanager
import http.client
import json
import os
from pathlib import Path
import platform
import re
import runpy
import select
import subprocess
import sys
import tempfile
from threading import Event, Thread

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
sys.path.insert(0, str(REPO / "conformance" / "rewrite"))
from capture import PASSWORD, ROOT, install_binary, probe, sha256
from capture_tui_bootstrap import ORACLE, server

SESSION = "ses_tui_native_tool"
TITLE = "TUI native shell tool fixture"
PROMPT = "Run the native shell tool fixture"
CALL_ID = "call_event_shell_fixture"
COMMAND = "sleep 8; printf 'event fixture tool output\\n'"
DESCRIPTION = "Pause before printing the event fixture output"
OUTPUT = "event fixture tool output\n"
REPLY = "tool event fixture complete"
TOOL_PHASES = (
    "session.tool.input.started",
    "session.tool.input.ended",
    "session.tool.called",
    "session.tool.progress",
    "session.tool.success",
)
GO_ENV = {**os.environ, "GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local"}


@contextmanager
def shell_provider(state, source, log_path):
    """Build the Android tool-event fixture provider with the shared Go benchmark package."""
    binary = state / "tool-provider"
    with log_path.open("wb") as log:
        subprocess.run(["go", "build", "-buildvcs=false", "-o", binary, source], cwd=REPO,
                       env=GO_ENV, stdout=log, stderr=subprocess.STDOUT, check=True)
        with subprocess.Popen([binary, "--events"], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                              stderr=log, text=True) as provider:
            try:
                ready, _, _ = select.select([provider.stdout], [], [], 10)
                base = provider.stdout.readline().strip() if ready else ""
                if re.fullmatch(r"http://127\.0\.0\.1:[1-9][0-9]{0,4}/v1", base) is None:
                    raise RuntimeError(f"Scripted shell provider did not start. See {log_path}")
                yield {
                    "model": "fixture/scripted",
                    "providers": {"fixture": {
                        "package": "@opencode/ai/providers/openai-compatible",
                        "settings": {"baseURL": base, "apiKey": "loopback-fixture"},
                        "models": {"scripted": {
                            "name": "Scripted",
                            "capabilities": {"tools": True, "input": ["text"], "output": ["text"]},
                            "limit": {"context": 32768, "output": 4096},
                        }},
                    }},
                }
            finally:
                if provider.poll() is None:
                    provider.terminate()
                    try:
                        provider.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        provider.kill()
                        provider.wait()


@contextmanager
def record_events(port, output):
    """Record the release's SSE independently of the TUI's own subscription."""
    ready, stop = Event(), Event()
    frames, errors = [], []

    def read():
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=18)
        credentials = base64.b64encode(f"opencode:{PASSWORD}".encode()).decode()
        try:
            conn.request("GET", "/api/event", headers={
                "Authorization": "Basic " + credentials, "Accept": "text/event-stream",
            })
            response = conn.getresponse()
            if response.status != 200 or response.headers.get_content_type() != "text/event-stream":
                raise RuntimeError(f"native SSE returned HTTP {response.status}")
            data = []
            with output.open("w", encoding="utf-8") as stream:
                while not stop.is_set() and (line := response.readline()):
                    if line.startswith(b"data:"):
                        data.append(line[5:].strip())
                    if line.strip() or not data:
                        continue
                    frame = json.loads(b"\n".join(data))
                    data.clear()
                    kind, payload = frame["type"], frame["data"]
                    if kind == "server.connected":
                        ready.set()
                    if not isinstance(payload, dict) or payload.get("sessionID") != SESSION:
                        continue
                    if kind.startswith(("session.tool.", "session.shell.", "session.execution.")):
                        stream.write(json.dumps(frame, ensure_ascii=False) + "\n")
                        stream.flush()
                        frames.append(frame)
                    if kind in ("session.execution.succeeded", "session.execution.failed", "session.execution.interrupted"):
                        return
        except Exception as error:
            errors.append(error)
            ready.set()
        finally:
            conn.close()

    thread = Thread(target=read, daemon=True)
    thread.start()
    try:
        if not ready.wait(10) or errors:
            raise RuntimeError(f"native SSE did not connect: {errors}")
        yield frames
        thread.join(timeout=14)
        if thread.is_alive() or errors:
            raise RuntimeError(f"native SSE did not finish: {errors}")
    finally:
        stop.set()


def request(port, path, method="GET", body=None, expected=200):
    result = probe(port, method, path, "opencode", body)
    if result["status"] != expected or (expected != 204 and result["media_type"] != "application/json"):
        raise RuntimeError(f"{method} {path}: {result}")
    return result.get("body")


def capture_terminal(port, directory, output, executable, decoder):
    def row_has_status(screen, status):
        return any(DESCRIPTION in line and status(line) for line in screen.splitlines())

    terminal = runpy.run_path(str(HERE / "capture-native-v2-load.py"))["terminal"]
    with terminal(output, directory, executable, decoder, port, SESSION) as term:
        term.wait("released session attached", lambda: TITLE in term.screen and "V2 · 2.4.5" in term.screen)
        term.send(PROMPT.encode() + b"\r")
        term.wait("running shell tool rendered", lambda: row_has_status(term.screen, lambda line:
                  any("\u2800" <= rune <= "\u28ff" for rune in line) or "running" in line.lower()))
        active = request(port, "/api/session/active")["data"]
        assert SESSION in active and REPLY not in term.screen, active
        term.record("native-active", session=SESSION, status=active[SESSION])
        term.capture("shell-running")
        term.wait("completed shell output and assistant reply rendered",
                  lambda: any(line.strip() == OUTPUT.strip() for line in term.screen.splitlines()) and
                  REPLY in term.screen and
                  row_has_status(term.screen, lambda line: "✓" in line or "completed" in line.lower()))
        term.capture("shell-completed")


def verify_turn(port, directory, output, executable=None, decoder=None):
    path = f"/api/session/{SESSION}"
    created = request(port, "/api/session", "POST", {
        "id": SESSION, "title": TITLE, "location": {"directory": str(directory)},
        "model": {"providerID": "fixture", "id": "scripted"},
    })["data"]
    assert created["id"] == SESSION
    with record_events(port, output / "native-tool-events.jsonl") as frames:
        if executable is None:
            request(port, path + "/prompt", "POST", {"text": PROMPT})
        else:
            capture_terminal(port, directory, output / "terminal", executable, decoder)
    request(port, f"/api/experimental/session/{SESSION}/wait", "POST", expected=204)
    details = request(port, path)["data"]
    assert details.get("outcome") == "succeeded", details
    messages = request(port, path + "/message?order=asc")["data"]
    assert [message["text"] for message in messages if message["type"] == "user"] == [PROMPT], messages
    assistant = [message for message in messages if message["type"] == "assistant"]
    tool_message, = [message for message in assistant if any(part["type"] == "tool" for part in message["content"])]
    tool, = [part for part in tool_message["content"] if part["type"] == "tool"]
    assert tool["name"] == "shell" and tool["id"] == CALL_ID, tool
    expected_content = [{"type": "text", "text": OUTPUT}]
    assert tool["state"]["status"] == "completed" and tool["state"]["content"] == expected_content, tool
    assert tool["state"]["input"]["command"] == COMMAND and tool["state"]["metadata"]["exit"] == 0, tool
    assert [part["text"] for message in assistant for part in message["content"] if part["type"] == "text"] == [REPLY]
    phases = [frame for frame in frames if frame["type"] in TOOL_PHASES]
    assert [frame["type"] for frame in phases] == list(TOOL_PHASES), [frame["type"] for frame in frames]
    assert all(frame["data"]["id"] == CALL_ID and frame["data"]["assistantMessageID"] == tool_message["id"]
               for frame in phases), phases
    assert phases[0]["data"]["name"] == "shell" and phases[2]["data"]["input"]["command"] == COMMAND
    assert phases[3]["data"]["metadata"]["shellID"] and phases[4]["data"]["content"] == expected_content
    elapsed = phases[4]["created"] - phases[2]["created"]
    assert elapsed >= 7000, f"the paced shell finished too soon: {elapsed} ms"
    return {"mode": "terminal" if executable else "wire-only", "session": SESSION, "outcome": details["outcome"],
            "shell": tool, "assistant_message": tool_message["id"], "phases": list(TOOL_PHASES),
            "elapsed_ms": elapsed}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("oracle_file", type=Path, help="checksum-pinned OpenCode 2.4.5 archive or executable")
    parser.add_argument("output", type=Path)
    parser.add_argument("--executable", type=Path, help="prebuilt Opcode TUI (default: build this checkout)")
    parser.add_argument("--provider-source", type=Path, default=REPO / "android" / "e2e" / "workspace-model" / "main.go",
                        help="Android shell fixture Go source supporting --events (PR #301)")
    parser.add_argument("--wire-only", action="store_true", help="verify only the provider, event stream and durable API")
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    architecture = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{architecture}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no OpenCode archive pinned for {host}")
    source = args.provider_source.resolve(strict=True)
    if b'flag.Bool("events"' not in source.read_bytes():
        parser.error("--provider-source must point to the Android PR #301 workspace-model source")
    oracle_file = args.oracle_file.resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="opcode42-tui-native-tool-") as tmp:
        state = Path(tmp).resolve()
        binary = oracle_file if sha256(oracle_file) == metadata.get("binary_sha256") else install_binary(oracle_file, metadata, state)
        executable = decoder = None
        if not args.wire_only:
            executable = args.executable.resolve(strict=True) if args.executable else state / "opcode-tui"
            decoder = state / "screen"
            if args.executable is None:
                subprocess.run(["go", "build", "-o", executable, "./cmd/opcode-tui"], cwd=REPO, env=GO_ENV, check=True)
            subprocess.run(["go", "build", "-o", decoder, "./tools/tui-shots/terminal-screen"],
                           cwd=REPO, env=GO_ENV, check=True)
        with shell_provider(state, source, output / "provider.log") as model:
            with server(binary, oracle["capture"], state / "daemon", output / "opencode.log",
                        "TUI tool fixture", model_config=model) as (port, directory, _):
                evidence = verify_turn(port, directory, output, executable, decoder)
        evidence.update(oracle=ORACLE, binary_sha256=sha256(binary), provider_source_sha256=sha256(source))
        if executable is not None:
            evidence["executable_sha256"] = sha256(executable)
        (output / "evidence.json").write_text(json.dumps(evidence, indent=2, ensure_ascii=False) + "\n")
    print(output)


if __name__ == "__main__":
    main()
