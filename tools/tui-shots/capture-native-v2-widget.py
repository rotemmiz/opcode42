#!/usr/bin/env python3
"""Capture a native Solid widget and its F9 binding in the released OpenCode TUI against a verified V2 daemon."""

import argparse
import json
import os
from pathlib import Path
import platform
import runpy
import subprocess
import sys
import tempfile

import pexpect

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
FIXTURE = HERE / "fixture-v2-widget"
HARNESS = runpy.run_path(str(HERE / "capture-native-v2-load.py"))
REPO, ROOT, ORACLE = (HARNESS[name] for name in ("REPO", "ROOT", "ORACLE"))
from capture_tui_bootstrap import terminal_evidence
from v2_daemon import select_daemon
SIZE = (35, 112)
INITIAL = "OPCODE42 NATIVE SOLID WIDGET"
UPDATED = "OPCODE42 WIDGET KEYBOARD PASS"


def capture(output, home, binary, renderer, port, workspace, version):
    config = {"plugins": [{"package": str(FIXTURE)}]}
    cli_config = home / "config" / "opencode" / "cli.json"
    cli_config.parent.mkdir(parents=True)
    cli_config.write_text(json.dumps(config, indent=2) + "\n", encoding="utf-8")

    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(home),
        "TMPDIR": str(home),
        "TERM": "xterm-256color",
        "CI": "1",
        "OPENCODE_DISABLE_AUTOUPDATE": "true",
        "OPENCODE_DISABLE_MODELS_FETCH": "true",
        "OPENCODE_PASSWORD": HARNESS["PASSWORD"],
        **{f"XDG_{name.upper()}_HOME": str(home / name) for name in ("config", "data", "state", "cache")},
    }
    args = ["--server", f"http://127.0.0.1:{port}", str(workspace)]
    with (output / "terminal.raw").open("wb") as raw, (output / "actions.jsonl").open("w") as steps, \
            subprocess.Popen([renderer], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as screen:
        child = None
        try:
            child = pexpect.spawn(str(binary), args, env=env, dimensions=SIZE, echo=False)
            term = HARNESS["Terminal"](child, screen, raw, steps, output)
            term.size = SIZE
            term.render(rows=SIZE[0], columns=SIZE[1])
            term.wait("stock build and native Solid widget visible",
                      lambda: INITIAL in term.screen and version in term.screen)
            term.capture("before-f9")
            term.send(b"\x1b[20~")  # xterm F9
            term.wait("F9 updates the Solid widget",
                      lambda: UPDATED in term.screen and INITIAL not in term.screen)
            term.capture("after-f9")
        finally:
            if child is not None:
                child.close(force=True)
            screen.stdin.close()
            screen.wait(timeout=5)
    return {"argv": [str(binary), *args], "client_cli_config": config, "keyboard": "F9",
            "widget_before": INITIAL, "widget_after": UPDATED}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 archive")
    parser.add_argument("output", type=Path)
    parser.add_argument("--candidate", type=Path, help="local daemon executable for the released client to attach to")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for --candidate")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    machine = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no release pinned for {host}")
    digest = HARNESS["sha256"]
    archive_digest = digest(args.archive)
    if archive_digest != metadata["sha256"]:
        parser.error("upstream client requires the checksum-pinned release archive")

    with tempfile.TemporaryDirectory(prefix="opcode42-tui-native-widget-") as temporary:
        state = Path(temporary).resolve()
        try:
            daemon = select_daemon(args.candidate or args.archive, args.candidate_config, state)
        except (ValueError, OSError) as error:
            parser.error(str(error))
        binary = (daemon.binary if args.candidate is None else
                  HARNESS["install_binary"](args.archive, metadata, state))
        renderer = state / "terminal-screen"
        subprocess.run(["go", "build", "-o", renderer, "./tools/tui-shots/terminal-screen"], cwd=REPO, check=True)
        with HARNESS["server"](daemon.binary, daemon.settings, state / "daemon", output / "opencode.log",
                               "Native widget workspace") as (port, workspace, _):
            request = HARNESS["request"]
            daemon_version = request(port, "/api/info")["version"]
            plugins = request(port, "/api/plugin")["data"]
            if plugins:
                raise RuntimeError("The native widget fixture requires an empty server plugin catalog")
            client_version = ORACLE.removeprefix("v")
            result = capture(output, state / "client", binary, renderer, port, workspace, client_version)
        evidence = {**terminal_evidence(daemon, binary), "version": daemon_version, "client_version": client_version,
                    "runtime": "stock OpenCode TUI (OpenTUI/Solid)",
                    "platform": host, "archive_sha256": archive_digest,
                    "server_plugins": plugins, "model_calls": 0,
                    "fixture_sha256": {name: digest(FIXTURE / name) for name in ("package.json", "widget.tsx")},
                    **result}
        (output / "evidence.json").write_text(json.dumps(evidence, indent=2) + "\n", encoding="utf-8")
    print(output)


if __name__ == "__main__":
    main()
