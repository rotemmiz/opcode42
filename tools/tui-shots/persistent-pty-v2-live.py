#!/usr/bin/env python3
"""Verify the Opcode TUI persistent pane using a real local terminal."""

import argparse
import codecs
from contextlib import ExitStack
import fcntl
import json
import os
from pathlib import Path
import platform
import pty
import select
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import time
from urllib.parse import urlencode

REPO = Path(__file__).resolve().parents[2]
sys.dont_write_bytecode = True
sys.path.insert(0, str(REPO / "conformance" / "rewrite"))
sys.path.insert(0, str(REPO / "android" / "e2e"))
from capture import PASSWORD, ROOT, install_binary, probe, sha256
from v2_fixture import ORACLE, server

class Terminal:
    def __init__(self, executable, endpoint, directory, session, state, trace, renderer):
        self.trace = trace
        self.output = bytearray()
        self.screen = ""
        self.utf8 = codecs.getincrementaldecoder("utf-8")("replace")
        self.renderer = subprocess.Popen([renderer], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.render(rows=36, columns=110)
        state.mkdir()
        env = dict(os.environ, TERM="xterm-256color", HOME=str(state), OPENCODE_PASSWORD=PASSWORD)
        for key in ("config", "state", "data", "cache"):
            env[f"XDG_{key.upper()}_HOME"] = str(state / key)
        self.master, slave = pty.openpty()
        try:
            set_size(slave, 110, 36)
            self.process = subprocess.Popen(
                [str(executable), "--no-anim", "--no-discover", "--theme", "opcode42-dark",
                 "--url", endpoint, "--dir", str(directory), "--session", session],
                stdin=slave, stdout=slave, stderr=slave, env=env, start_new_session=True,
            )
        except BaseException:
            os.close(self.master)
            self.renderer.terminate()
            self.renderer.wait()
            raise
        finally:
            os.close(slave)

    def render(self, **update):
        self.renderer.stdin.write(json.dumps(update) + "\n")
        self.renderer.stdin.flush()
        line = self.renderer.stdout.readline()
        if not line:
            raise RuntimeError("terminal screen renderer exited")
        self.screen = json.loads(line)

    def resize(self, cols, rows):
        self.render(rows=rows, columns=cols)
        set_size(self.master, cols, rows)
        self.process.send_signal(signal.SIGWINCH)

    def send(self, data):
        mark = len(self.output)
        os.write(self.master, data)
        return mark

    def expect(self, text, after=0, timeout=10, *, present=True):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if len(self.output) > after and (text in self.screen) == present:
                return
            self.pump(min(0.1, max(0, deadline - time.monotonic())))
        state = "show" if present else "hide"
        raise RuntimeError(f"{self.trace.name}: terminal did not {state} {text!r}")

    def pump(self, duration=0):
        readable, _, _ = select.select([self.master], [], [], duration)
        if readable:
            try:
                chunk = os.read(self.master, 65536)
                self.output.extend(chunk)
                self.render(output=self.utf8.decode(chunk))
            except OSError:
                if self.process.poll() is None:
                    raise

    def snapshot(self, name):
        self.trace.with_name(self.trace.stem + "-" + name + ".txt").write_text(self.screen)

    def close(self):
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=3)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait(timeout=3)
        while select.select([self.master], [], [], 0)[0]:
            before = len(self.output)
            self.pump()
            if len(self.output) == before:
                break
        os.close(self.master)
        self.trace.write_bytes(self.output)
        self.trace.with_suffix(".txt").write_text(self.screen)
        self.renderer.stdin.close()
        self.renderer.wait(timeout=3)


def set_size(fd, cols, rows):
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))


def get(port, path):
    response = probe(port, "GET", path, "opencode")
    if response["status"] != 200:
        raise RuntimeError(f"{path} returned HTTP {response['status']}")
    return response["body"]["data"]


def poll(action, description, terminals=(), timeout=10):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        observed = action()
        if observed:
            return observed
        for terminal in terminals:
            terminal.pump()
        time.sleep(0.08)
    raise RuntimeError(f"Timed out waiting for {description}")


