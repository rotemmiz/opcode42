#!/usr/bin/env python3
"""Verify a portable TUI command plugin against a pinned release or local V2 candidate."""

import argparse
import json
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
sys.dont_write_bytecode = True
sys.path.insert(0, str(REPO / "conformance" / "rewrite"))
from capture import probe, sha256
from capture_tui_bootstrap import normalize, server, scripted_model, terminal_badge, terminal_evidence
from v2_daemon import select_daemon

PLUGIN = "opcode42-tui-extension-fixture"
COMMAND = "fixture-extension"
DESCRIPTION = "Run the portable fixture extension"
ARGUMENT = "keyboard fixture marker"
SESSION = "ses_tui_portable_extension"
REPLY = "scripted turn complete"


def request(port, path, method="GET", body=None):
    result = probe(port, method, path, "opencode", body)
    if result["status"] != 200 or result["media_type"] != "application/json":
        raise RuntimeError(f"{method} {path}: {result}")
    return result["body"]


def verify(port, directory, output, client_state, executable, badge):
    location = urlencode({"location[directory]": str(directory)})
    commands_path = "/api/command?" + location
    # The server may discover plugin contributions asynchronously on first use.
    deadline = time.monotonic() + 12
    while time.monotonic() < deadline:
        commands = request(port, commands_path)["data"]
        match = [item for item in commands if item.get("name") == COMMAND and item.get("description") == DESCRIPTION]
        plugins = request(port, "/api/plugin?" + location)["data"]
        registered = [item for item in plugins
                      if item.get("id") == PLUGIN and item["state"]["status"] == "active"]
        if match and registered:
            break
        time.sleep(0.15)
    else:
        raise RuntimeError(f"portable plugin did not become active: commands={match}, plugins={registered}")
    assert len(match) == 1, match
    assert len(registered) == 1, registered
    extension = registered[0]
    assert extension["source"]["type"] == "local" and extension["features"]["server"], extension

    rpc_path = f"/api/rpc/{PLUGIN}/status?{location}"
    before = request(port, rpc_path, "POST", {"input": {}})
    assert before == {"output": {"command": COMMAND, "last": None}}, before
    session = request(port, "/api/session", "POST", {
        "id": SESSION,
        "title": "TUI portable extension fixture",
        "location": {"directory": str(directory)},
        "model": {"providerID": "fixture", "id": "scripted"},
    })["data"]
    assert session["id"] == SESSION, session

    harness = runpy.run_path(str(HERE / "capture-native-v2.py"))
    harness["capture"](output, client_state, executable, f"http://127.0.0.1:{port}", directory,
                       "native-extension", ["--session", SESSION], f'''Type "/{COMMAND}"
Sleep 600ms
Screenshot extension-discovery.png
Type " {ARGUMENT}"
Enter
Sleep 4s
Screenshot extension-complete.png''')
    expected = f"Portable extension transformed: {ARGUMENT}"
    harness["assert_rendered"](output / "native-extension.ascii", badge)
    harness["assert_rendered"](output / "native-extension.ascii", DESCRIPTION, expected, REPLY, ordered=True)

    after = request(port, rpc_path, "POST", {"input": {}})
    assert after == {"output": {"command": COMMAND, "last": {"sessionID": SESSION, "text": ARGUMENT, "count": 1}}}, after
    path = f"/api/session/{SESSION}"
    result = request(port, path)["data"]
    assert result.get("outcome") == "succeeded", result
    messages = request(port, path + "/message?order=asc")["data"]
    users = [message["text"] for message in messages if message["type"] == "user"]
    assistants = [message for message in messages if message["type"] == "assistant"]
    replies = [part["text"] for message in assistants for part in message["content"] if part["type"] == "text"]
    assert users == [expected] and replies == [REPLY], messages
    assert all(message["model"] == {"providerID": "fixture", "id": "scripted", "variant": "default"}
               for message in assistants), messages
    return {"plugin": extension, "command": match[0], "status_before": before, "status_after": after,
            "session": SESSION, "outcome": result["outcome"], "messages": messages}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode archive or candidate executable")
    parser.add_argument("output", type=Path)
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a local daemon executable")
    parser.add_argument("--executable", type=Path, help="prebuilt Opcode TUI to capture; defaults to building this checkout")
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    plugin = HERE / "fixture-v2-extension"

    with tempfile.TemporaryDirectory(prefix="opcode42-tui-v2-extension-") as tmp:
        state = Path(tmp).resolve()
        try:
            daemon = select_daemon(args.archive, args.candidate_config, state)
        except (ValueError, OSError) as error:
            parser.error(str(error))
        executable = args.executable.resolve(strict=True) if args.executable else state / "opcode-tui"
        if args.executable is None:
            subprocess.run(["go", "build", "-o", executable, "./cmd/opcode-tui"], cwd=REPO, check=True)
        with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=[150, 600, 600]) as model:
            config = {**model, "plugins": [{"package": str(plugin)}]}
            with server(daemon.binary, daemon.settings, state / "daemon", output / "opencode.log",
                        "TUI extension fixture", model_config=config) as (port, directory, _):
                evidence = verify(port, directory, output, state / "client", executable, terminal_badge(daemon.settings))
                report = {**terminal_evidence(daemon, executable),
                          "plugin_sha256": {name: sha256(plugin / name) for name in ("package.json", "server.js")},
                          **evidence}
                redactions = {str(directory): "/fixture/TUI extension", str(plugin): "/fixture/portable-extension"}
                (output / "evidence.json").write_text(json.dumps(normalize(report, redactions), indent=2) + "\n")
    print(output)


if __name__ == "__main__":
    main()
