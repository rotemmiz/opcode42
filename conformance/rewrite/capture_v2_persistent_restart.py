#!/usr/bin/env python3
"""Verify persistent PTY ownership and byte replay across a planned V2 restart."""

import argparse
import base64
from contextlib import ExitStack
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import ROOT, probe, sha256
from capture_v2_crash_restart import require, stop
from released_process_fixture import ProcessOutput, fixture_process
from v2_daemon import ORACLE, select_daemon

sys.path.insert(0, str(ROOT.parents[1] / "android" / "e2e"))
from restart_process_fixture import available_port, restart_environment, restart_server

EXPECTED = ROOT / "fixtures/v2-persistent-restart-v2.4.5.json"
SOCKET = ROOT / "persistent_pty_restart_socket.mjs"
SESSION = "ses_persistent_restart_fixture"
TERMINALS = f"/api/experimental/session/{SESSION}/terminal"
PERSISTENT = "/api/experimental/persistent-pty"
HANDOFF = PERSISTENT + "/handoff"
SHUTDOWN = PERSISTENT + "/shutdown"
SIZE = {"rows": 37, "cols": 111}
CLEANUP_TIMEOUT = 8
SCRIPT = r'''
count=0
while IFS= read -r input; do
    case "$input" in
        before|after)
            count=$((count + 1))
            printf 'OP42-PERSISTENT:%s:%s:%s\n' "$input" "$count" "$$"
            stty size
            if [ "$input" = before ]; then
                while [ ! -f release-output ]; do sleep 0.04; done
                printf 'OP42-PERSISTENT:detached:%s\n' "$$"
                printf '%s\n' "$$" > detached-written
            fi
            ;;
    esac
done
'''


def process(pid):
    require(type(pid) is int and pid > 1, "The fixture received an invalid process ID")
    result = subprocess.run(["ps", "-p", str(pid), "-o", "ppid=,stat=,lstart="],
                            text=True, capture_output=True, timeout=3)
    if result.returncode == 1 and not result.stdout.strip():
        return None
    result.check_returncode()
    parent, status, started = result.stdout.strip().split(maxsplit=2)
    if status.startswith("Z"):
        return None
    return {"pid": pid, "parent": int(parent), "started": started}


def same_process(before, after):
    return after is not None and (before["pid"], before["started"]) == (after["pid"], after["started"])


def until(check, description, timeout=8):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if value := check():
            return value
        time.sleep(0.04)
    raise RuntimeError(f"Timed out waiting for {description}")


def vanished(owned):
    return all(not same_process(row, process(row["pid"])) for row in owned)


def clear_owned(owned):
    # Only signal processes already observed beneath the fixture listener.
    for row in reversed(owned):
        if same_process(row, process(row["pid"])):
            try:
                os.kill(row["pid"], signal.SIGKILL)
            except ProcessLookupError:
                pass
    if owned:
        until(lambda: vanished(owned), "owned persistent PTY cleanup", CLEANUP_TIMEOUT)


def ws_record(output, kind, timeout=12):
    raw = output.line(timeout=timeout)
    require(raw is not None, f"PTY websocket driver exited before {kind}")
    record = json.loads(raw)
    require(record.get("type") == kind, f"PTY websocket driver did not send its {kind} record")
    return record


def verify_terminal(row, terminal_id, shell_pid, workspace, size):
    require(row["id"] == terminal_id and row["sessionID"] == SESSION and row["pid"] == shell_pid
            and row["cwd"] == str(workspace) and row["status"] == "running" and row["size"] == size,
            "Persistent PTY changed identity, scope, cwd, status, or grid")


def verify_registration(directory, instance_id, helper_pid):
    registration = (directory / "service.json").resolve(strict=True)
    require(registration.is_relative_to(directory), "The stock helper registration is outside its runtime directory")
    settings = json.loads(registration.read_bytes())
    require(settings["instance_id"] == instance_id and settings["pid"] == helper_pid,
            "The stock handoff registration did not identify the verified helper")


