#!/usr/bin/env python3
"""Compare V2 shell jobs and child completion notices with stock OpenCode."""

import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import sys
import tempfile
from threading import Event
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, prepare, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream
from v2_subagent_job_fixture import exercise_model_subagent
from v2_instruction_fixture import BACKGROUND_TOOL_OUTPUT, BACKGROUND_TOOL_PROMPT, background_tool_command, message_text, provider


JOB = "/api/experimental/job"
UPDATED = "experimental.job.updated"
PARENT = "ses_job_fixture_parent"
CHILD = "ses_job_fixture_child"
GRANDCHILD = "ses_job_fixture_grandchild"
FOREGROUND = "ses_job_fixture_foreground"


def exercise(daemon, state, report):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    scope = urlencode({"location[directory]": str(workspace)})
    shells = {}
    observations = report["observations"] = {}

    def call(method, path, status, body=None, *, auth=True):
        result = probe(port, method, path, "opencode", body, password=PASSWORD if auth else None)
        require(result["status"] == status, f"{method} {path}: expected HTTP {status}, got {result!r}")
        return result

    def listed(label, expected, **query):
        rows = call("GET", JOB + "?" + urlencode(query), 200)["body"]["data"]
        result = [job_view(row, "running") for row in rows]
        require([row["sessionID"] for row in result] == expected, f"{label}: unexpected jobs {result!r}")
        observations[label] = result

    def job_view(row, status):
        sid = row["sessionID"]
        shell_id, mode = shells[sid]
        stamp = row["time"]
        require(set(row) == {"kind", "id", "sessionID", "status", "title", "time", "shellID", "command"} and
                row["kind"] == "shell" and row["id"] == row["shellID"] == shell_id and row["status"] == status and
                row["title"] == row["command"] == background_tool_command(mode), f"Invalid job {row!r}")
        require(type(stamp["started"]) is int and stamp["started"] > 0 and
                (set(stamp) == {"started"} if status == "running" else
                 set(stamp) == {"started", "completed"} and stamp["completed"] >= stamp["started"]),
                f"Invalid job time {stamp!r}")
        return {"sessionID": sid, "kind": row["kind"], "status": status, "command": row["command"]}

    def job_event(sid, status):
        deadline = time.monotonic() + 8
        events = []
        for _ in range(24):
            event = stream.frame(deadline)
            if event is not None:
                events.append(event)
                info = event["data"]["info"]
                if info["sessionID"] == sid:
                    location = event.get("location")
                    require(event["type"] == UPDATED and set(event) - {"location"} == {"id", "created", "type", "data"} and
                            location in (None, {"directory": str(workspace)}), f"Invalid job update {event!r}")
                    observations[sid + "-" + status] = {**job_view(info, status), "scoped": location is not None}
                    return
        raise RuntimeError(f"No {status} job event for {sid}: {events!r}")

    def create(sid, parent=None):
        data = {"id": sid, "title": sid, "location": {"directory": str(workspace)}}
        if parent:
            data["parentID"] = parent
        call("POST", "/api/session", 200, data)

    def start(sid, mode):
        fifo = workspace / (".tool-release-" + mode)
        if not fifo.exists():
            os.mkfifo(fifo)
        ready = workspace / (".tool-ready-" + mode)
        ready.unlink(missing_ok=True)
        call("POST", f"/api/session/{sid}/prompt", 200, {"text": BACKGROUND_TOOL_PROMPT + mode})
        until(ready.exists, f"{sid} shell readiness")

        def active():
            rows = call("GET", "/api/shell?" + scope, 200)["body"]["data"]
            return next((row["id"] for row in rows if row["metadata"].get("sessionID") == sid), None)

        shell_id = until(active, f"{sid} shell to appear")
        shells[sid] = (shell_id, mode)
        return JOB + "/" + shell_id + "/cancel"

    def wait(sid):
        call("POST", f"/api/experimental/session/{sid}/wait", 204)

    def history(sid):
        return call("GET", f"/api/session/{sid}/message?order=asc", 200)["body"]["data"]

    def notice(sid, status, text):
        shell_id, _ = shells[sid]

        def matching():
            return [row for row in history(sid) if row.get("metadata", {}).get("jobID") == shell_id]

        until(matching, f"{sid} result")
        wait(sid)
        rows = matching()
        require(len(rows) == 1 and rows[0]["type"] == "synthetic" and text in rows[0]["text"],
                f"Expected one synthetic {status} result, got {rows!r}")
        metadata = rows[0]["metadata"]
        require(metadata["shellID"] == shell_id and metadata["state"] == status, f"Invalid job result {metadata!r}")
        observations[sid + "-notice"] = {**metadata, "jobID": "<job>", "shellID": "<shell>"}

    gates = (Event() for _ in range(4))
    with provider(*gates) as (config, _, _):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
        with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
            stream = Stream(stack, port, "job fixture", query=urlencode({"types": UPDATED}))
            for label, method, path, status, auth in (
                ("anonymous-list", "GET", JOB, 401, False),
                ("anonymous-cancel", "POST", JOB + "/unknown/cancel", 401, False),
                ("missing-owner", "GET", JOB + "?sessionID=ses_missing", 404, True),
                ("invalid-owner", "GET", JOB + "?sessionID=invalid", 400, True),
                ("invalid-kind", "GET", JOB + "?kind=", 400, True),
                ("duplicate-kind", "GET", JOB + "?kind=shell&kind=video", 400, True),
                ("invalid-status", "GET", JOB + "?status=invalid", 400, True),
                ("invalid-descendants", "GET", JOB + "?descendants=1", 400, True),
                ("unknown-cancel", "POST", JOB + "/unknown/cancel", 204, True),
            ):
                observations[label] = call(method, path, status, auth=auth)
            listed("empty", [])
            for sid, parent in ((PARENT, None), (CHILD, PARENT), (GRANDCHILD, CHILD), (FOREGROUND, None)):
                create(sid, parent)
            cancel_parent = start(PARENT, "manual")
            listed("foreground-hidden", [], sessionID=PARENT)
            call("POST", f"/api/session/{PARENT}/background", 204)
            job_event(PARENT, "running")
            wait(PARENT)

            cancel_child = start(GRANDCHILD, "explicit")
            job_event(GRANDCHILD, "running")
            wait(GRANDCHILD)
            listed("all-running", [PARENT, GRANDCHILD], kind="shell", status="running")
            listed("only-parent", [PARENT], sessionID=PARENT, descendants="false")
            listed("nested", [PARENT, GRANDCHILD], sessionID=PARENT, descendants="true")
            listed("unrelated", [], sessionID=FOREGROUND, descendants="true")
            for kind in ("image", "video", "subagent", "codemode"):
                listed("filter-" + kind, [], kind=kind)

            call("POST", cancel_parent, 204)
            call("POST", cancel_parent, 204)
            job_event(PARENT, "cancelled")
            notice(PARENT, "cancelled", "Cancelled")
            listed("consumed-cancel", [], status="cancelled")
            listed("other-job-still-running", [GRANDCHILD], status="running")

            with os.fdopen(os.open(workspace / ".tool-release-explicit", os.O_WRONLY | os.O_NONBLOCK), "w") as gate:
                gate.write(BACKGROUND_TOOL_OUTPUT)
            job_event(GRANDCHILD, "completed")
            notice(GRANDCHILD, "completed", BACKGROUND_TOOL_OUTPUT)
            call("POST", cancel_child, 204)
            listed("consumed-completion", [], status="completed")

            call("POST", start(FOREGROUND, "manual"), 204)
            job_event(FOREGROUND, "cancelled")
            wait(FOREGROUND)
            messages = history(FOREGROUND)
            states = [part["state"] for row in messages if row["type"] == "assistant"
                      for part in row.get("content", []) if part["type"] == "tool"]
            require(len(states) == 1 and states[0]["status"] == "error" and
                    states[0]["metadata"] == {"shellID": shells[FOREGROUND][0]} and
                    states[0]["error"] == {"type": "unknown", "message": "Command cancelled"} and
                    not any(row["type"] == "synthetic" for row in messages),
                    f"Unexpected foreground cancellation result {states!r}")
            observations["foreground-error"] = states[0]["error"]
            listed("empty-after", [])