def capture(port, directory, temporary, output, exe, renderer):
    info = probe(port, "GET", "/api/info", "opencode")
    details = info.get("body")
    if info["status"] != 200 or not isinstance(details, dict) or not details.get("version"):
        raise RuntimeError("persistent terminal fixture needs verified V2 discovery")
    version_label = f"V2 · {details['version']}"
    created = probe(port, "POST", "/api/session", "opencode", {
        "title": "Persistent terminal keyboard fixture", "location": {"directory": str(directory)},
    })
    assert created["status"] == 200
    session = created["body"]["data"]["id"]
    route = f"/api/experimental/session/{session}/terminal"
    endpoint = f"http://127.0.0.1:{port}"

    def terminal(name):
        result = Terminal(exe, endpoint, directory, session, temporary / name, output / f"{name}.ansi", renderer)
        stack.callback(result.close)
        result.expect(version_label)
        return result

    with ExitStack() as stack:
        first = terminal("persistent-owner")
        mark = first.send(b"/persistent-terminal\r")
        [persistent] = poll(lambda: get(port, route), "the session-owned persistent shell", (first,))
        first.expect("persistent terminal · controller", mark)
        assert persistent["sessionID"] == session and persistent["status"] == "running"
        assert persistent["cwd"] == str(directory)
        persistent_id = persistent["id"]
        wanted = f"/api/experimental/persistent-pty/{persistent_id}"
        mark = first.send(
            rb"printf 'PERSISTENT %s \316\273\n' BEFORE; "
            rb"while [ ! -f .opcode42-persistent-resume-signal ]; do sleep 0.1; done; "
            rb"printf 'PERSISTENT %s \316\273\n' AFTER" + b"\r"
        )
        first.expect("PERSISTENT BEFORE λ", mark)
        first.expect("Ctrl+] to detach", first.send(b"\x1d"))
        first.expect("persistent terminal · controller", first.send(b"/detach-terminal\r"), present=False)
        first.snapshot("detached")

        before = get(port, wanted)["output"]["tail"]
        (directory / ".opcode42-persistent-resume-signal").touch()
        poll(lambda: get(port, wanted)["output"]["tail"] > before, "output after detach", (first,))
        mark = first.send(b"/persistent-terminal\r")
        first.expect("persistent terminal · controller", mark)
        first.expect("PERSISTENT AFTER λ", mark)
        assert first.screen.count("PERSISTENT BEFORE λ") == 1 and first.screen.count("PERSISTENT AFTER λ") == 1
        first.snapshot("resumed")
        assert [row["id"] for row in get(port, route)] == [persistent_id]
        initial_grid = get(port, wanted)["size"]
        first.resize(124, 44)
        grid = poll(
            lambda: (size if (size := get(port, wanted)["size"]) != initial_grid else None),
            "the persistent grid to resize", (first,),
        )
        mark = first.send(rb"""printf 'PERSISTENT GRID=%s\n' "$(stty size)" """ + b"\r")
        first.expect(f"PERSISTENT GRID={grid['rows']} {grid['cols']}", mark)
        first.snapshot("resized")

        second = terminal("persistent-observer")
        second.expect("persistent terminal · observer", second.send(b"/persistent-terminal\r"))
        second.expect("Ctrl+] to detach", second.send(b"\x1d"))
        second.expect("persistent terminal · controller", second.send(b"/takeover-terminal\r"))
        first.expect("persistent terminal · observer", mark)
        first.snapshot("demoted")
        second.snapshot("takeover")
        second.expect("Ctrl+] to detach", second.send(b"\x1d"))
        second.expect("persistent terminal · controller", second.send(b"/close-persistent-terminal\r"), present=False)
        assert get(port, route) == []

        # The normal terminal command remains on the standard terminal service.
        second.send(b"/terminal\r")
        standard = "/api/pty?" + urlencode({"location[directory]": str(directory)})
        poll(lambda: get(port, standard), "a standard shell", (second,))
        poll(lambda: "▌ terminal ⌨" in second.screen and "connecting…" not in second.screen,
             "the standard shell attachment", (second,))
        second.expect("STANDARD SHELL READY", second.send(b"printf 'STANDARD SHELL %s\\n' READY\r"))
        second.expect("to focus)", second.send(b"\x1d"))
        second.send(b"\x1d")
        poll(lambda: get(port, standard) == [], "standard shell deletion", (second,))
        assert get(port, route) == []
        return {"session": session, "persistent_terminal": persistent_id,
                "initial_grid": initial_grid, "resized_grid": grid,
                "verified": ["detach", "replay", "resize", "observe", "takeover", "remove", "standard-shell"]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("oracle_file", type=Path)
    parser.add_argument("opcode_tui", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    exe = args.opcode_tui.resolve(strict=True)
    archive = args.oracle_file.resolve(strict=True)
    args.output.mkdir(parents=True, exist_ok=True)
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    arch = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{arch}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no pinned release for {host}")
    with tempfile.TemporaryDirectory(prefix="opcode42-persistent-tui-") as tmp:
        temporary = Path(tmp).resolve()
        binary = archive if sha256(archive) == metadata.get("binary_sha256") else install_binary(archive, metadata, temporary)
        renderer = temporary / "terminal-screen"
        subprocess.run(["go", "build", "-o", renderer, "./tools/tui-shots/terminal-screen"], cwd=REPO, check=True)
        with server(binary, oracle["capture"], temporary / "server", args.output / "daemon.log",
                    "Persistent terminal TUI λ") as (port, directory, _):
            try:
                report = capture(port, directory, temporary, args.output, exe, renderer)
            finally:
                response = probe(port, "POST", "/api/experimental/persistent-pty/shutdown", "opencode")
                assert response["status"] in (204, 503)
        report.update({"oracle": ORACLE, "binary_sha256": sha256(binary), "tui_sha256": sha256(exe)})
        (args.output / "persistent-pty.json").write_text(json.dumps(report, indent=2) + "\n")


if __name__ == "__main__":
    main()
