#!/usr/bin/env python3
"""Drive the released-server TUI through live output, resize and SSE recovery."""

import argparse
import base64
import codecs
from contextlib import contextmanager
import importlib.util
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

import pexpect

REPO = Path(__file__).resolve().parents[2]
sys.dont_write_bytecode = True
sys.path.insert(0, str(REPO / "conformance" / "rewrite"))
from capture import PASSWORD, install_binary, probe, sha256
from capture_tui_bootstrap import ORACLE, ROOT, normalize, server, scripted_model

WIDTHS = [(24, 80), (40, 100), (45, 140)]
DELAYS = (250, 6_000, 6_000)
PROMPT = "Terminal resize and reconnect prompt"
DRAFT = "Draft typed while the reply is active"
REPLY = "scripted turn complete"


def request(port, path, method="GET", body=None):
    result = probe(port, method, path, "opencode", body)
    if result["status"] != 200 or result["media_type"] != "application/json":
        raise RuntimeError(f"{method} {path}: {result}")
    return result["body"]


class Terminal:
    def __init__(self, child, decoder, raw, steps, output):
        self.child = child
        self.decoder = decoder
        self.raw = raw
        self.steps = steps
        self.output = output
        self.utf8 = codecs.getincrementaldecoder("utf-8")("replace")
        self.screen = ""
        self.size = WIDTHS[0]
        self.frame = 0
        self.started = time.monotonic()

    def record(self, action, **data):
        trace = {"action": action, "seconds": time.monotonic() - self.started,
                 "raw_offset": self.raw.tell(), **data}
        self.steps.write(json.dumps(trace) + "\n")
        self.steps.flush()

    def render(self, **update):
        self.decoder.stdin.write(json.dumps(update) + "\n")
        self.decoder.stdin.flush()
        line = self.decoder.stdout.readline()
        if not line:
            raise RuntimeError("terminal screen renderer exited")
        self.screen = json.loads(line)

    def read(self):
        try:
            chunk = self.child.read_nonblocking(size=65536, timeout=0.15)
        except pexpect.TIMEOUT:
            return
        except pexpect.EOF as error:
            raise RuntimeError("TUI exited during the terminal journey") from error
        self.raw.write(chunk)
        self.frame += 1
        self.render(output=self.utf8.decode(chunk))

    def wait(self, description, predicate, timeout=15):
        deadline = time.monotonic() + timeout
        while not predicate():
            if time.monotonic() >= deadline:
                self.capture("failure")
                raise RuntimeError(f"timed out waiting for {description}: {self.output}")
            self.read()
        self.record("verified", description=description)

    def send(self, data):
        self.record("input", data=base64.b64encode(data).decode())
        self.child.send(data)

    def resize(self, rows, columns):
        before = self.frame
        self.size = (rows, columns)
        self.record("resize", rows=rows, columns=columns)
        self.render(rows=rows, columns=columns)
        self.child.setwinsize(rows, columns)
        return before

    def capture(self, name):
        (self.output / f"{name}.txt").write_text(self.screen, encoding="utf-8")
        self.record("snapshot", name=name, rows=self.size[0], columns=self.size[1])