def exercise_subagent_reports(daemon, state, observations):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    parent, child = "ses_report_parent", "ses_report_child"
    description = "Scoped review"
    held, release, summary, finish_summary = (Event() for _ in range(4))

    def call(method, route, status, data=None):
        reply = probe(port, method, route, "opencode", data, password=PASSWORD)
        require(reply["status"] == status, f"{method} {route}: expected {status}, got {reply!r}")
        return reply.get("body")

    def wait(sid):
        call("POST", f"/api/experimental/session/{sid}/wait", 204)

    def reports(path):
        rows = call("GET", path, 200)["data"]
        return [row for row in rows if (row.get("payload") or row).get("metadata", {}).get("source") == "subagent"]

    def prompt(sid, text):
        call("POST", f"/api/session/{sid}/prompt", 200, {"text": text})

    def report_view(row, status, body):
        expected = {
            "description": description,
            "metadata": {"source": "subagent", "childID": child, "agent": "explore", "state": status},
            "text": (f'<background-result kind="subagent" sessionID="{child}" state="{status}"'
                     f' description="{description}">\n{body}\n</background-result>'),
        }
        got = {key: row.get(key) for key in expected}
        require(got == expected, f"unexpected {status} child report {got!r}")
        return got

    history = f"/api/session/{parent}/message?order=asc"
    pending = f"/api/session/{parent}/inbox"
    with provider(held, release, summary, finish_summary) as (config, seen, _):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
        with server(daemon, state, workspace, env) as (port, _, _):
            model = {"providerID": "fixture", "id": "scripted"}
            call("POST", "/api/session", 200, {"id": parent, "title": "Parent", "agent": "build", "model": model})
            call("POST", "/api/session", 200, {
                "id": child, "parentID": parent, "title": description, "agent": "explore", "model": model,
            })

            for count, (text, status, body) in enumerate((
                ("First direct child turn.", "completed", "Fixture response."),
                ("Hold before compaction.", "cancelled", "Subagent cancelled"),
                ("Reject this generation.", "error", "Fixture rejected"),
                ("Follow up on the direct child.", "completed", "Fixture response."),
            ), start=1):
                prompt(child, text)
                if status == "cancelled":
                    require(held.wait(8), "child provider did not begin its held request")
                    require(call("GET", JOB + "?kind=subagent", 200)["data"] == [],
                            "direct child execution became a background job")
                    call("POST", f"{JOB}/{child}/cancel", 204)
                    result = call("POST", f"/api/session/{child}/interrupt", 200)
                    require(result["interrupted"], "job cancel stopped a directly prompted child")
                    release.set()
                wait(child)
                until(lambda: len(reports(history)) == count, f"parent to get child report {count}")
                wait(parent)
                settled = reports(history)
                require(len(settled) == len({row["id"] for row in settled}) == count, "duplicate child report")
                view = report_view(settled[-1], status, body)
                require(any(view["text"] == message_text(req["messages"][-1]) for req in seen if req.get("messages")),
                        "parent was not resumed with the child report")
                observations[f"subagent-report-{count}"] = view

            first = reports(history)[0]["id"]
            call("POST", f"/api/session/{parent}/revert/stage", 200, {"messageID": first, "files": False})
            prompt(child, "Report to a parent with a staged revert.")
            wait(child)
            queued = until(lambda: reports(pending), "parked parent report")
            require(len(queued) == 1 and len(reports(history)) == 4, "report woke a parent with a staged revert")
            parked_id = queued[0]["id"]
            observations["subagent-parked-report"] = report_view(queued[0]["payload"], "completed", "Fixture response.")

        with server(daemon, state, workspace, env) as (port, _, _):
            require([item["id"] for item in reports(pending)] == [parked_id] and len(reports(history)) == 4,
                    "restart lost, replayed, or woke the parked report")
            call("DELETE", f"/api/session/{parent}/revert", 204)
            prompt(parent, "Pick up waiting reports.")
            wait(parent)
            delivered = [item for item in reports(history) if item["id"] == parked_id]
            require(len(delivered) == 1 and not reports(pending), "parked report did not deliver exactly once")
            observations["subagent-parked-report-after-restart"] = report_view(delivered[0], "completed", "Fixture response.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--candidate-config", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    report, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-job-pair-") as directory:
        root = Path(directory).resolve()
        for label, binary, config in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            daemon = select_daemon(binary, config, root)
            report[label] = daemon.evidence()
            try:
                exercise(daemon, root / label, report[label])
                exercise_subagent_reports(daemon, root / (label + "-subagent"), report[label]["observations"])
                exercise_model_subagent(daemon, root / (label + "-model-subagent"), report[label]["observations"])
            except (OSError, RuntimeError, ValueError, KeyError) as error:
                failures.append(f"{label}: {error}")
    if not failures:
        left, right = (report[label]["observations"] for label in ("oracle", "candidate"))
        failures.extend(key for key in left.keys() | right.keys() if left.get(key) != right.get(key))
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": sorted(failures)}, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 jobs matched stock for {len(left)} shell and subagent observations. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
