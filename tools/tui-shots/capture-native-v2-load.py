#!/usr/bin/env python3
"""Exercise V2 output, resize and SSE recovery against a pinned release or local candidate."""

import argparse
import base64
import codecs
from contextlib import contextmanager
import importlib.util
import json
import os
from pathlib import Path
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
from capture_tui_bootstrap import (
    ORACLE, ROOT, normalize, seed_transcript, server, scripted_model, terminal_badge, terminal_evidence,
)
from v2_daemon import select_daemon
from v2_scripted_model import WORKLOAD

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


def prove_stream(output, directory, executable, decoder, port, proxy, module, badge):
    session, title = "ses_tui_load_stream", "TUI load stream fixture"
    path = f"/api/session/{session}"
    create_session(port, directory, session, title)

    def active():
        return session in request(port, "/api/session/active")["data"]

    with terminal(output, directory, executable, decoder, proxy, session) as term:
        term.wait("attached terminal", lambda: title in term.screen and badge in term.screen)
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
                      and badge in term.screen and "reconnecting…" in term.screen)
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


def prove_interrupt(output, directory, executable, decoder, port, badge):
    session, title = "ses_tui_load_interrupt", "TUI interrupt fixture"
    path = f"/api/session/{session}"
    create_session(port, directory, session, title)
    with terminal(output, directory, executable, decoder, port, session) as term:
        term.wait("attached terminal", lambda: title in term.screen and badge in term.screen)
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


def scroll_workload(state):
    first, last = "Live scroll fixture started", "Live scroll fixture completed"
    lines = [f"- paced stream row {index}" for index in range(1, 16)]
    chunks = [
        first + "\n\n",
        "\n".join(lines[:7]) + "\n",
        "\n".join(lines[7:]) + "\n\n" + last,
    ]
    payload = json.loads(WORKLOAD.read_bytes())
    payload["script"]["chunks"] = [{"delta": {"content": chunk}} for chunk in chunks]
    path = state / "scroll-workload.json"
    path.write_text(json.dumps(payload))
    return path, first, last


def seed_scroll_history(port, directory, session):
    project = request(port, "/api/location")["project"]
    payload = seed_transcript(project["id"], str(directory))
    payload["info"].update(id=session, title="TUI live scroll fixture")
    source = payload["messages"]
    history = []
    for index in range(20):
        row = dict(source[index % 2])
        timestamp = 1730000000000 + index
        row.update(id=f"msg_tui_live_scroll_{index:02}", time={"created": timestamp})
        marker = f"Scroll anchor history {index:02}"
        if row["type"] == "user":
            row["text"] = marker
        else:
            row["time"]["completed"] = timestamp
            row["content"] = [{"type": "text", "text": marker}]
        history.append(row)
    payload["messages"] = history
    payload["info"]["time"]["updated"] = history[-1]["time"]["created"]
    request(port, "/api/experimental/session/import", "POST", payload)
    choice = probe(port, "POST", f"/api/session/{session}/model", "opencode",
                   {"model": {"providerID": "fixture", "id": "scripted"}})
    assert choice["status"] == 204, choice


