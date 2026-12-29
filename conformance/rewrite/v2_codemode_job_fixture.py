#!/usr/bin/env python3
"""Pair V2 Code Mode job handoff, cancellation, and interrupted receipts."""

from contextlib import ExitStack
from dataclasses import replace
import errno
import json
import os
from threading import Event
import time
from urllib.parse import urlencode

from capture import normalize, probe
from capture_v2_persistent_restart import process, require, until, vanished
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, pair_checks, prepare, server
from v2_event_bootstrap_fixture import Stream
from v2_instruction_fixture import provider

SESSION_ID = "ses_codemode_jobs"
SESSION = f"/api/session/{SESSION_ID}"
JOB = "/api/experimental/job"
OPTIONS = {"explicit": {"background": True}, "timeout": {"timeout": 75},
           "manual": {}, "cancel": {"background": True}, "restart": {"background": True}}


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    if daemon.source == "pinned-release":
        registration = state / "config/opencode/service.json"
        registration.parent.mkdir(parents=True, exist_ok=True)
        registration.write_text(json.dumps({"password": PASSWORD}))
        daemon = replace(daemon, settings={**daemon.settings, "arguments": [*daemon.settings["arguments"], "--service"]})
    for case in OPTIONS:
        os.mkfifo(workspace / (case + ".fifo"))
    names = {str(workspace.resolve()): "<workspace>", str(workspace): "<workspace>"}
    checks, processes = {}, {}
    shell_path = "/api/shell?" + urlencode({"location[directory]": str(workspace)})

    def script(prompt, request):
        case = prompt.removeprefix("Run the Code Mode fixture for ")
        if case not in OPTIONS:
            return {"role": "assistant", "content": "Received the script result."}, "stop"
        tools = {tool["function"]["name"]: tool["function"] for tool in request.get("tools", [])}
        definition = tools.get("execute")
        require(definition is not None and sorted(definition["parameters"]["properties"]) == ["background", "code", "timeout"],
                f"{daemon.source} did not expose Code Mode job inputs")
        args = {**OPTIONS[case], "code": f'''await tools.shell({{
            command: "printf 'started\\n' >> {case}.starts; cat {case}.fifo",
            description: "Wait for the test fixture"
        }}); return "{case} fixture";'''}
        return {"role": "assistant", "tool_calls": [{"index": 0, "id": "call_" + case, "type": "function",
                "function": {"name": "execute", "arguments": json.dumps(args)}}]}, "tool_calls"

    def api(method, path, body=None, status=200):
        out = probe(port, method, path, USER, body, password=PASSWORD)
        require(out["status"] == status, f"{daemon.source} {method} {path}: {out!r}")
        return (out.get("body") or {}).get("data")

    def history():
        return api("GET", SESSION + "/message?order=asc")

    def listed(**scope):
        return api("GET", JOB + "?" + urlencode({"kind": "codemode", "sessionID": SESSION_ID, **scope}))

    def job_view(row):
        require(row["time"]["started"] > 0 and row["sessionID"] == SESSION_ID and row["kind"] == "codemode",
                f"wrong code job {row!r}")
        return normalize({**row, "time": sorted(row["time"])}, names)

    def event(job_id, status):
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            frame = stream.frame(deadline)
            if frame and frame["data"]["info"]["id"] == job_id and frame["data"]["info"]["status"] == status:
                return job_view(frame["data"]["info"])
        raise RuntimeError(f"{daemon.source} missing {status} event for {job_id}")

    def submit(case):
        api("POST", SESSION + "/prompt", {"text": "Run the Code Mode fixture for " + case})
        until((workspace / (case + ".starts")).exists, f"{daemon.source} started {case} shell", timeout=20)
        shell = until(lambda: next((row for row in api("GET", shell_path) if f"cat {case}.fifo" in row["command"]
                                     and row["status"] == "running"), None), f"{daemon.source} listed {case} shell")
        processes[case] = process(shell["pid"])
        require(processes[case] is not None, f"{daemon.source} lost its blocked {case} shell")
        if case == "manual":
            require(not listed(status="running"), f"{daemon.source} listed a foreground script")
            api("POST", SESSION + "/background", status=204)
        def tool_result():
            return next((span["state"] for row in history() for span in row.get("content", [])
                         if isinstance(span, dict) and span.get("id") == "call_" + case and span.get("name") == "execute"
                         and span.get("state", {}).get("status") in ("completed", "error")), None)
        result = until(tool_result, f"{daemon.source} completed {case} tool call", timeout=20)
        require(result["status"] == "completed" and result.get("metadata", {}).get("jobID"),
                f"{daemon.source} did not detach {case}: {result!r}")
        job_id = result["metadata"]["jobID"]
        names[job_id] = "<" + case + ">"
        checks[case + " result"] = normalize({key: result[key] for key in ("status", "content", "metadata")}, names)
        running = listed(status="running")
        require([row["id"] for row in running] == [job_id], f"{daemon.source} running jobs: {running!r}")
        checks[case + " listed"] = job_view(running[0])
        checks[case + " running event"] = event(job_id, "running")
        shell_jobs = api("GET", JOB + "?" + urlencode({"kind": "shell", "sessionID": SESSION_ID, "status": "running"}))
        require(not shell_jobs, f"{daemon.source} listed the script's blocking shell as a separate job")
        return job_id

    def notice(job_id):
        return next((row for row in history() if row.get("metadata", {}).get("jobID") == job_id
                     and row.get("metadata", {}).get("source") == "codemode"), None)

    def check_notice(case, job_id, status):
        item = until(lambda: notice(job_id), f"{daemon.source} posted {case} notice", timeout=25)
        require(item["metadata"]["state"] == status, f"{daemon.source} {case} notice: {item!r}")
        checks[case + " notice"] = normalize({key: item[key] for key in ("description", "text", "metadata")}, names)
        until(lambda: all(row["id"] != job_id for row in listed()), f"{daemon.source} consumed {case}")
        require(sum(1 for row in history() if row.get("metadata", {}).get("jobID") == job_id
                    and row.get("metadata", {}).get("source") == "codemode") == 1, f"{daemon.source} repeated the {case} notice")
        return item

    def pending_notice(job_id):
        return next((item for item in api("GET", SESSION + "/inbox")
                     if item["type"] == "synthetic" and item["payload"].get("metadata", {}).get("jobID") == job_id), None)

    def release_fifo(case):
        try:
            fd = os.open(workspace / (case + ".fifo"), os.O_WRONLY | os.O_NONBLOCK)
        except OSError as error:
            if error.errno != errno.ENXIO:
                raise
            return False
        with os.fdopen(fd, "w") as output:
            output.write("release\n")
        return True

    with provider(*(Event() for _ in range(4)), chat_override=script) as (config, _, _):
        config["experimental"] = {"full_codemode": True}
        config["permissions"] = [{"action": action, "resource": "*", "effect": "allow"} for action in ("execute", "shell")]
        env.update(OPENCODE_CONFIG_CONTENT=json.dumps(config), OPENCODE_FLAGS="full_codemode")
        with server(daemon, state, workspace, env, crash_on_exit=True) as (port, _, _), ExitStack() as stack:
            stream = Stream(stack, port, "Code Mode jobs", query=urlencode({"types": "experimental.job.updated"}))
            api("POST", "/api/session", {"id": SESSION_ID, "title": "Code Mode jobs", "agent": "build",
                                         "model": {"providerID": "fixture", "id": "scripted"},
                                         "location": {"directory": str(workspace)}})
            for case in ("explicit", "timeout", "manual"):
                job_id = submit(case)
                until(lambda: release_fifo(case), f"{daemon.source} read from {case} FIFO")
                check_notice(case, job_id, "completed")
                checks[case + " completed event"] = event(job_id, "completed")
            checks["manual steering"] = until(
                lambda: next((row.get("text") for row in history() if "- codemode: Code Mode script" in row.get("text", "")), None),
                f"{daemon.source} recorded the manual background steering note")
            cancelled = submit("cancel")
            api("POST", f"{JOB}/{cancelled}/cancel", status=204)
            api("POST", f"{JOB}/{cancelled}/cancel", status=204)
            checks["cancel event"] = event(cancelled, "cancelled")
            checks["cancel list"] = [job_view(row) for row in listed(status="cancelled")]
            until(lambda: vanished([processes["cancel"]]), f"{daemon.source} stopped the cancelled script shell")
            require(not notice(cancelled), f"{daemon.source} sent an unsolicited cancellation notice during the run")
            restarted = submit("restart")
            api("POST", f"/api/experimental/session/{SESSION_ID}/wait", status=204)
            require([row["id"] for row in listed(status="running")] == [restarted],
                    f"{daemon.source} lost the detached job before the crash")
        with server(daemon, state, workspace, env) as (port, _, _):
            # An idle owner receives the recovery notice in its inbox. A later prompt delivers it to history.
            queued = until(lambda: pending_notice(restarted), f"{daemon.source} queued the restart notice", timeout=25)
            require(queued["payload"]["metadata"] == {"source": "codemode", "jobID": restarted, "state": "cancelled"}
                    and not notice(restarted), f"{daemon.source} did not keep the idle owner's restart notice queued")
            api("POST", SESSION + "/prompt", {"text": "Continue after the server restart."})
            api("POST", f"/api/experimental/session/{SESSION_ID}/wait", status=204)
            delivered = check_notice("restart", restarted, "cancelled")
            require(delivered["id"] == queued["id"] and not pending_notice(restarted),
                    f"{daemon.source} did not consume the original restart receipt")
            require((workspace / "restart.starts").read_text() == "started\n", f"{daemon.source} replayed the interrupted script")
            until(lambda: vanished([processes["restart"]]), f"{daemon.source} stopped the interrupted script shell")
            checks["restart did not replay the script"] = True
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 Code Mode jobs", __doc__)
