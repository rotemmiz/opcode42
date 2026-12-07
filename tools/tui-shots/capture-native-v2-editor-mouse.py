#!/usr/bin/env python3
"""Exercise editor handoff, mouse input and clipboard transport on a real V2 TUI."""

import argparse
import base64
from contextlib import contextmanager
import copy
import getpass
import json
import os
from pathlib import Path
import platform
import re
import runpy
import shlex
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

import pexpect

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
sys.dont_write_bytecode = True
sys.path.insert(0, str(REPO / "conformance" / "rewrite"))
from capture import PASSWORD, install_binary, probe, sha256
from capture_tui_bootstrap import ORACLE, ROOT, normalize, seed_transcript, server, scripted_model

LOAD = runpy.run_path(str(HERE / "capture-native-v2-load.py"))
Terminal = LOAD["Terminal"]
request = LOAD["request"]
create_session = LOAD["create_session"]
EDIT_STAGED = "Staged editor draft"
EDIT_FIRST = "Typed in the fixture editor"
EDIT_SECOND = "Second line preserved"
EDIT_SUFFIX = " and keyed after return"
TAIL = "Mouse transcript tail"
COPY_TITLE = "Mouse copy target"
COPY_TEXT = COPY_TITLE + "\nExact clipboard text λ · 日本語 ✅"
REPLY = "scripted turn complete"
OSC52 = re.compile(rb"\x1b\]52;[^;]*;([A-Za-z0-9+/=]+)(?:\x07|\x1b\\)")


