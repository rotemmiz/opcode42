#!/usr/bin/env python3
"""Pair scoped Effect registrations and real tool execution with OpenCode 2.4.5."""

import json
import os
from pathlib import Path
import shutil
from threading import Event

from capture import probe
from capture_v2_persistent_restart import until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, pair_checks, prepare, server
from v2_instruction_fixture import provider

FIXTURE = Path(__file__).resolve().parent / "fixtures/plugin-effect-tool"
DIRECT = "fixture_tabs_inspect"
CODE = '''const found = search({ namespace: "fixture" }).items;
const described = search("conjunctive").items.some((item) => item.path === "tools.fixture.tabs.inspect");
const output = await tools.fixture.tabs.inspect({ value: "41" });
return { found: found.map((item) => item.path), described, value: output.value, codemode: output.codemode };'''
SCENARIOS = {
    "Script fixture.": ("execute", {"code": CODE}),
    "Direct fixture.": (DIRECT, {"value": "42"}),
    "Rejected fixture.": (DIRECT, {"value": 43}),
    "Denied fixture.": (DIRECT, {"value": "44"}),
    "Transformed fixture.": (DIRECT, {"value": "46"}),
    "Unrelated fixture.": (DIRECT, {"value": "45"}),
    "Cancel fixture.": (DIRECT, {"value": "99"}),
}


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, _, _, _, unrelated, *_ = prepare(state, env)
    plugin = state / "effect-tool-plugin"
    shutil.copytree(FIXTURE, plugin)
    host = Path(os.environ["OPCODE42_V2_PLUGIN_PROBE"]).resolve(strict=True)
    (plugin / "node_modules").symlink_to(host / "node_modules", target_is_directory=True)
    env["OPCODE42_V2_PLUGIN_HOST"] = str(host / "worker.ts")
    (workspace / "opencode.json").write_text(json.dumps({"plugins": [{"package": str(plugin)}]}))
    log = workspace / "tool-calls.jsonl"
    catalogs, checks = {}, {}

    def chat(text, request):
        if text in SCENARIOS:
            catalogs[text] = {entry["function"]["name"] for entry in request.get("tools", [])}
            name, arguments = SCENARIOS[text]
            call = {"index": 0, "id": "call_fixture", "type": "function",
                    "function": {"name": name, "arguments": json.dumps(arguments)}}
            return {"role": "assistant", "tool_calls": [call]}, "tool_calls"
        return {"role": "assistant", "content": "Fixture finished"}, "stop"

    def check(label, actual, expected):
        assert actual == expected, (daemon.source, label, actual, expected)
        checks[label] = actual

    def call(method, route, body=None, status=200):
        reply = probe(port, method, route, USER, body, password=PASSWORD)
        assert reply["status"] == status, (daemon.source, method, route, reply)
        return reply.get("body", {}).get("data")

    def rows():
        return [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []

    def transcripts(session):
        return [part["state"] for message in call("GET", f"/api/session/{session}/message")
                for part in message.get("content", []) if part["type"] == "tool"]

    with provider(*(Event() for _ in range(4)), chat_override=chat) as (config, _, _):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
        with server(daemon, state, workspace, env) as (port, _, _):
            for text in SCENARIOS:
                action = text.split()[0].lower()
                session = f"ses_effect_tool_{action}"
                permissions = [] if action == "script" else [{"action": "execute", "resource": "*", "effect": "deny"}]
                if action not in ("transformed", "unrelated"):
                    permissions.append({"action": "fixture", "resource": "*", "effect": "deny" if action == "denied" else "allow"})
                directory = unrelated if action == "unrelated" else workspace
                call("POST", "/api/session", {"id": session, "agent": "build", "permissions": permissions,
                     "model": {"providerID": "fixture", "id": "scripted"}, "location": {"directory": str(directory)}})
                call("POST", f"/api/session/{session}/prompt", {"text": text})
                if action == "cancel":
                    until(lambda: any(row.get("value") == 99 for row in rows()), "long-running Effect tool entered")
                    call("POST", f"/api/session/{session}/interrupt")
                    until(lambda: any(row.get("cancelled") for row in rows()), "Effect tool finalized after interrupt")
                call("POST", f"/api/experimental/session/{session}/wait", status=204)
                names = catalogs[text]
                check(f"{action} provider-visible fixture tools", sorted(name for name in names if name.startswith("fixture_")),
                      [] if action == "unrelated" else ["fixture_direct", DIRECT] if action in {"direct", "rejected", "cancel"}
                      else ["fixture_direct"])
                if action in ("script", "direct"):
                    outputs = [item["text"] for tool in transcripts(session) if tool["status"] == "completed"
                               for item in tool["content"] if item["type"] == "text"]
                    expected = {"found": ["tools.fixture.tabs.inspect"], "described": True, "value": "42", "codemode": True}
                    check(f"{action} model-visible tool result", [json.loads(outputs[0])] if action == "script" else outputs,
                          [expected] if action == "script" else ["fixture reply 43"])
                elif action in ("rejected", "denied", "transformed", "unrelated"):
                    check(f"{action} cannot reach tool execution", [tool["status"] for tool in transcripts(session)], ["error"])
            check("scoped invocations received decoded input and their owning turn",
                  rows(), [{"value": value, "codemode": value == 41, "owned": True, "identified": True}
                           for value in (41, 42, 99)] + [{"cancelled": True}])
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 Effect tools", __doc__)