@contextmanager
def terminal(output, directory, executable, decoder, port, session):
    output.mkdir()
    home = directory.parent / f"{output.name}-client"
    home.mkdir()
    env = {**os.environ, "HOME": str(home), "TERM": "xterm-256color", "OPENCODE_PASSWORD": PASSWORD}
    for folder in ("data", "config", "state", "cache"):
        env[f"XDG_{folder.upper()}_HOME"] = str(home / folder)
    args = ["--no-anim", "--no-discover", "--url", f"http://127.0.0.1:{port}", "--dir", str(directory),
            "--session", session, "--theme", "opcode42-dark"]
    with (output / "terminal.raw").open("wb") as raw, (output / "actions.jsonl").open("w") as steps, \
            subprocess.Popen([decoder], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as render:
        child = pexpect.spawn(str(executable), args, env=env, dimensions=WIDTHS[0], echo=False)
        term = Terminal(child, render, raw, steps, output)
        try:
            yield term
        finally:
            child.close(force=True)
            render.stdin.close()
            render.terminate()


def create_session(port, directory, session, title):
    payload = {"id": session, "title": title, "location": {"directory": str(directory)},
               "model": {"providerID": "fixture", "id": "scripted"}}
    created = request(port, "/api/session", "POST", payload)["data"]
    assert created["id"] == session and created["title"] == title, created


def prove_stream(output, directory, executable, decoder, port, proxy, module):
    session, title = "ses_tui_load_stream", "TUI load stream fixture"
    path = f"/api/session/{session}"
    create_session(port, directory, session, title)

    def active():
        return session in request(port, "/api/session/active")["data"]

    with terminal(output, directory, executable, decoder, proxy, session) as term:
        term.wait("attached terminal", lambda: title in term.screen and "V2 · 2.4.5" in term.screen)
        term.send(PROMPT.encode() + b"\r")
        def partial():
            return REPLY not in term.screen and any(
                line.lstrip().startswith("scripted ") for line in term.screen.splitlines()
            )
        term.wait("visible first delta", partial)
        assert active(), "the first delta appeared after the native turn finished"
        term.capture("stream-80x24")
        before = term.resize(*WIDTHS[1])
        term.wait("visible streaming reply after resize", lambda: term.frame > before and partial() and title in term.screen)
        assert active(), "the native turn finished before the live resize rendered"
        term.capture("stream-100x40")
        term.send(DRAFT.encode())
        term.wait("edited draft in composer", lambda: DRAFT in term.screen)
        state = request(proxy, module.CONTROL + "/pause", "POST")
        assert state["closed"] == state["opened"] == 1, state
        assert active(), "the proxy cut completed after turn completion"
        try:
            term.wait("TUI reconnect attempt during the gap", lambda: request(proxy, module.CONTROL)["rejected"] >= 1)
            before = term.resize(*WIDTHS[2])
            term.wait("draft, session, and reconnect badge during event gap",
                      lambda: term.frame > before and DRAFT in term.screen and title in term.screen
                      and "V2 · 2.4.5" in term.screen and "reconnecting…" in term.screen)
            term.capture("gap-140x45")
            term.wait("native turn completion during the gap",
                      lambda: request(port, path)["data"].get("outcome") == "succeeded")
            outage = request(proxy, module.CONTROL)
            assert outage["opened"] == 1 and outage["rejected"] >= 1, outage
            assert REPLY not in term.screen, "the completed reply was visible before reconnection"
        finally:
            request(proxy, module.CONTROL + "/resume", "POST")

        term.wait("same session, durable reply and draft after reconnect",
                  lambda: title in term.screen and DRAFT in term.screen and REPLY in term.screen, timeout=30)
        after = request(proxy, module.CONTROL)
        assert after["opened"] == 2, after
        assert term.screen.count(PROMPT) == 1 and term.screen.count(REPLY) == 1, term.screen
        term.capture("reconciled-140x45")
        history = request(port, path + "/message?order=asc")["data"]
        user = [message["text"] for message in history if message["type"] == "user"]
        replies = [part["text"] for message in history if message["type"] == "assistant"
                   for part in message["content"] if part["type"] == "text"]
        assert user == [PROMPT] and replies == [REPLY], history
        assert len({message["id"] for message in history}) == len(history), history
        return {"session_id": session, "outcome": "succeeded", "durable_messages": history, "event_connection": after}


def prove_interrupt(output, directory, executable, decoder, port):
    session, title = "ses_tui_load_interrupt", "TUI interrupt fixture"
    path = f"/api/session/{session}"
    create_session(port, directory, session, title)
    with terminal(output, directory, executable, decoder, port, session) as term:
        term.wait("attached terminal", lambda: title in term.screen and "V2 · 2.4.5" in term.screen)
        term.send(b"Interrupt the active fixture reply\r")
        term.wait("session is active and advertises Escape",
                  lambda: "esc interrupt" in term.screen and session in request(port, "/api/session/active")["data"])
        term.capture("interrupt-ready")
        term.send(b"\x1b")
        term.wait("native execution recorded interruption",
                  lambda: request(port, path)["data"].get("outcome") == "interrupted")
        term.wait("the busy hint cleared", lambda: "esc interrupt" not in term.screen)
        term.capture("interrupted")
    return {"session": session, "keyboard": "Escape", "outcome": "interrupted"}


def prove_shell_ack(output, directory, executable, decoder, port, fixture):
    session, title = "ses_tui_shell_ack", "TUI shell acknowledgment fixture"
    path = f"/api/session/{session}"
    create_session(port, directory, session, title)
    events = output.parent / "shell-ack-proxy.jsonl"
    marker = directory / "shell-ack-count.txt"
    with fixture.event_proxy(port, PASSWORD, events, drop_ack_for=path + "/shell") as proxy:
        with terminal(output, directory, executable, decoder, proxy, session) as term:
            term.wait("stock V2 session attached", lambda: title in term.screen and "V2 · 2.4.5" in term.screen)
            term.send(b"!")
            term.wait("shell composer opened", lambda: "exit shell mode" in term.screen)
            term.send(b"printf once >> shell-ack-count.txt; printf 'SHELL_ACK_%s\\n' DURABLE\r")
            term.wait("command recovered by its durable message ID",
                      lambda: "SHELL_ACK_DURABLE" in term.screen and events.exists()
                      and '"action": "durable-message-read"' in events.read_text()
                      and "Run a command" in term.screen)
            term.capture("shell-ack-recovered")
            term.send(b"\r")
            term.wait("shell composer remains empty", lambda: "Run a command" in term.screen)
    shell_events = [json.loads(line)["action"] for line in events.read_text().splitlines()]
    assert shell_events.count("ack-dropped") == 1 and shell_events.count("durable-message-read") == 1, shell_events
    assert marker.read_text() == "once"
    return {"session": session, "dropped_acknowledgments": 1, "durable_message_reads": 1, "filesystem_writes": 1}


def prove_shell(output, directory, executable, decoder, port):
    session, title = "ses_tui_load_shell", "TUI load shell fixture"
    create_session(port, directory, session, title)
    scope = urlencode({"location[directory]": str(directory)})

    def active_shell():
        entries = request(port, f"/api/pty?{scope}")["data"]
        assert len(entries) == 1 and entries[0]["status"] == "running", entries
        return entries[0]

    with terminal(output, directory, executable, decoder, port, session) as term:
        term.wait("attached terminal", lambda: title in term.screen and "V2 · 2.4.5" in term.screen)
        term.send(b"\x18`")
        term.wait("native shell ready", lambda: "terminal" in term.screen and "connecting" not in term.screen)
        before = active_shell()
        command = b"""printf 'FIRST_GRID=%s\\n' "$(stty size)"; sleep 4; printf 'SECOND_GRID=%s\\n' "$(stty size)"\r"""
        term.send(command)
        first = re.compile(r"FIRST_GRID=(\d+) (\d+)")
        term.wait("actual initial shell grid", lambda: first.search(term.screen))
        original_grid = tuple(map(int, first.search(term.screen).groups()))
        term.capture("shell-80x24")
        term.resize(*WIDTHS[1])
        second = re.compile(r"SECOND_GRID=(\d+) (\d+)")
        term.wait("actual resized shell grid", lambda: second.search(term.screen))
        resized_grid = tuple(map(int, second.search(term.screen).groups()))
        after = active_shell()
        assert before["id"] == after["id"] and before["pid"] == after["pid"], (before, after)
        assert resized_grid[0] > original_grid[0] and resized_grid[1] > original_grid[1], (original_grid, resized_grid)
        term.capture("shell-100x40")
        term.send(b"exit 7\r")
        term.wait("shell exits with status 7", lambda: "shell exited 7" in term.screen)
        exited = request(port, f"/api/pty/{after['id']}?{scope}")["data"]
        assert exited["exitCode"] == 7, exited
        term.send(b"Back in the composer")
        term.wait("keyboard returns to the composer", lambda: "Back in the composer" in term.screen)
        term.capture("shell-exit")
        term.send(b"\x1d")
        term.wait("closing the shell pane removes its native terminal", lambda: request(port, f"/api/pty?{scope}")["data"] == [])
        return {"pty_id": after["id"], "pid": after["pid"], "initial_stty": original_grid,
                "resized_stty": resized_grid, "exit_status": 7}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 release archive")
    parser.add_argument("output", type=Path)
    parser.add_argument("--journey", choices=("all", "stream", "shell"), default="all")
    parser.add_argument("--event-proxy", type=Path, default=REPO / "android" / "e2e" / "v2_event_proxy.py",
                        help="existing Android/host SSE-only loopback proxy module")
    args = parser.parse_args()
    proxy_fixture = None
    if args.journey != "shell":
        if not args.event_proxy.is_file():
            parser.error("pass --event-proxy with the path to the shared v2_event_proxy.py fixture")
        loader = importlib.util.spec_from_file_location("v2_event_proxy", args.event_proxy)
        proxy_fixture = importlib.util.module_from_spec(loader)
        loader.loader.exec_module(proxy_fixture)
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    machine = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    if host not in oracle["archives"]:
        parser.error(f"no release archive pinned for {host}")
    with tempfile.TemporaryDirectory(prefix="opcode42-tui-v2-load-") as temp:
        state = Path(temp).resolve()
        binary = install_binary(args.archive, oracle["archives"][host], state)
        executable, decoder = state / "opcode-tui", state / "terminal-screen"
        subprocess.run(["go", "build", "-o", executable, "./cmd/opcode-tui"], cwd=REPO, check=True)
        subprocess.run(["go", "build", "-o", decoder, "./tools/tui-shots/terminal-screen"], cwd=REPO, check=True)

        def prepare(directory, env):
            env.update(SHELL="/bin/sh", PS1="fixture> ")
            (Path(env["HOME"]) / ".profile").write_text("PS1='fixture> '\nexport PS1\n")
            return directory

        with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=DELAYS) as model:
            with server(binary, oracle["capture"], state / "daemon", output / "opencode.log",
                        "TUI load fixture", model_config=model, prepare=prepare) as (port, directory, _):
                record = {"oracle": ORACLE, "binary_sha256": sha256(binary), "executable_sha256": sha256(executable)}

                def save_evidence():
                    evidence = normalize(record, {str(directory): "/fixture/TUI load"})
                    (output / "evidence.json").write_text(json.dumps(evidence, indent=2) + "\n")

                if proxy_fixture is not None:
                    with proxy_fixture.event_proxy(port, PASSWORD, output / "event-proxy.jsonl") as proxy:
                        record["stream"] = prove_stream(
                            output / "stream", directory, executable, decoder, port, proxy, proxy_fixture,
                        )
                    record["interrupt"] = prove_interrupt(output / "interrupt", directory, executable, decoder, port)
                    record["shell_ack"] = prove_shell_ack(output / "shell-ack", directory, executable, decoder, port, proxy_fixture)
                    save_evidence()
                if args.journey != "stream":
                    record["shell"] = prove_shell(output / "shell", directory, executable, decoder, port)
                    save_evidence()
    print(output)


if __name__ == "__main__":
    main()
