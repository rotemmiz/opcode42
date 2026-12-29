#!/usr/bin/env python3
"""Pair tool-shell and interrupted execution recovery across restarts."""

import argparse
import json
import os
from pathlib import Path
import secrets
import signal
import sys
import tempfile
from threading import Event
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True

from capture import probe
from capture_v2_persistent_restart import HANDOFF, SHUTDOWN, clear_owned, process, require, same_process, until, vanished
from restart_process_fixture import available_port, crash_server, restart_environment, restart_server
from v2_daemon import select_daemon
from v2_instruction_fixture import BACKGROUND_TOOL_OUTPUT, BACKGROUND_TOOL_PROMPT, background_tool_command, provider


RESTART_TEXT = "The server restarted while you were working. Continue from where you left off without repeating completed work."
HELPER_LOSS_TEXT = "Command was killed: the process daemon stopped"


def exercise(daemon, state, report, scenario):
    workspace = state / "workspace"
    password = secrets.token_urlsafe(24)
    port = available_port()
    owned, shells = [], {}
    foreground = scenario.startswith("foreground")
    managed = daemon.source == "pinned-release"

    def call(method, path, body=None, status=200, *, target=port):
        response = probe(target, method, path, "opencode", body, password=password)
        require(response["status"] == status, f"{method} {path}: HTTP {response['status']}, wanted {status}")
        return response.get("body")

    def session(mode):
        return "ses_restart_tool_shell_" + mode

    def wait(mode):
        call("POST", f"/api/experimental/session/{session(mode)}/wait", status=204)

    scope = urlencode({"location[directory]": str(workspace)})

    def active_shells():
        return {row["metadata"].get("sessionID"): row for row in call("GET", f"/api/shell?{scope}")["data"]}

    def release_shell(mode):
        path = workspace / (".tool-release-" + mode)
        with os.fdopen(os.open(path, os.O_WRONLY | os.O_NONBLOCK), "w") as gate:
            gate.write(BACKGROUND_TOOL_OUTPUT)

    def history(mode):
        return call("GET", f"/api/session/{session(mode)}/message?order=asc")["data"]

    def notices(mode):
        return [row for row in history(mode) if row["type"] == "synthetic" and
                row.get("metadata", {}).get("shellID") == shells[mode]["id"]]

    def restart_notices(mode):
        return [row for row in history(mode) if row.get("metadata", {}).get("notice") == "restart"]

    def pending_receipt(mode):
        rows = call("GET", f"/api/session/{session(mode)}/inbox")["data"]
        if not rows:
            return None
        shell_id = shells[mode]["id"]
        command = background_tool_command(mode)
        payload = {
            "text": f'<background-result kind="shell" id="{shell_id}" state="cancelled" command="{command}">\n'
                    "Command cancelled because the server restarted\n</background-result>",
            "description": command,
            "metadata": {"source": "shell", "shellID": shell_id, "jobID": shell_id, "state": "cancelled"},
        }
        require(len(rows) == 1 and rows[0]["type"] == "synthetic" and rows[0]["delivery"] == "steer" and
                rows[0]["payload"] == payload, f"Unexpected recovered receipt for {mode}: {rows!r}")
        return rows[0]

    def verify_crash(listen, env, requests):
        until(lambda: vanished(owned), "owner loss to stop the helper and both shells")
        before = len(requests)
        with listen(env, "after-crash"):
            pending = {mode: until(lambda: pending_receipt(mode), f"{mode} crash receipt") for mode in shells}
            require(all(not notices(mode) for mode in shells) and len(requests) == before,
                    "Crash recovery woke an idle session")
            require(not call("GET", "/api/experimental/job")["data"], "Lost jobs remained active")
        with listen(env, "replay-crash"):
            for mode, item in pending.items():
                require(pending_receipt(mode) == item, f"Another restart changed the {mode} receipt")
                call("POST", f"/api/session/{session(mode)}/prompt", {"text": "Resume the fixture session."})
                wait(mode)
                results = notices(mode)
                require(len(results) == 1 and results[0]["id"] == item["id"] and
                        results[0]["text"] == item["payload"]["text"] and not pending_receipt(mode),
                        f"{mode} crash receipt did not reach history exactly once")
        report["crash_contract"] = {
            "helper_and_shells_lost": True, "recover_without_waking_model": True,
            "pending_receipts_survived_repeat_restart": True, "each_notice_delivered_once": True,
        }

    def verify_foreground(listen, env, handoff, assistant_id, requests):
        mode = "manual"
        sid = session(mode)
        shell_id = shells[mode]["id"]
        offline = scenario == "foreground-offline"

        def adopt(ticket, name):
            return listen({**env, "OPENCODE_PTY_HANDOFF": json.dumps(ticket)}, name)

        def verify_job():
            row = until(lambda: active_shells().get(sid), "original foreground shell")
            require(row["id"] == shell_id and row["pid"] == owned[1]["pid"] and
                    all(same_process(item, process(item["pid"])) for item in owned),
                    "Foreground handoff changed the shell or helper identity")
            jobs = until(lambda: call("GET", "/api/experimental/job")["data"], "adopted foreground job")
            require([(job["id"], job["status"]) for job in jobs] == [(shell_id, "running")],
                    "The original foreground shell was not the adopted job")

        if offline:
            release_shell(mode)
            until(lambda: vanished([owned[1]]), "foreground shell to finish while HTTP is offline")
        with adopt(handoff, "foreground-resume"):
            if offline:
                require(same_process(owned[0], process(owned[0]["pid"])), "The offline result lost its helper")
                until(lambda: notices(mode), "offline foreground completion")
            else:
                verify_job()
            until(lambda: restart_notices(mode), "restart notice")
            wait(mode)
            records = history(mode)
            original = next(row for row in records if row["id"] == assistant_id)
            tool = original["content"][0]["state"]
            require(original["finish"] == "error" and original["error"]["type"] == "aborted" and
                    tool["status"] == "completed" and tool["metadata"]["shellID"] == shell_id and
                    tool["metadata"]["status"] == "running" and (offline or tool["metadata"]["pid"] == owned[1]["pid"]),
                    "The original tool call did not settle as backgrounded in the interrupted step")
            restart = restart_notices(mode)
            require(len(restart) == 1 and restart[0]["description"] == "Continuing after restart" and
                    len(requests) == 2 and restart[0]["text"] in json.dumps(requests[-1]["messages"]) and
                    shell_id in json.dumps(requests[-1]["messages"]), "The interrupted execution did not resume once")
            handoff = call("POST", HANDOFF)["handoff"]
            require(handoff is not None, "Missing repeat handoff ticket")

        with adopt(handoff, "foreground-replay"):
            if not offline:
                verify_job()
            wait(mode)
            require(restart_notices(mode) == restart and len(requests) == 2,
                    "Repeating the handoff duplicated the restart notice or resumed execution")
            if not offline:
                release_shell(mode)
                until(lambda: notices(mode), "completion of the adopted foreground shell")
                wait(mode)
            results = notices(mode)
            require(len(results) == 1 and results[0]["metadata"]["state"] == "completed" and
                    BACKGROUND_TOOL_OUTPUT in results[0]["text"] and len(requests) == (2 if offline else 3) and
                    BACKGROUND_TOOL_OUTPUT in json.dumps(requests[-1]["messages"]),
                    "The original shell output did not reach the model once")
            call("POST", SHUTDOWN, status=204)
            until(lambda: vanished(owned), "foreground helper and shell cleanup")
        report[scenario] = {"same_helper": True, "finished_offline": offline, "original_tool_settled": True, "resumed_once": True,
                            "repeat_handoff_did_not_resume": True, "completion_delivered_once": True}

    def verify_unprepared(listen, env, assistant_id, requests):
        mode = "manual"
        until(lambda: vanished(owned), "unprepared owner crash to stop the helper and shell")
        with listen(env, "unprepared-restart"):
            until(lambda: len(requests) >= 2, "interrupted execution to resume")
            wait(mode)
            records = history(mode)
            original = next(row for row in records if row["id"] == assistant_id)
            tool = original["content"][0]["state"]
            require(original["finish"] == "error" and original["error"] == {"type": "aborted", "message": "Step interrupted"} and
                    tool["status"] == "error" and tool["error"] == {"type": "aborted", "message": "Tool execution interrupted: shell"},
                    "An unretained shell should fail its original call and step")
            restart = restart_notices(mode)
            messages = json.dumps(requests[-1]["messages"])
            require(len(restart) == 1 and restart[0]["text"] == RESTART_TEXT and
                    restart[0]["description"] == "Continuing after restart" and len(requests) == 2 and
                    RESTART_TEXT in messages and BACKGROUND_TOOL_PROMPT + mode in messages,
                    "Recovery did not continue the original prompt exactly once")
            require(records[-1]["type"] == "idle" and records[-1]["outcome"] == "succeeded" and
                    not active_shells() and not call("GET", "/api/experimental/job")["data"],
                    "Recovery did not settle successfully or reran the lost shell")
        with listen(env, "unprepared-replay"):
            wait(mode)
            require(restart_notices(mode) == restart and len(requests) == 2,
                    "A later boot repeated the settled execution")
        report[scenario] = {"helper_and_shell_lost": True, "original_tool_aborted": True, "resumed_once": True,
                            "next_idle_outcome": "succeeded", "later_boot_did_not_resume": True}

    def verify_live_helper_loss(listener, requests, original):
        helper = owned[0]
        require(same_process(helper, process(helper["pid"])), "The fixture no longer owns the helper")
        before = len(requests)
        os.kill(helper["pid"], signal.SIGKILL)
        until(lambda: vanished([helper]), "owned helper to stop")
        for mode, shell in shells.items():
            if original is not None:
                wait(mode)
                records = history(mode)
                tool = next(row for row in records if row["id"] == original["id"])["content"][0]["state"]
                require(tool["status"] == "completed" and tool["metadata"] == {"status": "completed", "truncated": False, "killed": True} and
                        [part["text"] for part in tool["content"]] == ["(no output)", HELPER_LOSS_TEXT] and
                        not notices(mode) and records[-1]["outcome"] == "succeeded",
                        "The original foreground tool did not complete with the helper-loss reason")
                continue
            until(lambda: notices(mode), f"{mode} helper-loss notice")
            wait(mode)
            results = notices(mode)
            shell_id = shell["id"]
            metadata = {"source": "shell", "shellID": shell_id, "jobID": shell_id,
                        "state": "completed", "truncated": False, "killed": True}
            require(len(results) == 1 and results[0]["metadata"] == metadata and
                    f"(no output)\n\n{HELPER_LOSS_TEXT}\n" in results[0]["text"],
                    f"Unexpected {mode} helper-loss result")
        require(call("GET", "/api/info")["pid"] == listener.pid and not active_shells() and
                not call("GET", "/api/experimental/job")["data"] and len(requests) == before + len(shells) and
                all(HELPER_LOSS_TEXT in json.dumps(request["messages"]) for request in requests[before:]),
                "Helper loss must settle all jobs in the original listener")
        for shell in shells.values():
            route = f"/api/shell/{shell['id']}?{scope}"
            call("DELETE", route, status=204)
            call("DELETE", route, status=204)
        report[scenario] = {"same_listener": True, "each_lost_shell_settled_once": True, "each_model_resumed_once": True,
                            "each_retained_shell_removable": True}

    held, released, summary, summary_released = (Event() for _ in range(4))
    try:
        with provider(held, released, summary, summary_released) as (config, requests, _):
            env = restart_environment(state / "home", workspace, daemon.settings, config, password)
            settings = daemon.settings
            if managed:
                # The stock managed listener runs the boot recovery sweep.
                service_config = Path(env["XDG_CONFIG_HOME"]) / "opencode" / "service.json"
                service_config.parent.mkdir(parents=True, exist_ok=True)
                with os.fdopen(os.open(service_config, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as stream:
                    json.dump({"password": password}, stream)
                report["daemon"]["arguments"] = [*settings["arguments"], "--service"]
            elif foreground:
                settings = {**settings, "arguments": [*settings["arguments"], "--resume-interrupted"]}
                report["managed_foreground_arguments"] = settings["arguments"]

            def listen(environment, name, target=port):
                return restart_server(daemon.binary, settings, target, workspace, environment, password,
                                      state / (name + ".log"), managed=managed)

            with listen(env, "before") as old:
                for mode in (("manual",) if foreground else ("manual", "explicit")):
                    sid = session(mode)
                    path = "/api/session/" + sid
                    os.mkfifo(workspace / (".tool-release-" + mode))
                    call("POST", "/api/session", {"id": sid, "title": sid, "location": {"directory": str(workspace)}})
                    call("POST", path + "/prompt", {"text": BACKGROUND_TOOL_PROMPT + mode})
                    row = until(lambda: active_shells().get(sid), mode + " shell to appear")
                    shells[mode] = row
                    child = process(row["pid"])
                    require(child is not None, "Shell tool did not launch a live process")
                    parent = process(child["parent"])
                    require(parent is not None and parent["parent"] == old.pid, "Shell was started outside the owned process helper")
                    if not owned:
                        owned.append(parent)
                    require(same_process(owned[0], parent), "The two shells did not share the process helper")
                    owned.append(child)
                    until((workspace / (".tool-ready-" + mode)).exists, mode + " shell readiness")
                    if foreground:
                        original = next(row for row in history(mode) if row["type"] == "assistant")
                        require(original["content"][0]["state"]["status"] == "running",
                                "The foreground tool was not still running")
                    else:
                        if mode == "manual":
                            call("POST", path + "/background", status=204)
                        wait(mode)
                        require(not notices(mode), "A shell reported completion while its gate was closed")
                jobs = call("GET", "/api/experimental/job?status=running")["data"]
                expected = set() if foreground else {row["id"] for row in shells.values()}
                require({row["id"] for row in jobs} == expected, "Unexpected running jobs before handoff")
                if scenario.endswith("helper-loss"):
                    verify_live_helper_loss(old, requests, original if foreground else None)
                    return
                if scenario in ("crash", "foreground-unprepared"):
                    if not managed:
                        # A separate Go listener can open the shared database while the owner is live.
                        other = available_port()
                        before = len(requests)
                        with listen(env, "observer", other):
                            for mode in shells:
                                require(not call("GET", f"/api/session/{session(mode)}/inbox", target=other)["data"],
                                        "A second listener recovered a live owner's execution or shell")
                            require(len(requests) == before, "A second listener started a model turn")
                        report["live_execution_owner_preserved" if foreground else "live_owner_preserved"] = True
                    crash_server(old, port)
                else:
                    handoff = call("POST", HANDOFF)["handoff"]
                    require(handoff is not None, "No helper handoff was returned for shell tools")
                    if scenario == "foreground-crash":
                        crash_server(old, port)

            if scenario == "crash":
                verify_crash(listen, env, requests)
                return
            if scenario == "foreground-unprepared":
                verify_unprepared(listen, env, original["id"], requests)
                return
            if foreground:
                verify_foreground(listen, env, handoff, original["id"], requests)
                return

            survived = [same_process(row, process(row["pid"])) for row in owned]
            report["after_stop"] = {"returncode": old.returncode, "helper_and_shells_alive": survived}
            require(old.term_sent and old.returncode in (0, -signal.SIGTERM, 128 + signal.SIGTERM),
                    "The old listener did not exit after SIGTERM")
            require(all(survived), "Closing the old listener did not preserve the owned helper and both shells")
            release_shell("manual")
            until(lambda: vanished([owned[1]]), "manual shell to finish while HTTP is offline")
            env_after = {**env, "OPENCODE_PTY_HANDOFF": json.dumps(handoff)}
            with listen(env_after, "after") as new:
                live_since = time.monotonic()
                explicit = until(lambda: active_shells().get(session("explicit")), "adopted live shell")
                require(new.pid != old.pid and same_process(owned[0], process(owned[0]["pid"])) and
                        same_process(owned[2], process(owned[2]["pid"])) and
                        explicit["id"] == shells["explicit"]["id"] and explicit["pid"] == owned[2]["pid"],
                        "The replacement changed the helper or live shell identity")
                until(lambda: notices("manual"), "offline shell result to arrive")
                jobs = call("GET", "/api/experimental/job")["data"]
                require(len(jobs) == 1 and jobs[0]["id"] == explicit["id"] and jobs[0]["status"] == "running",
                        "The replacement did not list the adopted live shell job")
                # Cross the ordinary five-second helper request deadline with a live wait.
                time.sleep(max(0, 5.25 - (time.monotonic() - live_since)))
                require(not notices("explicit"), "The helper wait settled before the live shell finished")
                release_shell("explicit")
                until(lambda: notices("explicit"), "live shell result to arrive")
                for mode in shells:
                    wait(mode)
                    results = notices(mode)
                    require(len(results) == 1 and results[0]["metadata"]["state"] == "completed" and
                            results[0]["metadata"]["jobID"] == shells[mode]["id"] and
                            BACKGROUND_TOOL_OUTPUT in results[0]["text"], mode + " output was lost or duplicated")
                handoff = call("POST", HANDOFF)["handoff"]
                require(handoff is not None, "No handoff returned for the replay check")
            with listen({**env, "OPENCODE_PTY_HANDOFF": json.dumps(handoff)}, "replay"):
                require(same_process(owned[0], process(owned[0]["pid"])), "The replay listener did not adopt the helper")
                for mode in shells:
                    wait(mode)
                    require(len(notices(mode)) == 1, mode + " completion was duplicated after another restart")
                call("POST", SHUTDOWN, status=204)
                until(lambda: vanished(owned), "helper and shell cleanup")
        report["contract"] = {"same_helper": True, "same_live_shell": True, "offline_completion_delivered_once": True,
                              "long_wait_delivered_once": True, "live_job_remained_listed": True,
                              "restart_replayed_no_notices": True,
                              "shutdown_reaped_helper": True}
    finally:
        clear_owned(owned)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--candidate-config", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    report, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-tool-shell-restart-") as temporary:
        root = Path(temporary).resolve()
        for label, binary, config in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            daemon = select_daemon(binary, config, root)
            state = root / label
            state.mkdir()
            report[label] = daemon.evidence()
            try:
                for scenario in ("handoff", "crash", "foreground", "foreground-crash", "foreground-offline",
                                 "foreground-unprepared", "helper-loss", "foreground-helper-loss"):
                    exercise(daemon, state / scenario, report[label], scenario)
            except (OSError, RuntimeError, ValueError, KeyError) as error:
                failures.append(f"{label}: {error}")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": failures}, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"Tool shell recovery matched stock OpenCode. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