def prove_scroll_anchor(output, directory, executable, decoder, port, badge, first, last, resize):
    session = "ses_tui_live_scroll"
    path = f"/api/session/{session}"
    seed_scroll_history(port, directory, session)
    markers = re.compile(r"Scroll anchor history \d\d")

    def positions(screen):
        return [(row, match.group()) for row, line in enumerate(screen.splitlines())
                if (match := markers.search(line))]

    with terminal(output, directory, executable, decoder, port, session) as term:
        term.wait("stored transcript attached", lambda: badge in term.screen and "Scroll anchor history 19" in term.screen)
        term.send(b"Grow the active transcript while I read older messages\r")
        term.wait("first model chunk visible", lambda: first in term.screen)
        assert session in request(port, "/api/session/active")["data"]
        if resize:
            def at_start():
                rows = term.screen.splitlines()
                return bool(rows) and "TUI live scroll fixture" in rows[0] and any(
                    "Scroll anchor history 01" in row for row in rows[:5]
                )

            term.send(b"\x1b[<64;14;9M" * 24)
            term.wait("manual scrolling reached the first stored rows", at_start)
            old_count = len(positions(term.screen))
            term.capture("scroll-before-resize")
            term.resize(WIDTHS[0][0] + 4, WIDTHS[0][1])
            term.wait("taller viewport shows more stored rows from the same start",
                      lambda: at_start() and len(positions(term.screen)) > old_count)
            assert session in request(port, "/api/session/active")["data"]
        else:
            for gesture in range(6):
                previous = positions(term.screen)
                term.send(b"\x1b[<64;14;9M")
                term.wait(f"wheel gesture {gesture + 1} moved the transcript",
                          lambda: positions(term.screen) and positions(term.screen) != previous)
            assert first not in term.screen
            assert session in request(port, "/api/session/active")["data"]
        before = positions(term.screen)
        term.capture("scroll-before-growth")
        term.wait("long reply stored", lambda: request(port, path)["data"].get("outcome") == "succeeded")
        deadline = time.monotonic() + 0.75
        while time.monotonic() < deadline:
            term.read()
        after = positions(term.screen)
        term.capture("scroll-after-growth")
        term.send(b"\x1b[F")
        term.wait("End returns to latest output", lambda: last in term.screen)
        term.capture("returned-to-tail")
        assert before == after, (before, after)
    return {"session": session, "visible_history_rows": before,
            "resized_before_growth": resize, "anchored_after_growth": True, "end_followed_tail": True}


def prove_shell_ack(output, directory, executable, decoder, port, fixture, badge):
    session, title = "ses_tui_shell_ack", "TUI shell acknowledgment fixture"
    path = f"/api/session/{session}"
    create_session(port, directory, session, title)
    events = output.parent / "shell-ack-proxy.jsonl"
    marker = directory / "shell-ack-count.txt"
    with fixture.event_proxy(port, PASSWORD, events, drop_ack_for=path + "/shell") as proxy:
        with terminal(output, directory, executable, decoder, proxy, session) as term:
            term.wait("V2 session attached", lambda: title in term.screen and badge in term.screen)
            term.send(b"!")
            term.wait("shell composer opened", lambda: "exit shell mode" in term.screen)
            term.send(b"printf once >> shell-ack-count.txt; printf 'SHELL_ACK_%s\\n' DURABLE\r")
            term.wait("command recovered by its durable message ID",
                      lambda: "SHELL_ACK_DURABLE" in term.screen and events.exists()
                      and '"action": "durable-message-read"' in events.read_text()
                      and "Reply, or / for commands" in term.screen)
            term.capture("shell-ack-recovered")
            term.send(b"\r")
            term.wait("prompt composer remains empty", lambda: "Reply, or / for commands" in term.screen)
    records = [json.loads(line) for line in events.read_text().splitlines()]
    shell_events = [entry["action"] for entry in records]
    assert shell_events.count("ack-dropped") == 1 and shell_events.count("durable-message-read") == 1, shell_events
    assert "shell-event-withheld" in shell_events, shell_events
    assert shell_events.count("opened") == 1, shell_events
    dropped = shell_events.index("ack-dropped")
    recovered = shell_events.index("durable-message-read")
    assert dropped < recovered and records[dropped]["message_id"] == records[recovered]["message_id"], records
    assert marker.read_text() == "once"
    return {"session": session, "dropped_acknowledgments": 1, "durable_message_reads": 1, "filesystem_writes": 1,
            "shell_events_withheld": shell_events.count("shell-event-withheld")}


