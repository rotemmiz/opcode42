#!/usr/bin/env python3
"""Pair real model-created child prompt hooks with the pinned release."""

import json
from threading import Event
from urllib.parse import urlencode

from capture import probe
from capture_v2_persistent_restart import until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, pair_checks, prepare, server
from v2_effect_prompt_fixture import BROWSER_GRANT, PARENT, SHELL_RULE, prepare_plugin, read_records
from v2_instruction_fixture import provider

RULES = [SHELL_RULE, BROWSER_GRANT, {"action": "skill", "resource": "browser", "effect": "allow"}]


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    plugin = prepare_plugin(state, env)
    records = workspace / "prompt-hooks.jsonl"
    checks, seen = {}, []
    scenarios = {f"Launch {kind}.": kind for kind in ("admit", "defect", "cancel")}

    def chat(text, request):
        if kind := scenarios.get((text or "").removesuffix(" [first] [second]")):
            assert "subagent" in {tool["function"]["name"] for tool in request.get("tools", [])}
            args = {"agent": "explore", "description": f"Observer {kind}", "prompt": f"Fixture child {kind}.",
                    "model": "fixture/scripted"}
            tool = {"index": 0, "id": f"call_observer_{kind}", "type": "function",
                    "function": {"name": "subagent", "arguments": json.dumps(args)}}
            return {"role": "assistant", "tool_calls": [tool]}, "tool_calls"
        if text and "Fixture child " in text:
            seen.append(text)
        return {"role": "assistant", "content": "Fixture answer"}, "stop"

    def call(method, route, payload=None, status=200):
        reply = probe(port, method, route, USER, payload, password=PASSWORD)
        assert reply["status"] == status, (daemon.source, method, route, reply)
        return reply.get("body", {}).get("data")

    def session(session_id, suffix=""):
        return call("GET", f"/api/session/{session_id}{suffix}")

    def jobs():
        return call("GET", "/api/experimental/job?" + urlencode({"kind": "subagent", "sessionID": PARENT}))

    def wait(session_id):
        call("POST", f"/api/experimental/session/{session_id}/wait", status=204)

    def check(label, actual, expected):
        assert actual == expected, (daemon.source, label, actual, expected)
        checks[label] = actual

    with provider(*(Event() for _ in range(4)), chat_override=chat) as (config, _, _):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps({**config, "plugins": [{"package": str(plugin)}]})
        with server(daemon, state, workspace, env) as (port, _, _):
            call("POST", "/api/session", {"id": PARENT, "agent": "build", "permissions": RULES,
                 "model": {"providerID": "fixture", "id": "scripted"}, "location": {"directory": str(workspace)}})
            for launch, kind in scenarios.items():
                instruction = f"Fixture child {kind}."
                call("POST", f"/api/session/{PARENT}/prompt", {"text": launch})
                marker = until(lambda: next((row for row in read_records(records) if row.get("scenario") == kind), None),
                               f"{kind} child hook pause")
                child = marker["sessionID"]
                info = session(child)
                check(f"{kind} child is persisted with inherited grants during the hook",
                      [info["parentID"], info["permissions"], marker["permissions"]], [PARENT, RULES, RULES])
                check(f"{kind} has no receipt, history, job or model input during the hook",
                      [session(child, "/inbox"), session(child, "/message"), jobs(),
                       [text for text in seen if instruction in text]], [[], [], [], []])
                if kind == "cancel":
                    call("POST", f"/api/session/{PARENT}/interrupt")
                    until(lambda: any(row["id"] == marker["id"] and row["stage"] == "cancelled"
                                      for row in read_records(records)), "child hook cancellation finalizer")
                else:
                    (workspace / f"{kind}.release").touch()
                wait(PARENT)
                if kind == "admit":
                    until(lambda: any(instruction in text for text in seen), "admitted child model request")
                    wait(child)
                    until(lambda: not jobs(), "admitted child job completion")
                    check("successful callback revoked both stale browser grants", session(child)["permissions"], [SHELL_RULE])
                    check("the model received the transformed child prompt",
                          [text for text in seen if instruction in text],
                          [f"You are a subagent spawned by another session.\n{instruction} [first] [second]"])
                else:
                    check(f"{kind} leaves the committed child empty with its inherited grants",
                          [session(child)["permissions"], session(child, "/inbox"), session(child, "/message"),
                           jobs(), [text for text in seen if instruction in text]], [RULES, [], [], [], []])
                stages = [row["stage"] for row in read_records(records) if row["id"] == marker["id"]]
                check(f"{kind} hook sequence", stages, ["first", "waiting"] +
                      {"admit": ["second"], "defect": [], "cancel": ["cancelled"]}[kind])
            check("parent retains both browser grants", session(PARENT)["permissions"], RULES)
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 Effect model child prompt admission", __doc__)