@contextmanager
def terminal(output, directory, executable, renderer, port, session, *, settings=None, ssh=None,
             wrapper=(), flags=()):
    output.mkdir()
    home = directory.parent / f"{output.name}-client"
    home.mkdir()
    scoped = {"HOME": str(home), "TERM": "xterm-256color", "OPENCODE_PASSWORD": PASSWORD,
              "OPENCODE_DISABLE_MOUSE": "", **(settings or {})}
    for name in ("data", "config", "state", "cache"):
        scoped[f"XDG_{name.upper()}_HOME"] = str(home / name)
    command = [str(executable), "--no-anim", "--no-discover", "--url", f"http://127.0.0.1:{port}",
               "--dir", str(directory), "--session", session, "--theme", "opcode42-dark", *flags]
    environment = {**os.environ, **scoped}
    if scoped.get("COLORTERM") == "truecolor":
        environment.pop("NO_COLOR", None)
    if ssh is None:
        environment.pop("SSH_CONNECTION", None)
        environment.pop("SSH_TTY", None)
        command = [*wrapper, *command]
    else:
        remote = ["env", *[f"{key}={value}" for key, value in scoped.items()], *command]
        command = [*ssh, 'test -n "$SSH_TTY" && test -t 0 && exec ' + shlex.join(remote)]
    with (output / "terminal.raw").open("wb") as raw, (output / "actions.jsonl").open("w") as steps, \
            subprocess.Popen([renderer], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as render:
        child = pexpect.spawn(command[0], command[1:], env=environment, dimensions=(24, 80), echo=False)
        term = Terminal(child, render, raw, steps, output)
        try:
            yield term
        finally:
            child.close(force=True)
            render.stdin.close()
            render.terminate()


def verify_editor(output, directory, executable, renderer, port):
    session, title = "ses_tui_editor_fixture", "TUI editor fixture"
    create_session(port, directory, session, title)
    editor = directory.parent / "fixture-editor"
    witness = directory.parent / "editor-input"
    editor.write_text(f'''#!/bin/sh
set -eu
test -t 0 && test -t 1
cat "$1" > "$OPCODE_EDITOR_WITNESS"
printf '\\nEDITOR FIXTURE READY\\n'
IFS= read -r edited
printf '%s\\n%s\\n' "$edited" {shlex.quote(EDIT_SECOND)} > "$1"
''')
    editor.chmod(0o700)
    settings = {"VISUAL": str(editor), "EDITOR": str(editor), "OPCODE_EDITOR_WITNESS": str(witness)}
    with terminal(output, directory, executable, renderer, port, session, settings=settings) as term:
        term.wait("editor fixture session attached", lambda: title in term.screen and "V2 · 2.4.5" in term.screen)
        term.send(EDIT_STAGED.encode())
        term.wait("original draft in the composer", lambda: EDIT_STAGED in term.screen)
        term.capture("staged-draft")
        term.send(b"\x18e")
        term.wait("external editor running in the terminal", lambda: "EDITOR FIXTURE READY" in term.screen)
        original = witness.read_text()
        assert original == EDIT_STAGED, original
        term.capture("external-editor")
        term.send(EDIT_FIRST.encode() + b"\r")
        term.wait("edited multiline draft in the returned TUI",
                  lambda: title in term.screen and EDIT_FIRST in term.screen and EDIT_SECOND in term.screen)
        term.send(EDIT_SUFFIX.encode())
        term.wait("keyboard focus returned to the composer", lambda: EDIT_SECOND + EDIT_SUFFIX in term.screen)
        term.capture("composer-return")
        term.send(b"\r")
        path = f"/api/session/{session}"
        term.wait("reply to editor-backed draft", lambda: REPLY in term.screen)
        term.wait("editor-backed turn finished", lambda: request(port, path)["data"].get("outcome") == "succeeded")
        term.capture("editor-turn-complete")
        rows = request(port, path + "/message?order=asc")["data"]
        expected = EDIT_FIRST + "\n" + EDIT_SECOND + EDIT_SUFFIX
        assert [row["text"] for row in rows if row["type"] == "user"] == [expected], rows
        assert [part["text"] for row in rows if row["type"] == "assistant"
                for part in row["content"] if part["type"] == "text"] == [REPLY], rows
        return {"original_editor_buffer": original, "submitted": expected, "durable_messages": rows}


def xy(screen, text, *, within=None):
    for y, line in enumerate(screen.splitlines(), 1):
        start = line.find(text) if within is None else line.find(text, within[0] + 1, within[1])
        if start >= 0:
            return start + 1, y
    return None


def modal_bounds(screen):
    for line in screen.splitlines():
        left = line.find("╭")
        right = line.find("╮", left + 1)
        if left >= 0 and right >= 0:
            return left, right
    return None


def click(term, text):
    point = xy(term.screen, text, within=modal_bounds(term.screen))
    assert point is not None, text
    x, y = point
    term.send(f"\x1b[<0;{x};{y}M\x1b[<0;{x};{y}m".encode())


def mouse_seed(port, directory, session):
    project = request(port, "/api/location")["project"]
    seed = seed_transcript(project["id"], str(directory))
    seed["info"].update(id=session, title="TUI mouse fixture")
    user, assistant = seed["messages"][:2]
    history = []
    for index in range(20):
        row = copy.deepcopy(user if index % 2 == 0 else assistant)
        row["id"] = f"msg_{session.removeprefix('ses_')}_{index:02d}"
        timestamp = 1730000000000 + index
        row["time"] = {"created": timestamp}
        if row["type"] == "user":
            row["text"] = COPY_TEXT if index == 4 else f"Mouse transcript prompt {index:02d}"
        else:
            text = TAIL if index == 19 else f"Mouse transcript response {index:02d}"
            row["time"]["completed"] = timestamp
            row["content"] = [{"type": "text", "text": text}]
        history.append(row)
    seed["messages"] = history
    seed["info"]["time"]["updated"] = history[-1]["time"]["created"]
    assert request(port, "/api/experimental/session/import", "POST", seed) is not None


def raw_since(term, offset):
    term.raw.flush()
    with (term.output / "terminal.raw").open("rb") as trace:
        trace.seek(offset)
        return trace.read()


def terminal_mouse_modes(trace, state):
    modes = set()
    for match in re.finditer(rb"\x1b\[\?([0-9;]+)" + state, trace):
        modes.update(match[1].split(b";"))
    return modes


def select_mouse_mode(term, action, state):
    query = "terminal text selection"

    def results():
        lines = term.screen.splitlines()
        search = next((index for index, line in enumerate(lines) if "Search  " + query in line), None)
        footer = next((index for index, line in enumerate(lines) if "enter select" in line), None)
        if search is None or footer is None:
            return []
        bounds = modal_bounds(term.screen)
        if bounds is None:
            return []
        left, right = bounds
        return [line[left + 1:right].strip() for line in lines[search + 1:footer]
                if line[left + 1:right].strip()]

    term.send(b"\x10")
    term.wait("command palette opened", lambda: "Commands" in term.screen and "Search  /" in term.screen)
    term.send(query.encode())
    term.wait(f"search found only {action} terminal text selection",
              lambda: results() == [f"{action} {query}"])
    term.capture(f"palette-{action.lower()}-text-selection")
    checkpoint = term.raw.tell()
    term.send(b"\r")
    term.wait(f"Enter selected {action} and changed terminal mouse reporting",
              lambda: {b"1003", b"1006"} <= terminal_mouse_modes(raw_since(term, checkpoint), state)
              and "Search  " + query not in term.screen)


def verify_mouse(output, directory, executable, renderer, port):
    session = "ses_tui_mouse_fixture"
    mouse_seed(port, directory, session)
    output.mkdir()
    sizes = ((24, 80), (40, 100), (45, 140))
    color = {"COLORTERM": "truecolor", "CLICOLOR_FORCE": "1"}
    with terminal(output / "clipboard-disabled", directory, executable, renderer, port, session,
                  settings=color, flags=("--no-osc52",)) as term:
        term.wait("tail visible with clipboard writing disabled", lambda: TAIL in term.screen)
        verify_mouse_copy(term, clipboard_enabled=False)
    for rows, cols in sizes:
        path = output / f"{cols}x{rows}"
        with terminal(path, directory, executable, renderer, port, session, settings=color) as term:
            term.wait("tail visible on attach", lambda: TAIL in term.screen and "V2 · 2.4.5" in term.screen)
            if term.size != (rows, cols):
                frame = term.resize(rows, cols)
                term.wait("resized transcript and tail visible", lambda: term.frame > frame and TAIL in term.screen)
            verify_mouse_copy(term)
            assert {b"1003", b"1006"} <= terminal_mouse_modes(raw_since(term, 0), b"h")
            if (rows, cols) == sizes[0]:
                select_mouse_mode(term, "Enable", b"l")
                select_mouse_mode(term, "Disable", b"h")
    return {"session": session, "sgr_scroll": True, "sgr_hover_select": True,
            "sgr_copy_click": True, "osc52_text": COPY_TEXT,
            "disabled_copy_reported_without_osc52": True,
            "terminal_sizes_columns_rows": [[cols, rows] for rows, cols in sizes],
            "palette_search": "terminal text selection", "palette_result_count": 1,
            "enter_released_and_restored_sgr_mouse_modes": [1003, 1006]}


def verify_mouse_copy(term, *, clipboard_enabled=True):
    term.capture("wheel-before")
    term.send(b"\x1b[<64;14;9M" * 5)
    term.wait("SGR wheel moves away from the transcript tail",
              lambda: TAIL not in term.screen and "Mouse transcript response" in term.screen)
    term.capture("wheel-after")

    term.send(b"\x18g")

    def target():
        bounds = modal_bounds(term.screen)
        return xy(term.screen, COPY_TITLE, within=bounds) if bounds else None

    term.wait("target row visible inside the timeline", lambda: "Timeline" in term.screen and target())
    x, y = target()
    before = term.frame
    term.send(f"\x1b[<35;{x};{y}M".encode())
    term.wait("mouse movement drew a fresh selection", lambda: "Timeline" in term.screen and term.frame > before)
    # Enter opens the hovered row's actions. The clipboard payload identifies the row.
    term.send(b"\r")
    term.wait("selected timeline row actions", lambda: "Message Actions" in term.screen and "Copy  message text" in term.screen)
    term.capture("selected-message")
    checkpoint = term.raw.tell()
    click(term, "Copy  message text")
    feedback = "copy sent to terminal" if clipboard_enabled else "clipboard copy is disabled"
    term.wait(feedback, lambda: feedback in term.screen, timeout=5)
    payload = OSC52.findall(raw_since(term, checkpoint))
    expected = [COPY_TEXT.encode()] if clipboard_enabled else []
    assert list(map(base64.b64decode, payload)) == expected, payload
    term.capture("copied" if clipboard_enabled else "copy-disabled")


def verify_terminal_selection(output, directory, executable, renderer, port):
    session = "ses_tui_screen_selection"
    mouse_seed(port, directory, session)
    with tempfile.TemporaryDirectory(prefix="ocr-screen-", dir="/private/tmp") as temporary:
        screen_home = Path(temporary)
        buffer = screen_home / "copy"
        settings = {"SCREENDIR": str(screen_home), "OPENCODE_DISABLE_MOUSE": "1"}
        name = "opcode42-fixture-copy"
        wrapper = ("/usr/bin/screen", "-q", "-c", "/dev/null", "-S", name, "-m")
        control = ["/usr/bin/screen", "-S", name, "-X"]
        screen_env = {**os.environ, "SCREENDIR": str(screen_home)}
        try:
            with terminal(output, directory, executable, renderer, port, session,
                          settings=settings, wrapper=wrapper) as term:
                term.wait("live transcript visible in Screen", lambda: TAIL in term.screen and "V2 · 2.4.5" in term.screen)
                term.send(b"\x01[")
                term.wait("Screen's visual copy mode opened", lambda: "Copy mode" in term.screen)
                term.send(b"?" + TAIL.encode() + b"\r")
                term.wait("Screen finished backward search",
                          lambda: "Search backward" not in term.screen and TAIL in term.screen)
                checkpoint = term.raw.tell()
                term.send(b" " + str(len(TAIL) - 1).encode() + b"l")
                term.wait("Screen highlighted the marked text",
                          lambda: b"\x1b[7m" + TAIL.encode() in raw_since(term, checkpoint))
                term.capture("terminal-selection")
                checkpoint = term.raw.tell()
                term.send(b" ")
                copied = f"Copied {len(TAIL)} characters into buffer".encode()
                term.wait("Screen copied the marked text", lambda: copied in raw_since(term, checkpoint))
                subprocess.run([*control, "writebuf", str(buffer)], env=screen_env, check=True)
                term.wait("the terminal selection buffer was exported", buffer.is_file)
                selected = buffer.read_text()
                assert selected.rstrip("\n") == TAIL, selected
                (output / "copied-text.txt").write_text(selected)
                return {"terminal": "GNU Screen", "selected_text": selected, "operator": "host copy mode"}
        finally:
            subprocess.run([*control, "quit"], env=screen_env, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, check=False)


@contextmanager
def loopback_ssh(root, log):
    root.mkdir()
    host, identity = root / "host", root / "identity"
    for key in (host, identity):
        subprocess.run(["/usr/bin/ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key], check=True)
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    username = getpass.getuser()
    known = root / "known_hosts"
    known.write_text(f"[127.0.0.1]:{port} " + host.with_suffix(".pub").read_text())
    config = root / "sshd_config"
    config.write_text(f"""AddressFamily inet
ListenAddress 127.0.0.1
Port {port}
HostKey {host}
AuthorizedKeysFile {identity.with_suffix(".pub")}
PidFile {root / "sshd.pid"}
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
UsePAM no
AllowUsers {username}
""")
    subprocess.run(["/usr/sbin/sshd", "-t", "-f", config], check=True)
    with log.open("w") as output, subprocess.Popen(
        ["/usr/sbin/sshd", "-D", "-e", "-f", config], stdout=output, stderr=output
    ) as daemon:
        try:
            for _ in range(50):
                if daemon.poll() is not None:
                    raise RuntimeError(f"loopback sshd stopped: {log}")
                try:
                    socket.create_connection(("127.0.0.1", port), timeout=0.2).close()
                    break
                except OSError:
                    time.sleep(0.1)
            else:
                raise RuntimeError(f"loopback sshd did not become ready: {log}")
            yield ["/usr/bin/ssh", "-F", "/dev/null", "-tt", "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
                   "-o", f"UserKnownHostsFile={known}", "-o", "StrictHostKeyChecking=yes",
                   "-i", str(identity), "-p", str(port), f"{username}@127.0.0.1"]
        finally:
            daemon.terminate()
    log.write_text(log.read_text().replace(username, "fixture-user").replace(str(root), "/fixture/ssh"))


def verify_ssh(output, directory, executable, renderer, port, ssh):
    session, title = "ses_tui_ssh_fixture", "TUI loopback SSH fixture"
    create_session(port, directory, session, title)
    scope = urlencode({"location[directory]": str(directory)})
    marker = "LOOPBACK SSH NATIVE SHELL"
    with terminal(output, directory, executable, renderer, port, session, ssh=ssh) as term:
        term.wait("TUI attached through a real SSH controlling tty", lambda: title in term.screen and "V2 · 2.4.5" in term.screen)
        term.send(b"\x18`")
        term.wait("native shell through SSH is ready", lambda: "terminal" in term.screen and "connecting" not in term.screen)
        term.send(b"printf 'LOOPBACK SSH %s\\n' 'NATIVE SHELL'; stty size\r")
        term.wait("native shell output crossed SSH", lambda: marker in term.screen)
        info, = request(port, f"/api/pty?{scope}")["data"]
        assert info["status"] == "running", info
        term.capture("ssh-native-shell")
        term.send(b"exit 7\r")
        term.wait("shell exit crossed SSH", lambda: "shell exited 7" in term.screen)
        term.send(b"Back from the SSH shell")
        term.wait("SSH keyboard focus back in the composer", lambda: "Back from the SSH shell" in term.screen)
        term.capture("ssh-composer-return")
        term.send(b"\x1d")
        term.wait("closing the shell removed the released PTY",
                  lambda: request(port, f"/api/pty?{scope}")["data"] == [])
        return {"transport": "loopback OpenSSH with controlling tty", "pty_id": info["id"],
                "shell_marker": marker, "exit_status": 7}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 archive")
    parser.add_argument("output", type=Path)
    parser.add_argument("--journey", choices=("all", "editor", "mouse", "selection", "ssh"), default="all")
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    machine = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    if host not in oracle["archives"]:
        parser.error(f"no released archive pinned for {host}")
    with tempfile.TemporaryDirectory(prefix="opcode42-tui-editor-mouse-") as temp:
        state = Path(temp).resolve()
        binary = install_binary(args.archive, oracle["archives"][host], state)
        executable, renderer = state / "opcode-tui", state / "terminal-screen"
        subprocess.run(["go", "build", "-o", executable, "./cmd/opcode-tui"], cwd=REPO, check=True)
        subprocess.run(["go", "build", "-o", renderer, "./tools/tui-shots/terminal-screen"], cwd=REPO, check=True)

        def prepare(directory, env):
            env.update(SHELL="/bin/sh", PS1="fixture> ")
            (Path(env["HOME"]) / ".profile").write_text("PS1='fixture> '\nexport PS1\n")
            return directory

        with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=[150, 600, 600]) as model:
            with server(binary, oracle["capture"], state / "daemon", output / "opencode.log",
                        "TUI acceptance fixture", model_config=model, prepare=prepare) as (port, directory, _):
                evidence = {"oracle": ORACLE, "binary_sha256": sha256(binary), "executable_sha256": sha256(executable)}

                def save():
                    record = normalize(evidence, {str(directory): "/fixture/TUI acceptance"})
                    (output / "evidence.json").write_text(json.dumps(record, indent=2) + "\n")

                if args.journey in {"all", "editor"}:
                    evidence["editor"] = verify_editor(output / "editor", directory, executable, renderer, port)
                    save()
                if args.journey in {"all", "mouse"}:
                    evidence["mouse"] = verify_mouse(output / "mouse", directory, executable, renderer, port)
                    save()
                if args.journey in {"all", "selection"}:
                    evidence["selection"] = verify_terminal_selection(
                        output / "selection", directory, executable, renderer, port,
                    )
                    save()
                if args.journey in {"all", "ssh"}:
                    with loopback_ssh(state / "ssh", output / "sshd.log") as ssh:
                        evidence["ssh"] = verify_ssh(output / "ssh", directory, executable, renderer, port, ssh)
                    save()
    print(output)


if __name__ == "__main__":
    main()