def exercise(daemon, state, report, sensitive):
    workspace = state / "workspace λ"
    logs = state / "logs"
    logs.mkdir()
    password = secrets.token_urlsafe(24)
    sensitive.extend([password, base64.b64encode(f"opencode:{password}".encode()).decode()])
    port = available_port()
    require(daemon.settings["password_env"] != "OPENCODE_PTY_HANDOFF", "The password variable conflicts with PTY handoff")
    env = restart_environment(state / "home", workspace, daemon.settings, None, password)
    owned = []
    observations = report["http"] = []
    report["processes"] = {}

    def observe(phase, operation, method, path, status):
        observations.append({"phase": phase, "operation_id": operation, "method": method,
                             "path": path, "status": status})

    def call(phase, operation, method, path, body=None, *, status=200, user="opencode", headers=None):
        response = probe(port, method, path, user, body, password=password, extra_headers=headers)
        require(response["status"] == status, f"{operation} ({phase}): HTTP {response['status']}, wanted {status}")
        if status != 204:
            require(response["media_type"] == "application/json", f"{operation} ({phase}): expected JSON")
        observe(phase, operation, method, path, status)
        return response.get("body")

    def start(name, environment=env):
        return restart_server(daemon.binary, daemon.settings, port, workspace, environment, password, logs / f"{name}.log")

    def socket(stack, phase, cursor):
        ticket = call(phase, "experimental.persistentPty.connectToken", "POST", route + "/connect-token",
                      headers={"X-Opencode-Ticket": "1"})["data"]["ticket"]
        require(isinstance(ticket, str) and ticket, "Missing persistent PTY socket ticket")
        sensitive.append(ticket)
        query = urlencode({"cursor": cursor, "ticket": ticket, "role": "controller", "input_protocol": "1"})
        config = {"url": f"ws://127.0.0.1:{port}{route}/connect?{query}", "phase": phase,
                  "terminalID": terminal_id, "sessionID": SESSION, "shellPID": shell_pid, "cursor": cursor}
        child = stack.enter_context(fixture_process("node", [SOCKET], workspace, {"PATH": env["PATH"]},
                                                    logs / f"socket-{phase}.log"))
        child.stdin.write(json.dumps(config).encode())
        child.stdin.close()
        reader = ProcessOutput(child.stdout)
        record = ws_record(reader, "checkpoint")
        observe(phase, "experimental.persistentPty.connect", "GET", route + "/connect", 101)
        received = base64.b64decode(record.pop("bytes_base64"), validate=True)
        report[f"socket_{phase}"] = {**record, "byte_count": len(received), "sha256": hashlib.sha256(received).hexdigest()}
        return child, reader, record, received

    def snapshot(phase):
        return call(phase, "experimental.persistentPty.snapshot", "GET", route + "/snapshot")["data"]

    init_size = {"rows": 30, "cols": 100}
    creation = {"command": "/bin/sh", "args": ["-c", SCRIPT], "title": "Persistent restart shell",
                "cwd": str(workspace), "env": {}, "size": init_size}
    try:
        # The handoff endpoint caches the empty result. Check it on a separate
        # listener so that it cannot mask the prepared handoff of the live shell.
        with start("empty"):
            require(call("empty", "experimental.persistentPty.handoff", "POST", HANDOFF) == {"handoff": None},
                    "A fresh daemon unexpectedly has a handoff owner")
        with ExitStack() as sockets:
            with start("before") as first:
                observe("before", "server.info", "GET", "/api/info", 200)
                observe("before", "server.info", "GET", "/api/info", 401)
                call("before", "experimental.persistentPty.handoff", "POST", HANDOFF, user=None, status=401)
                session = call("before", "session.create", "POST", "/api/session",
                               {"id": SESSION, "title": "V2 persistent restart fixture",
                                "location": {"directory": str(workspace)}})["data"]
                require(session["id"] == SESSION, "Session create changed the fixture ID")
                terminal = call("before", "experimental.persistentPty.create", "POST", TERMINALS, creation)["data"]
                terminal_id, shell_pid = terminal["id"], terminal["pid"]
                require(isinstance(terminal_id, str) and re.fullmatch(r"[A-Za-z0-9_.:-]+", terminal_id),
                        "Persistent terminal ID cannot be used in a route segment")
                route = PERSISTENT + "/" + terminal_id
                verify_terminal(terminal, terminal_id, shell_pid, workspace, init_size)
                shell = process(shell_pid)
                require(shell is not None, "The created shell is not a live process")
                helper = process(shell["parent"])
                require(helper is not None and helper["parent"] == first.pid,
                        "The shell and persistent PTY helper did not belong to the fixture daemon")
                owned.extend((helper, shell))
                report["processes"]["before"] = {"http": first.pid, "helper": helper, "shell": shell}

                controller, before_socket, _, before_bytes = socket(sockets, "before", 0)
                saved = snapshot("before")
                verify_terminal(saved["info"], terminal_id, shell_pid, workspace, SIZE)
                cursor = saved["info"]["output"]["tail"]
                require(saved["info"]["output"]["head"] == 0 and cursor == len(before_bytes) and cursor > 0
                        and "OP42-PERSISTENT:before:1:" in saved["text"] and "OP42-PERSISTENT:detached:" not in saved["text"],
                        "The original snapshot did not agree with its websocket cursor and pre-stop output")
                handoff = call("before", "experimental.persistentPty.handoff", "POST", HANDOFF)["handoff"]
                require(isinstance(handoff, dict) and set(handoff) == {"directory", "instanceID", "ticket", "expiresAt"},
                        "The prepared PTY handoff does not match the pinned fields")
                require(all(isinstance(handoff[field], str) and handoff[field] for field in ("ticket", "instanceID")),
                        "The prepared PTY handoff is missing a ticket or its owner identity")
                sensitive.append(handoff["ticket"])
                directory = Path(handoff["directory"]).resolve(strict=True)
                require(directory.is_relative_to(state),
                        "The prepared PTY handoff directory is outside private fixture state")
                require(type(handoff["expiresAt"]) is int and handoff["expiresAt"] > time.time() * 1000,
                        "The prepared PTY handoff does not have a live timestamp")
                require(call("before", "experimental.persistentPty.handoff", "POST", HANDOFF) == {"handoff": handoff},
                        "A repeated handoff preparation replaced the original ticket")
                if daemon.source == "pinned-release":
                    verify_registration(directory, handoff["instanceID"], helper["pid"])
                report["handoff_fields"] = sorted(handoff)
                controller.send_signal(signal.SIGUSR2)
                report["socket_before_close"] = ws_record(before_socket, "closed", timeout=8)
                require(report["socket_before_close"]["code"] == 1000, "The first PTY socket did not detach cleanly")

            require(first.term_sent and first.returncode in (0, -signal.SIGTERM, 128 + signal.SIGTERM),
                    f"The old listener did not exit normally: {first.returncode}")
            report["shutdown_signal"] = "SIGTERM"
            require(same_process(helper, process(helper["pid"])) and same_process(shell, process(shell_pid)),
                    "The prepared restart lost the helper or shell when the first listener stopped")
            (workspace / "release-output").touch()
            written = workspace / "detached-written"
            until(lambda: written.is_file() and written.read_text().strip() == str(shell_pid),
                  "output written while the HTTP listener is stopped")

            env_after = {**env, "OPENCODE_PTY_HANDOFF": json.dumps(handoff)}
            with start("after", env_after) as replacement:
                observe("after", "server.info", "GET", "/api/info", 200)
                observe("after", "server.info", "GET", "/api/info", 401)
                after_helper, after_shell = process(helper["pid"]), process(shell_pid)
                require(replacement.pid != first.pid and same_process(helper, after_helper)
                        and same_process(shell, after_shell) and after_shell["parent"] == helper["pid"],
                        "Replacement did not retain exactly the same helper and shell identities")
                if daemon.source == "pinned-release":
                    verify_registration(directory, handoff["instanceID"], helper["pid"])
                    report["stock_helper_registration_verified"] = True
                report["processes"]["after"] = {"http": replacement.pid, "helper": after_helper, "shell": after_shell}
                rows = call("after", "experimental.persistentPty.list", "GET", TERMINALS)["data"]
                require(len(rows) == 1, "Replacement has an unexpected persistent PTY inventory")
                verify_terminal(rows[0], terminal_id, shell_pid, workspace, SIZE)
                adopted = call("after", "experimental.persistentPty.get", "GET", route)["data"]
                verify_terminal(adopted, terminal_id, shell_pid, workspace, SIZE)
                require(adopted["output"]["tail"] > cursor, "Output written during the restart was not retained")

                _, after_socket, resumed, after_bytes = socket(sockets, "after", cursor)
                report["socket_after_close"] = ws_record(after_socket, "closed", timeout=8)
                require(report["socket_after_close"]["code"] == 1000, "The resumed PTY socket did not detach cleanly")
                final = snapshot("after")
                require(final["info"]["output"]["tail"] == cursor + len(after_bytes)
                        and resumed["replay_end"] == adopted["output"]["tail"]
                        and final["text"].count("OP42-PERSISTENT:detached:") == 1
                        and final["text"].count("OP42-PERSISTENT:after:2:") == 1,
                        "Replacement did not reconcile byte replay and live output exactly once")
                report["output_offsets"] = {"before": cursor, "replay_through": resumed["replay_end"],
                                            "after": final["info"]["output"]["tail"]}

                call("after", "experimental.persistentPty.remove", "DELETE", route, status=204)
                call("after", "experimental.persistentPty.get", "GET", route, status=404)
                until(lambda: vanished([shell]), "deleted shell process to exit")
                final_shell = call("after", "experimental.persistentPty.create", "POST", TERMINALS, creation)["data"]
                final_process = process(final_shell["pid"])
                require(final_process is not None and final_process["parent"] == helper["pid"],
                        "Shutdown witness shell did not belong to the adopted helper")
                owned.append(final_process)
                call("after", "experimental.persistentPty.shutdown", "POST", SHUTDOWN, status=204)
                require(call("after", "experimental.persistentPty.list", "GET", TERMINALS)["data"] == [],
                        "Shutdown did not empty the session terminal inventory")
                until(lambda: vanished(owned), "helper and shell processes to exit", CLEANUP_TIMEOUT)
        report["contract"] = {
            "handoff_fields": report["handoff_fields"],
            "repeated_prepare_reused_ticket": True,
            "http_listener_replaced": True,
            "original_controller_detached_before_restart": True,
            "same_helper_and_shell_after_restart": True,
            "output_written_without_listener_replayed_once": True,
            "live_shell_counter_continued_at_resized_grid": True,
            "delete_removed_original_terminal": True,
            "shutdown_stopped_live_terminal_and_helper": True,
        }
    finally:
        clear_owned(owned)