def prove_shell(output, directory, executable, decoder, port, badge):
    session, title = "ses_tui_load_shell", "TUI load shell fixture"
    create_session(port, directory, session, title)
    scope = urlencode({"location[directory]": str(directory)})

    def active_shell():
        entries = request(port, f"/api/pty?{scope}")["data"]
        assert len(entries) == 1 and entries[0]["status"] == "running", entries
        return entries[0]

    with terminal(output, directory, executable, decoder, port, session) as term:
        term.wait("attached terminal", lambda: title in term.screen and badge in term.screen)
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
    parser.add_argument("archive", type=Path, help="pinned OpenCode archive or candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a local daemon executable")
    parser.add_argument("output", type=Path)
    parser.add_argument("--journey", choices=("all", "stream", "text-stream", "shell", "scroll", "scroll-resize"), default="all")
    parser.add_argument("--event-proxy", type=Path, default=REPO / "android" / "e2e" / "v2_event_proxy.py",
                        help="existing Android/host SSE-only loopback proxy module")
    args = parser.parse_args()
    proxy_fixture = None
    if args.journey in {"all", "stream", "text-stream"}:
        if not args.event_proxy.is_file():
            parser.error("pass --event-proxy with the path to the shared v2_event_proxy.py fixture")
        loader = importlib.util.spec_from_file_location("v2_event_proxy", args.event_proxy)
        proxy_fixture = importlib.util.module_from_spec(loader)
        loader.loader.exec_module(proxy_fixture)
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="opcode42-tui-v2-load-") as temp:
        state = Path(temp).resolve()
        try:
            daemon = select_daemon(args.archive, args.candidate_config, state)
        except (ValueError, OSError) as error:
            parser.error(str(error))
        badge = terminal_badge(daemon.settings)
        executable, decoder = state / "opcode-tui", state / "terminal-screen"
        subprocess.run(["go", "build", "-o", executable, "./cmd/opcode-tui"], cwd=REPO, check=True)
        subprocess.run(["go", "build", "-o", decoder, "./tools/tui-shots/terminal-screen"], cwd=REPO, check=True)

        def prepare(directory, env):
            env.update(SHELL="/bin/sh", PS1="fixture> ")
            (Path(env["HOME"]) / ".profile").write_text("PS1='fixture> '\nexport PS1\n")
            return directory

        if args.journey in {"scroll", "scroll-resize"}:
            workload, first, last = scroll_workload(state)
            with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=(150, 3500, 3500),
                                workload_file=workload) as model:
                with server(daemon.binary, daemon.settings, state / "daemon", output / "opencode.log",
                            "TUI scroll fixture", model_config=model) as (port, directory, _):
                    record = terminal_evidence(daemon, executable)
                    record["scroll"] = prove_scroll_anchor(
                        output / "scroll", directory, executable, decoder, port, badge, first, last,
                        resize=args.journey == "scroll-resize",
                    )
                    (output / "evidence.json").write_text(json.dumps(record, indent=2) + "\n")
            print(output)
            return

        with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=DELAYS) as model:
            with server(daemon.binary, daemon.settings, state / "daemon", output / "opencode.log",
                        "TUI load fixture", model_config=model, prepare=prepare) as (port, directory, _):
                record = terminal_evidence(daemon, executable)

                def save_evidence():
                    evidence = normalize(record, {str(directory): "/fixture/TUI load"})
                    (output / "evidence.json").write_text(json.dumps(evidence, indent=2) + "\n")

                if proxy_fixture is not None:
                    with proxy_fixture.event_proxy(port, PASSWORD, output / "event-proxy.jsonl") as proxy:
                        record["stream"] = prove_stream(
                            output / "stream", directory, executable, decoder, port, proxy, proxy_fixture, badge,
                        )
                    record["interrupt"] = prove_interrupt(output / "interrupt", directory, executable, decoder, port, badge)
                    if args.journey != "text-stream":
                        record["shell_ack"] = prove_shell_ack(output / "shell-ack", directory, executable, decoder, port, proxy_fixture, badge)
                    save_evidence()
                if args.journey in {"all", "shell"}:
                    record["shell"] = prove_shell(output / "shell", directory, executable, decoder, port, badge)
                    save_evidence()
    print(output)


if __name__ == "__main__":
    main()
