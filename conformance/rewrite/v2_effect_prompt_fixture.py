#!/usr/bin/env python3
"""Pair Effect prompt preparation and persisted child grants with OpenCode 2.4.5."""

from contextlib import closing
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import shutil
import socket

from capture import probe
from capture_v2_persistent_restart import until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, PASSWORD, USER, credential, pair_checks, prepare, server

FIXTURE = Path(__file__).resolve().parent / "fixtures/plugin-effect-prompt"
PARENT = "ses_effect_prompt_parent"
CHILD = "ses_effect_prompt_child"
BROWSER_GRANT = {"action": "browser", "resource": "*", "effect": "allow"}
SHELL_RULE = {"action": "shell", "resource": "*", "effect": "deny"}


def prepare_plugin(state, env):
    host = Path(os.environ["OPCODE42_V2_PLUGIN_PROBE"]).resolve(strict=True)
    env["OPCODE42_V2_PLUGIN_HOST"] = str(host / "worker.ts")
    plugin = state / "effect-prompt-plugin"
    shutil.copytree(FIXTURE, plugin)
    (plugin / "node_modules").symlink_to(host / "node_modules", target_is_directory=True)
    return plugin


def read_records(records):
    return [json.loads(line) for line in records.read_text().splitlines()] if records.exists() else []


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    directory = str(workspace.resolve())
    plugin = prepare_plugin(state, env)
    (workspace / "opencode.json").write_text(json.dumps({"plugins": [{"package": str(plugin)}]}))
    records = workspace / "prompt-hooks.jsonl"
    checks = {}

    def check(label, actual, expected):
        if actual != expected:
            raise AssertionError(f"{daemon.source} {label}: expected {expected!r}, got {actual!r}")
        checks[label] = actual

    def hook_stages(message):
        return [row["stage"] for row in read_records(records) if row["id"] == message]

    with server(daemon, state, workspace, env) as (port, _, _):
        def operation(method, route, body=None, status=200):
            reply = probe(port, method, "/api/session" + route, USER, body, password=PASSWORD)
            if reply["status"] != status:
                raise AssertionError(f"{daemon.source} {method} {route}: expected HTTP {status}, got {reply!r}")
            return reply.get("body", {})

        def get(session):
            return operation("GET", "/" + session)["data"]

        def prompt(session, key, text, status=200, **extra):
            return operation("POST", "/" + session + "/prompt", {
                "id": key, "text": text, "resume": False, **extra,
            }, status=status)

        def pending(session):
            items = operation("GET", "/" + session + "/inbox")["data"]
            return [item["id"] for item in items]

        operation("POST", "", {"id": PARENT, "location": {"directory": directory},
                                "permissions": [SHELL_RULE, BROWSER_GRANT]})
        operation("POST", "", {"id": CHILD, "parentID": PARENT})
        check("created child inherits parent grant", get(CHILD)["permissions"], [SHELL_RULE, BROWSER_GRANT])

        receipt = prompt(CHILD, "msg_effect_prompt_child", "child input", metadata={"input": 5},
                         files=[{"uri": "file:///opcode42-missing-prompt-fixture", "name": "missing.txt"}])["data"]
        payload = {
            "text": "child input [first] [second]",
            "metadata": {
                "input": 5, "deliveryBeforeHook": "steer", "child": True,
                "observedSession": CHILD, "observedMessage": "msg_effect_prompt_child",
                "originalFields": ["files", "text"],
            },
        }
        check("hook transforms draft before attachment validation and admission", receipt["payload"], payload)
        check("hook changes delivery on the durable receipt", receipt["delivery"], "queue")
        check("callback revoked inherited grant before admission", get(CHILD)["permissions"], [SHELL_RULE])
        check("callbacks run in order, disposed and provider-only hooks skip",
              hook_stages("msg_effect_prompt_child"), ["first", "second"])
        retry = prompt(CHILD, "msg_effect_prompt_child", "different text")["data"]
        check("an existing durable receipt does not run preparation again", retry == receipt, True)
        check("replayed receipt does not call hooks", hook_stages("msg_effect_prompt_child"), ["first", "second"])

        parent = prompt(PARENT, "msg_effect_prompt_parent", "parent input", delivery="queue")["data"]
        check("ordinary prompt sees the explicit delivery mode and root owner",
              [parent["payload"]["metadata"]["deliveryBeforeHook"], parent["payload"]["metadata"]["child"]],
              ["queue", False])
        check("parent keeps its own browser grant", get(PARENT)["permissions"], [SHELL_RULE, BROWSER_GRANT])

        failure = prompt(CHILD, "msg_effect_prompt_defect", "defect", status=500)
        check("uncaught hook defect stops admission", failure.get("_tag"), "UnknownError")
        check("later hook never runs after the defect", hook_stages("msg_effect_prompt_defect"), ["first"])
        check("a failed preparation does not leave an inbox item", pending(CHILD), ["msg_effect_prompt_child"])

        with closing(HTTPConnection(HOST, port, timeout=3)) as client:
            event_id = "msg_effect_prompt_cancel"
            client.request("POST", "/api/session/" + CHILD + "/prompt",
                           json.dumps({"id": event_id, "text": "cancel", "resume": False}),
                           headers={"Authorization": f"Basic {credential()}", "Content-Type": "application/json"})
            until(lambda: hook_stages(event_id) == ["first"], "waiting for prompt hook start")
            check("inbox stays readable and unchanged while the hook waits", pending(CHILD), ["msg_effect_prompt_child"])
            client.sock.shutdown(socket.SHUT_RDWR)
        until(lambda: "cancelled" in hook_stages(event_id), "waiting for the prompt hook finalizer")
        check("disconnect interrupts effect before admitting the prompt", hook_stages(event_id), ["first", "cancelled"])
        check("cancelled prompt has no durable receipt", pending(CHILD), ["msg_effect_prompt_child"])
        after = prompt(CHILD, "msg_effect_prompt_after_cancel", "retry with new ID")["data"]
        check("plugin still prepares prompts after cancellation", after["payload"]["text"],
              "retry with new ID [first] [second]")

    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 Effect prompt admission", __doc__)