def normalized(report):
    return {"oracle": report["oracle"],
            "http": [{**entry, "path": re.sub(r"(/persistent-pty/)(?!handoff$|shutdown$)[^/]+",
                                            r"\g<1><pty>", entry["path"])} for entry in report["http"]],
            "contract": report["contract"]}


def redact(content, state, sensitive):
    for value in sensitive:
        content = content.replace(value, "<fixture-credential>")
    return content.replace(str(state), "/fixture")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("release_or_candidate", type=Path)
    parser.add_argument("output", type=Path)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--candidate-config", type=Path, help="shared V2 candidate launch JSON")
    mode.add_argument("--record", action="store_true", help="write a normalized reference for fixture review")
    args = parser.parse_args()
    node = shutil.which("node")
    if node is None or subprocess.run([node, "-e", "process.exit(Number(process.versions.node.split('.')[0]) >= 22 ? 0 : 1)"],
                                      timeout=5).returncode != 0:
        parser.error("Node.js 22 or newer is required")
    signal.signal(signal.SIGTERM, stop)
    args.output.mkdir(parents=True, exist_ok=True)
    output = Path(tempfile.mkdtemp(prefix="v2-persistent-restart-", dir=args.output.resolve()))
    with tempfile.TemporaryDirectory(prefix="oc42-pty-") as temporary:
        state = Path(temporary).resolve()
        daemon = select_daemon(args.release_or_candidate, args.candidate_config, state)
        report = daemon.evidence()
        if daemon.source == "pinned-release":
            report["reference_input_sha256"] = sha256(args.release_or_candidate)
        sensitive = []
        try:
            exercise(daemon, state, report, sensitive)
            observed = normalized(report)
            if args.record:
                (output / "contract.json").write_text(json.dumps(observed, indent=2) + "\n")
            else:
                require(observed == json.loads(EXPECTED.read_text()),
                        f"Persistent restart behavior differs from the pinned {ORACLE} contract")
        except (RuntimeError, OSError, ValueError, KeyError, TypeError, http.client.HTTPException) as error:
            report["error"] = redact(str(error), state, sensitive)
            for log in (state / "logs").glob("socket-*.log"):
                (output / log.name).write_text(redact(log.read_text(errors="replace"), state, sensitive))
            raise SystemExit(f"Persistent restart fixture failed: {report['error']}. Evidence: {output}") from None
        finally:
            evidence = json.dumps(report, ensure_ascii=False, indent=2)
            (output / "evidence.json").write_text(redact(evidence, state, sensitive) + "\n")
    print(output / "evidence.json")


if __name__ == "__main__":
    main()
