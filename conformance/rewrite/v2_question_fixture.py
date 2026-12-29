#!/usr/bin/env python3
"""Pair the V2 model question and client form round trip with stock OpenCode."""

import json
from threading import Event
from urllib.parse import urlencode

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, initialize_repository, pair_checks, server
from v2_instruction_fixture import message_text, provider


CALL = "call_question_fixture"
FEEDBACK = "Use the workspace default"
OPTIONS = [{"label": "One", "description": "The first option"}, {"label": "Two", "description": "The second option"}]
QUESTIONS = [
    {"header": "Runtime", "question": "Which runtime?", "options": OPTIONS},
    {"header": "Checks", "question": "Which checks?", "options": OPTIONS, "multiple": True},
    {"header": "Notes", "question": "Any notes?", "options": []},
]
ANSWER = {"q0": "Custom λ", "q1": ["One", "Extra"]}


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace = state / "question workspace"
    initialize_repository(workspace, env)
    checks, catalogs = {}, {}

    def script(prompt, request):
        label = prompt.removeprefix("Question fixture ")
        if label == prompt:
            return {"role": "assistant", "content": "Question fixture finished"}, "stop"
        catalogs[label] = {row["function"]["name"]: row["function"] for row in request.get("tools", [])}
        if "question" not in catalogs[label] or label in ("denied", "full"):
            return {"role": "assistant", "content": "Question fixture finished"}, "stop"
        arguments = {"questions": [] if label == "invalid" else QUESTIONS}
        return {"role": "assistant", "tool_calls": [{"index": 0, "id": CALL, "type": "function",
            "function": {"name": "question", "arguments": json.dumps(arguments)}}]}, "tool_calls"

    def call(method, route, body=None, status=200):
        result = probe(port, method, route, USER, body, password=PASSWORD)
        require(result["status"] == status, f"{daemon.source} {method} {route}: {result!r}")
        return result.get("body") or {}

    def turn(label, rule=None):
        start = len(requests)
        session = "ses_question_fixture_" + label.replace("-", "_")
        route = "/api/session/" + session
        permissions = [{"action": "question", "resource": "*", "effect": rule}] if rule else []
        call("POST", "/api/session", {"id": session, "agent": "build", "permissions": permissions,
             "model": {"providerID": "fixture", "id": "scripted"}, "location": {"directory": str(workspace)}})
        call("POST", route + "/prompt", {"text": "Question fixture " + label})
        until(lambda: label in catalogs, f"{daemon.source} sees the {label} model request")
        if label in ("denied", "full"):
            call("POST", f"/api/experimental/session/{session}/wait", status=204)
            checks[label] = "question" in catalogs[label]
            return
        require("question" in catalogs[label], f"{daemon.source} omits the question tool for {label}")
        if rule == "ask":
            requests_for_turn = until(lambda: call("GET", route + "/permission")["data"], "question permission")
            require(len(requests_for_turn) == 1, f"Unexpected permissions: {requests_for_turn!r}")
            request = requests_for_turn[0]
            checks[label + "-permission"] = {k: request[k] for k in ("action", "resources", "save", "metadata") if k in request}
            require(request["source"]["id"] == CALL and request["source"]["type"] == "tool", f"Wrong permission source: {request!r}")
            decision = {"decision": "reject" if label.startswith("decline") else "once"}
            if label == "decline-feedback":
                decision["message"] = FEEDBACK
            call("POST", route + "/permission/" + request["id"] + "/reply", decision, status=204)
        form = None
        if label not in ("invalid", "decline", "decline-feedback"):
            forms = until(lambda: call("GET", route + "/form")["data"], f"{daemon.source} creates {label} form")
            require(len(forms) == 1, f"Unexpected forms: {forms!r}")
            form = forms[0]
            path = route + "/form/" + form["id"]
            require(call("GET", path)["data"]["state"] == {"status": "pending"}, "Form did not start pending")
            if label == "answer":
                bad = call("POST", path + "/reply", {"answer": {"q0": True}}, status=400)
                checks["invalid-answer"] = {key: bad[key] for key in ("_tag", "message") if key in bad}
                require(call("GET", path)["data"]["state"] == {"status": "pending"}, "Invalid reply settled form")
                call("POST", path + "/reply", {"answer": ANSWER}, status=204)
            elif label == "interrupt":
                call("POST", route + "/interrupt")
            elif label == "evict":
                query = urlencode({"location[directory]": str(workspace)})
                call("DELETE", "/api/debug/location?" + query, status=204)
            else:
                query = "?" + urlencode({"message": FEEDBACK}) if label == "dismiss-feedback" else ""
                call("DELETE", path + query, status=204)
        call("POST", f"/api/experimental/session/{session}/wait", status=204)
        require(call("GET", route + "/form")["data"] == [], "Settled question leaked into pending forms")
        history = call("GET", route + "/message")["data"]
        assistant, question = next((row, part) for row in history if row["type"] == "assistant"
                                   for part in row["content"] if part.get("id") == CALL and part.get("name") == "question")
        result = question["state"]
        expected_status = "completed" if label == "answer" else "error"
        require(result["status"] == expected_status, f"{daemon.source} unexpected {label} result: {result!r}")
        wire = [message_text(message) for request in requests[start:] for message in request["messages"]
                if message.get("tool_call_id") == CALL]
        checks[label] = {"tool": result, "assistant_error": assistant.get("error"),
                         "idle": [row["outcome"] for row in history if row["type"] == "idle"], "wire": wire}
        if form is not None:
            require(form["sessionID"] == session and form["metadata"]["tool"] == {"id": CALL, "messageID": assistant["id"]},
                    f"Form did not link to the producing tool call: {form!r}")
            if label == "evict":
                settlement = call("GET", path, status=404)["_tag"]
            else:
                settlement = call("GET", path)["data"]["state"]
            checks[label]["form"] = {"title": form["title"], "kind": form["metadata"]["kind"], "fields": form["fields"],
                                     "settlement": settlement}

    with provider(*(Event() for _ in range(4)), chat_override=script) as (config, requests, _):
        with server(daemon, state, workspace, {**env, "OPENCODE_CONFIG_CONTENT": json.dumps(config)}) as (port, _, _):
            turn("denied", "deny")
            turn("answer", "ask")
            turn("dismiss")
            turn("dismiss-feedback")
            turn("interrupt")
            turn("decline", "ask")
            turn("decline-feedback", "ask")
            turn("invalid")
            turn("evict")
        config["experimental"] = {"full_codemode": True}
        with server(daemon, state, workspace, {**env, "OPENCODE_CONFIG_CONTENT": json.dumps(config),
                                              "OPENCODE_FLAGS": "full_codemode"}) as (port, _, _):
            turn("full")
    checks["schema"] = catalogs["answer"]["question"]["parameters"]
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 question and form tool", __doc__)
