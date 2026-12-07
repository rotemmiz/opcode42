#!/usr/bin/env python3
"""Verify the real TUI URL picker and saved reconnect against a verified V2 daemon."""

import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import tempfile
import time

import pexpect

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
HARNESS = runpy.run_path(str(HERE / "capture-native-v2-load.py"))
REPO = HARNESS["REPO"]
PASSWORD = HARNESS["PASSWORD"]
WRONG_PASSWORD = "wrong-disposable-fixture-password"
SERVICE_TYPES = ("_http._tcp", "_opencode._tcp")
AUTH_PROMPT = "Check the OpenCode server password"
SESSION_TITLE = "Saved connect fixture"
TRANSCRIPT = "Saved connect durable transcript"
from capture_tui_bootstrap import seed_transcript, terminal_badge, terminal_evidence
from v2_daemon import select_daemon


def isolated_environment(home):
    return {**os.environ, "HOME": str(home),
            **{f"XDG_{name.upper()}_HOME": str(home / name) for name in ("data", "config", "state", "cache")}}


@contextmanager
def terminal(output, home, directory, executable, renderer, password):
    output.mkdir()
    environment = {**isolated_environment(home), "TERM": "xterm-256color", "OPENCODE_PASSWORD": password}
    environment.pop("OPENCODE_TUI_CONFIG", None)
    args = ["--no-anim", "--no-discover", "--dir", str(directory), "--continue", "--theme", "opcode42-dark"]
    with (output / "terminal.raw").open("wb") as raw, (output / "actions.jsonl").open("w") as steps, \
            subprocess.Popen([renderer], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as render:
        child = pexpect.spawn(str(executable), args, env=environment, dimensions=(24, 80), echo=False)
        try:
            yield HARNESS["Terminal"](child, render, raw, steps, output)
        finally:
            child.close(force=True)
            render.stdin.close()
            render.terminate()


def choose_url(term, endpoint):
    term.wait("first-run Connect picker offers the URL field",
              lambda: "Daemon URL" in term.screen and "tab URL/list" in term.screen)
    term.capture("first-run-picker")
    term.send(b"\t\x15://\r")
    term.wait("invalid URL is explained in the still-open picker",
              lambda: "invalid server URL" in term.screen and "Daemon URL" in term.screen)
    term.capture("invalid-url")
    term.send(b"\x15" + endpoint.encode())
    term.wait("typed loopback URL visible in picker", lambda: endpoint in term.screen and "Daemon URL" in term.screen)
    term.capture("entered-url")
    term.send(b"\r")


def assert_connected(term, badge):
    term.wait("verified V2 version and existing durable session visible",
              lambda: badge in term.screen and SESSION_TITLE in term.screen and TRANSCRIPT in term.screen)
    assert "Daemon URL" not in term.screen, term.screen
    term.capture("authenticated-session")


def read_profile(home):
    files = list(home.rglob("tui-kv.json"))
    if not files:
        return {}
    profile, = files
    data = profile.read_text()
    assert PASSWORD not in data and WRONG_PASSWORD not in data, "fixture credential persisted in local profile"
    return json.loads(data)


def verify_picker(output, state, directory, executable, renderer, port, badge):
    request = HARNESS["request"]
    configuration = request(port, "/api/location")
    transcript = seed_transcript(configuration["project"]["id"], str(directory))
    transcript["info"]["title"] = SESSION_TITLE
    transcript["messages"][-1]["content"][-1]["text"] = TRANSCRIPT
    request(port, "/api/experimental/session/import", "POST", transcript)
    home = state / "tui-home"
    home.mkdir()
    endpoint = f"http://127.0.0.1:{port}"
    with terminal(output / "retry", home, directory, executable, renderer, WRONG_PASSWORD) as term:
        choose_url(term, endpoint)
        child_pid = term.child.pid
        term.wait("bad Basic password opened the focused password dialog",
                  lambda: AUTH_PROMPT in term.screen and "enter connect · esc cancel" in term.screen
                  and "V2 · " not in term.screen)
        term.capture("authentication-rejected")
        assert "server_url" not in read_profile(home)

        # Use normal PTY keys without recording even the disposable password.
        term.record("input", data="[redacted password keys]")
        term.child.send(PASSWORD.encode())
        mask = "*" * len(PASSWORD)
        term.wait("password input rendered one mask character per key",
                  lambda: AUTH_PROMPT in term.screen and mask in term.screen)
        assert PASSWORD not in term.screen, "password visible in the terminal"
        term.capture("masked-password")
        term.send(b"\r")
        assert_connected(term, badge)
        assert term.child.pid == child_pid
        assert read_profile(home)["server_url"] == endpoint
        term.raw.flush()
        raw = (term.output / "terminal.raw").read_bytes()
        assert not any(secret.encode() in raw for secret in (PASSWORD, WRONG_PASSWORD)), "password in PTY output"

    with terminal(output / "saved", home, directory, executable, renderer, PASSWORD) as term:
        assert_connected(term, badge)
        term.raw.flush()
        assert b"Daemon URL" not in (term.output / "terminal.raw").read_bytes()
        assert read_profile(home)["server_url"] == endpoint
    assert '"action": "input"' not in (output / "saved" / "actions.jsonl").read_text()
    return {"endpoint": endpoint, "rejected_with": AUTH_PROMPT, "invalid_url_kept_picker": True, "failed_url_saved": False,
            "retry": "masked password entered and accepted in the same process",
            "mask_character_count": len(PASSWORD),
            "saved_reconnect": "new process with no URL flag or keyboard input",
            "password_persisted": False, "session": transcript["info"]["id"], "reply": TRANSCRIPT}


def observe_mdns(binary, output, home, port):
    env = isolated_environment(home)
    flags = subprocess.run([binary, "serve", "--hostname", "127.0.0.1", "--port", "0", "--mdns"],
                           env=env, capture_output=True, text=True, timeout=5)
    cli = flags.stdout + flags.stderr
    (output / "released-mdns-flag.txt").write_text(cli)
    # A digest-pinned release check. An unexpectedly accepted flag would require
    # a separate native advertisement run rather than implying support here.
    assert "Unrecognized flag: --mdns" in cli, cli
    result = {"listener": "127.0.0.1", "serve_mdns_flag_rejected": True, "flag_exit_status": flags.returncode}
    dns_sd = shutil.which("dns-sd")
    if dns_sd is None:
        return {**result, "browser": "dns-sd unavailable"}
    browsers = {}
    names = (f"opencode-{port}", f"opcode42-{port}")
    processes = {service: pexpect.spawn(dns_sd, ["-B", service, "local."], encoding="utf-8")
                 for service in SERVICE_TYPES}
    try:
        time.sleep(6)
        for service, process in processes.items():
            ended = process.expect([pexpect.EOF, pexpect.TIMEOUT], timeout=0.2) == 0
            browse_log = process.before
            fixture_records = [line for line in browse_log.splitlines() if line.rstrip().endswith(names)]
            started = "Browsing for" in browse_log
            browsers[service] = {"browser_started": started, "wait_seconds": 6,
                                 "remained_running": not ended, "fixture_records": fixture_records}
            assert started and not ended, f"DNS-SD browse failed for {service}"
        return {**result, "browser": "dns-sd", "instance_names_checked": names, "service_types": browsers}
    finally:
        for process in processes.values():
            process.close(force=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode archive or candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a local daemon executable")
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="opcode42-tui-connect-") as temporary:
        state = Path(temporary).resolve()
        try:
            daemon = select_daemon(args.archive, args.candidate_config, state)
        except (ValueError, OSError) as error:
            parser.error(str(error))
        executable, renderer = state / "opcode-tui", state / "terminal-screen"
        for target, package in ((executable, "./cmd/opcode-tui"), (renderer, "./tools/tui-shots/terminal-screen")):
            subprocess.run(["go", "build", "-o", target, package], cwd=REPO, check=True)
        with HARNESS["scripted_model"](state / "provider", output / "provider.log") as model:
            with HARNESS["server"](daemon.binary, daemon.settings, state / "daemon", output / "opencode.log",
                                   "TUI connect fixture", model_config=model) as (port, directory, _):
                evidence = terminal_evidence(daemon, executable)
                if args.candidate_config is None:
                    evidence["mdns"] = observe_mdns(daemon.binary, output, state / "flags", port)
                else:
                    evidence["mdns"] = {"scope": "released OpenCode CLI flag and loopback advertisement observation",
                                        "status": "pinned release only"}
                report = output / "evidence.json"
                report.write_text(json.dumps(evidence, indent=2) + "\n")
                evidence["picker"] = verify_picker(
                    output, state, directory, executable, renderer, port, terminal_badge(daemon.settings),
                )
                report.write_text(json.dumps(evidence, indent=2) + "\n")
    print(output)


if __name__ == "__main__":
    main()
