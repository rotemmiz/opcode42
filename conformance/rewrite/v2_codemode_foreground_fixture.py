#!/usr/bin/env python3
"""Pair confined foreground scripts and authorized tool calls in V2 sessions."""

from contextlib import ExitStack
import json
from threading import Event
import time

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_automation_prompt_fixture import fetch_fixture
from v2_bootstrap_fixture import PASSWORD, USER, pair_checks, prepare, server
from v2_event_bootstrap_fixture import Stream
from v2_instruction_fixture import provider

SESSION = "/api/session/ses_codemode_foreground"
PROGRAMS = {
    "Calculate in Code Mode.": ("value", 'console.log("fixture"); return { value: 6 * 7 };'),
    "Write a file through Code Mode.": ("write", r'return await tools.write({path:"codemode.txt",content:"fixture\n"});'),
    "Read a command result through Code Mode.": ("shell", 'return (await tools.shell({command:"printf marker",description:"Print a fixture marker"})).output;'),
    "Read the file through Bun.": ("file", 'return (await Bun.file(path.resolve("codemode.txt")).text()).trim();'),
    "Replace a file through Code Mode.": ("replace", r'return await tools.write({path:"codemode.txt",content:"replacement\n"});'),
    "Fetch an HTTP result through Code Mode.": ("fetch", None),
    "Try the internal API in foreground Code Mode.": (
        "internal", 'try { await fetch("opencode:///api/session/current"); } catch (e) { return e.message.includes("URLs are off"); }'),
    "Try the denied edit.": ("denied", 'return await tools.write({path:"denied.txt",content:"denied"});'),
}


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    checks = {}

    def script(prompt, request):
        if prompt not in PROGRAMS:
            return {"role": "assistant", "content": "Received the script result."}, "stop"
        label, code = PROGRAMS[prompt]
        if label == "fetch":
            code = f"return (await (await fetch({json.dumps(origin + '/hold')})).json()).fixture;"
        names = {definition["function"]["name"] for definition in request.get("tools", [])}
        require("execute" in names and "write" not in names, f"{daemon.source}: wrong tool routing {names!r}")
        return {"role": "assistant", "tool_calls": [{"index": 0, "id": "call_" + label, "type": "function",
                "function": {"name": "execute", "arguments": json.dumps({"code": code})}}]}, "tool_calls"

    def api(method, route, body=None, status=200):
        reply = probe(port, method, route, USER, body, password=PASSWORD)
        require(reply["status"] == status, f"{daemon.source} {method} {route}: {reply!r}")
        return (reply.get("body") or {}).get("data")

    def result(label):
        return next((span["state"] for row in api("GET", SESSION + "/message?order=asc")
                     for span in row.get("content", []) if isinstance(span, dict) and span.get("id") == "call_" + label
                     and span.get("state", {}).get("status") in ("completed", "error")), None)

    release = Event()
    with provider(*(Event() for _ in range(4)), chat_override=script) as (config, _, _), fetch_fixture(release) as (origin, _, _):
        config["experimental"] = {"full_codemode": True}
        config["permissions"] = [{"action": action, "resource": "*", "effect": "allow"} for action in ("execute", "edit", "shell")]
        env.update(OPENCODE_CONFIG_CONTENT=json.dumps(config), OPENCODE_FLAGS="full_codemode")
        with server(daemon, state, workspace, env) as (port, _, _):
            api("POST", "/api/session", {"id": "ses_codemode_foreground", "title": "Foreground Code Mode",
                                         "agent": "build", "model": {"providerID": "fixture", "id": "scripted"},
                                         "location": {"directory": str(workspace)}})
            for prompt, (label, _) in PROGRAMS.items():
                if label == "denied":
                    api("PATCH", SESSION, {"permissions": [{"action": "edit", "resource": "*", "effect": "deny"}]}, 204)
                with ExitStack() as stream_scope:
                    if label == "fetch":
                        stream = Stream(stream_scope, port, f"{daemon.source} Code Mode progress")
                    api("POST", SESSION + "/prompt", {"text": prompt})
                    if label == "fetch":
                        deadline = time.monotonic() + 5
                        try:
                            while True:
                                event = stream.frame(deadline)
                                if not event or event["type"] != "session.tool.progress":
                                    continue
                                data = event["data"]
                                if data.get("id") == "call_fetch" and data["metadata"].get("toolCalls"):
                                    break
                            expected = [{"tool": "fetch", "status": "running", "input": {"method": "GET", "url": origin + "/hold"}}]
                            require(data["metadata"]["toolCalls"] == expected and result(label) is None,
                                    f"{daemon.source} expected live Fetch progress, got {data!r}")
                            checks["live fetch progress"] = [{**expected[0], "input": {"method": "GET", "url": "<origin>/hold"}}]
                        finally:
                            release.set()
                tool = until(lambda: result(label), f"{daemon.source} returned {label}", timeout=20)
                require(tool["status"] == "completed", f"{daemon.source} {label}: {tool!r}")
                if label == "denied":
                    require(tool["metadata"].get("error") is True and not (workspace / "denied.txt").exists(),
                            f"{daemon.source} accepted a denied script write: {tool!r}")
                    checks[label] = True
                    continue
                if label in ("file", "fetch", "internal"):
                    text = "fixture" if label == "file" else "true"
                    require(tool["content"] == [{"type": "text", "text": text}],
                            f"{daemon.source} returned incorrect {label} content: {tool!r}")
                    traces = tool["metadata"]["toolCalls"]
                    require(traces, f"{daemon.source} {label} did not report extension calls")
                    traces = json.loads(json.dumps(traces).replace(str(workspace), "<workspace>").replace(origin, "<origin>"))
                    checks[label] = {"content": tool["content"], "toolCalls": traces}
                    continue
                checks[label] = {"content": tool["content"], "toolCalls": tool["metadata"]["toolCalls"],
                                 "truncated": tool["metadata"]["truncated"]}
                if label in ("write", "replace"):
                    changes = tool["metadata"]["files"]
                    expected = {"file": "codemode.txt", "status": "modified"}
                    if label == "write":
                        expected.update(status="added", additions=1, deletions=0,
                                        patch="Index: codemode.txt\n" + "=" * 67 + "\n--- codemode.txt\n+++ codemode.txt\n"
                                              "@@ -0,0 +1,1 @@\n+fixture\n")
                    require(changes == [expected], f"{daemon.source} wrong {label} changes: {changes!r}")
                    checks[label]["files"] = changes
            checks["saved bytes"] = (workspace / "codemode.txt").read_text()
            require(checks["saved bytes"] == "replacement\n", f"{daemon.source} wrote incorrect data")
            checks["foreground job list"] = api("GET", "/api/experimental/job?kind=codemode")
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 foreground Code Mode", __doc__)
