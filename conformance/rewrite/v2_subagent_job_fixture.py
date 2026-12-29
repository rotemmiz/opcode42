"""Exercise the stock model-driven subagent tool with a held local provider."""

from contextlib import ExitStack
import json
from threading import Event
import time
from urllib.parse import urlencode

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, prepare, server
from v2_event_bootstrap_fixture import Stream
from v2_instruction_fixture import provider

JOB = "/api/experimental/job"
PARENT = "ses_subagent_job_parent"
LAUNCH = "Launch a controlled child."
FOLLOW_UP = "Send a question to the active child."
REOPEN = "Start a new generation of the same child."
FOREIGN = "Try to follow up outside this parent."
DENIED = "Try to start a child against the permission rule."
OUTSIDE = "ses_subagent_job_unrelated"
FIRST_CHILD = "Wait at the first child barrier."
NEXT_CHILD = "Return only the follow-up answer."
HELD_CHILD = "Wait at the second child barrier."
ANSWER = "Fixture follow-up answer."


def exercise_model_subagent(daemon, state, observations):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    held, release, held_again, release_again = (Event() for _ in range(4))
    child = None
    model = {"providerID": "fixture", "id": "scripted"}

    def script(text, request):
        if text in (LAUNCH, FOLLOW_UP, REOPEN, FOREIGN, DENIED):
            names = {tool["function"]["name"] for tool in request.get("tools", [])}
            if text not in (FOREIGN, DENIED):
                require("subagent" in names, f"subagent unavailable to the parent model: {names}")
            title, prompt = {
                LAUNCH: ("Fixture review", FIRST_CHILD),
                FOLLOW_UP: ("Join running review", NEXT_CHILD),
                REOPEN: ("Reopened review", HELD_CHILD),
                FOREIGN: ("Foreign session", "This message must stay outside the unrelated session."),
                DENIED: ("Denied review", "This child must not start."),
            }[text]
            args = {"agent": "explore", "description": title, "prompt": prompt, "model": "fixture/scripted"}
            if text in (FOLLOW_UP, REOPEN, FOREIGN):
                args["sessionID"] = OUTSIDE if text == FOREIGN else child
            call = {"index": 0, "id": "call_" + text.split()[0].lower(), "type": "function",
                    "function": {"name": "subagent", "arguments": json.dumps(args)}}
            return {"role": "assistant", "tool_calls": [call]}, "tool_calls"
        if text.endswith(FIRST_CHILD):
            held.set()
            require(release.wait(12), "first child never released")
            return {"role": "assistant", "content": "Initial child answer."}, "stop"
        if text.endswith(HELD_CHILD):
            held_again.set()
            require(release_again.wait(12), "second child never released")
        if text.endswith(NEXT_CHILD):
            return {"role": "assistant", "content": ANSWER}, "stop"
        return {"role": "assistant", "content": "Parent acknowledgement."}, "stop"

    def call(method, route, status=200, body=None):
        reply = probe(port, method, route, "opencode", body, password=PASSWORD)
        require(reply["status"] == status, f"{method} {route}: expected {status}, got {reply!r}")
        return reply.get("body")

    def start(text):
        call("POST", f"/api/session/{PARENT}/prompt", body={"text": text})

    def wait(session_id):
        call("POST", f"/api/experimental/session/{session_id}/wait", 204)

    def jobs(**query):
        return call("GET", JOB + "?" + urlencode({"kind": "subagent", **query}))["data"]

    def messages():
        return call("GET", f"/api/session/{PARENT}/message?order=asc")["data"]

    def reports():
        return [row for row in messages() if row.get("metadata", {}).get("source") == "subagent"]

    def running_job(title):
        rows = jobs(sessionID=PARENT, status="running")
        require(len(rows) == 1, f"unexpected live jobs: {rows!r}")
        job = rows[0]
        fields = {"kind": "subagent", "id": job["childSessionID"], "sessionID": PARENT, "status": "running",
                  "title": title, "childSessionID": job["childSessionID"], "agent": "Explore", "description": title}
        require({key: value for key, value in job.items() if key != "time"} == fields and
                set(job["time"]) == {"started"} and job["time"]["started"] > 0, f"wrong job shape: {job!r}")
        return job

    def report_view(report, title, status, text):
        meta = {"source": "subagent", "childID": child, "agent": "Explore", "state": status}
        expected = (f'<background-result kind="subagent" sessionID="{child}" state="{status}"'
                    f' description="{title}">\n{text}\n</background-result>')
        require(report["metadata"] == meta and report["description"] == title and report["text"] == expected,
                f"bad model-launched child result: {report!r}")
        return {"status": status, "description": title, "agent": meta["agent"], "output": text}

    def event_job(status):
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            event = stream.frame(deadline)
            if event and event["data"]["info"]["status"] == status:
                job = event["data"]["info"]
                require(job["kind"] == "subagent" and job["id"] == child and job["sessionID"] == PARENT and
                        "location" not in event, f"wrong job update {event!r}")
                return
        raise RuntimeError(f"No {status} Job update")

    gates = (Event() for _ in range(4))
    with provider(*gates, chat_override=script) as (cfg, _, _):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(cfg)
        try:
            with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
                stream = Stream(stack, port, "model subagent jobs", query=urlencode({"types": "experimental.job.updated"}))
                call("POST", "/api/session", body={"id": PARENT, "title": "Job parent", "agent": "build", "model": model})
                start(LAUNCH)
                require(held.wait(8), "first model-launched child did not start")
                first = running_job("Fixture review")
                child = first["childSessionID"]
                event_job("running")
                child_info = call("GET", f"/api/session/{child}")["data"]
                require(child_info["parentID"] == PARENT and child_info["agent"] == "explore" and
                        all(child_info["model"][key] == value for key, value in model.items()), "child lost parent, agent, or model")
                require(jobs(sessionID=child, descendants="true") == [], "child was incorrectly the owner of its own Job")
                wait(PARENT)
                observations["model-subagent-list"] = {key: first[key] for key in ("kind", "status", "agent", "description")}

                start(FOLLOW_UP)
                wait(PARENT)
                require(running_job("Fixture review") == first, "running follow-up replaced the live Job")
                release.set()
                until(reports, "model-launched child to deliver a follow-up result")
                wait(child)
                wait(PARENT)
                complete = reports()
                require(len(complete) == 1 and not jobs(), f"follow-up duplicated or retained a Job: {complete!r}")
                observations["model-subagent-followup"] = report_view(complete[0], "Fixture review", "completed", ANSWER)

                start(REOPEN)
                require(held_again.wait(8), "new child generation did not reach provider")
                wait(PARENT)
                second = running_job("Reopened review")
                require(second["id"] == child and second["time"]["started"] > first["time"]["started"], "idle follow-up did not start a new generation")
                call("POST", f"{JOB}/{child}/cancel", 204)
                call("POST", f"{JOB}/{child}/cancel", 204)
                release_again.set()
                event_job("cancelled")
                until(lambda: len(reports()) == 2, "new child generation to report cancellation")
                wait(child)
                wait(PARENT)
                final = reports()
                require(len(final) == len({row["id"] for row in final}) == 2 and not jobs(), "cancellation duplicated or retained a Job")
                observations["model-subagent-cancel"] = report_view(final[1], "Reopened review", "cancelled", "Subagent cancelled")

                call("POST", "/api/session", body={"id": OUTSIDE, "title": "Unrelated session"})
                start(FOREIGN)
                wait(PARENT)
                require(call("GET", f"/api/session/{OUTSIDE}/message")["data"] == [] and not jobs(),
                        "follow-up sent work to a session outside the current parent")
                observations["model-subagent-foreign"] = True

                call("PATCH", f"/api/session/{PARENT}", 204, {"permissions": [
                    {"action": "subagent", "resource": "explore", "effect": "deny"},
                ]})
                start(DENIED)
                wait(PARENT)
                children = call("GET", "/api/session?" + urlencode({"parentID": PARENT}))["data"]
                require([info["id"] for info in children] == [child] and not jobs(),
                        "denied model call created a child or a job")
                observations["model-subagent-denied"] = True
        finally:
            release.set()
            release_again.set()
