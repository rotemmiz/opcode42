#!/usr/bin/env python3
"""Pair native skill loading and reads with stock OpenCode."""

import json
from pathlib import Path
import re
from threading import Event
from urllib.parse import urlencode

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, initialize_repository, pair_checks, server
from v2_instruction_fixture import message_text, provider
from v2_skill_mcp_fixture import skill_fixture


CALL = "call_skill_tool_fixture"
FOLLOW_CALL = "call_skill_read_fixture"
PROMPT = "Skill fixture "
CONTINUATION = "Skill fixture finished"
FEEDBACK = "Use a different skill"
REMOTE = "team:deploy"
REMOTE_FILE = "skill://" + REMOTE + "/notes.txt"
REMOTE_ADDRESS = "team:skill://fixture/deploy/SKILL.md"
REMOTE_VERSION = REMOTE + "@sha256:30bc7a5266421ac04855287ea8766e0388f6d51487d9bbaa50c5314df7ac4de7"
LONG_BODY = ("LONG " + "x" * 125 + "\n") * 600


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    skills = workspace / ".opencode" / "skills"
    for name, manifest in {
        "visible": "---\nname: Visible skill\ndescription: About visible\n---\nUse the visible marker.\n",
        "manual": "---\ndescription: Manual skill\nmetadata: {opencode/autoinvoke: off}\n---\nUse manually.\n",
        "denied": "---\ndescription: Denied skill\n---\nDenied instructions.\n",
        "plain": "# No metadata\n",
        "large": "---\ndescription: Long skill\n---\n" + LONG_BODY,
    }.items():
        directory = skills / name
        directory.mkdir(parents=True)
        (directory / "SKILL.md").write_text(manifest)
    (skills / "visible" / "notes.txt").write_text("Supporting notes")
    behavior, trace, settings, mcp = skill_fixture(workspace)
    invocations, checks = {}, {}
    scope = urlencode({"location[directory]": str(workspace)})

    def tool_call(tool, arguments, call_id=CALL):
        return {"role": "assistant", "tool_calls": [{"index": 0, "id": call_id, "type": "function",
            "function": {"name": tool, "arguments": json.dumps(arguments)}}]}, "tool_calls"

    def script(prompt, request):
        label = prompt.removeprefix(PROMPT)
        if label not in invocations:
            messages = request["messages"]
            follow = any(message["role"] == "user" and message_text(message) == PROMPT + "remote-follow" for message in messages)
            if follow and not any(message.get("tool_call_id") == FOLLOW_CALL for message in messages):
                for message in messages:
                    if message.get("tool_call_id") == CALL:
                        path = re.search(r"<file>(skill://[^<]*/notes\.txt)</file>", message_text(message))
                        if path:
                            return tool_call("read", {"path": path[1]}, FOLLOW_CALL)
            return {"role": "assistant", "content": CONTINUATION}, "stop"
        arguments, _ = invocations[label]
        name = "read" if arguments and "path" in arguments else "skill"
        tool = next((entry["function"] for entry in request.get("tools", [])
                     if entry["function"]["name"] == name), None)
        observed = {"available": tool is not None}
        if name == "skill":
            system = "\n".join(message_text(message) for message in request["messages"] if message["role"] == "system")
            listing = re.search(r"<available_skills>.*?</available_skills>", system, flags=re.S)
            observed.update(schema=tool and tool["parameters"], skills=listing and listing[0])
        invocations[label] = (arguments, observed)
        if tool is None or arguments is None:
            return {"role": "assistant", "content": CONTINUATION}, "stop"
        return tool_call(name, arguments)

    def fetched_files():
        return [row["params"]["uri"] for line in trace.read_text().splitlines()
                if (row := json.loads(line))["method"] == "resources/read"]

    def call(method, route, body=None, status=200):
        result = probe(port, method, route, USER, body, password=PASSWORD)
        require(result["status"] == status, f"{daemon.source} {method} {route}: {result!r}")
        return (result.get("body") or {}).get("data")

    def turn(label, arguments, expected="completed", *, permission=None, resource="visible", action="skill", reply=None):
        invocations[label] = (arguments, None)
        start = len(requests)
        session = "ses_skill_tool_fixture_" + label.replace("-", "_")
        route = "/api/session/" + session
        rules = [{"action": action, "resource": resource, "effect": permission}] if permission else []
        call("POST", "/api/session", {"id": session, "agent": "build", "permissions": rules,
             "model": {"providerID": "fixture", "id": "scripted"}, "location": {"directory": str(workspace)}})
        before = fetched_files() if label.startswith("read-") else None
        call("POST", route + "/prompt", {"text": PROMPT + label})
        observed = until(lambda: invocations[label][1], f"{daemon.source} sees the {label} model request")
        require(observed["available"] == (arguments is not None), f"{daemon.source} unexpected tool availability for {label}")
        pending = None
        if reply:
            pending, = until(lambda: call("GET", route + "/permission"), f"{daemon.source} requests {label} permission")
            if before is not None:
                require(fetched_files() == before, "MCP file fetched before approval")
            call("POST", route + "/permission/" + pending["id"] + "/reply", reply, status=204)
        call("POST", f"/api/experimental/session/{session}/wait", status=204)
        require(call("GET", route + "/permission") == [], f"Permission stayed pending for {label}")
        history = call("GET", route + "/message")
        outcome = "interrupted" if expected == "aborted" else "succeeded"
        require([row["outcome"] for row in history if row["type"] == "idle"] == [outcome], f"Wrong outcome for {label}")
        if arguments is None:
            require(observed["skills"] is None, "Globally denied skill listing was advertised")
            checks[label] = observed
            return
        (assistant, result), = [(row, part["state"]) for row in history if row["type"] == "assistant"
                                for part in row["content"] if part.get("id") == CALL]
        require(result["status"] == ("completed" if expected == "completed" else "error")
                and result.get("error", {}).get("type", "completed") == expected, f"Wrong result for {label}: {result!r}")
        if pending:
            require(pending["source"] == {"type": "tool", "id": CALL, "messageID": assistant["id"]}, "Wrong skill permission source")
            observed["permission"] = {key: pending[key] for key in ("action", "resources", "save")}
            if action == "skill" and resource == REMOTE:
                require(pending["resources"] == [REMOTE, REMOTE_VERSION] and pending["save"] == [REMOTE_VERSION],
                        "Remote skill approval must save the advertised version")
            if action == "read":
                require(pending["resources"] == [REMOTE_FILE] and pending["save"] == ["*"],
                        "Read approval must receive the canonical skill address")
        if before is not None and permission == "deny":
            require(fetched_files() == before, "Denied MCP file was fetched")
        if label == "large":
            metadata = result["metadata"]
            spill = Path(metadata["outputPath"])
            require(metadata["truncated"] and spill.resolve().is_relative_to(state.resolve())
                    and LONG_BODY.rstrip() in spill.read_text(), "Truncated skill did not save full output")
            metadata["outputPath"] = "<spill>"
        wire = [message_text(message) for request in requests[start:] for message in request["messages"]
                if message.get("tool_call_id") == CALL]
        require(bool(wire) == (outcome == "succeeded"), f"Wrong model continuation for {label}")
        if label == "remote-follow":
            follow, = [part["state"] for row in history if row["type"] == "assistant"
                       for part in row["content"] if part.get("id") == FOLLOW_CALL]
            require(follow["status"] == "completed" and follow["input"] == {"path": REMOTE_FILE},
                    f"Model could not follow the advertised resource: {follow!r}")
            read_wire = [message_text(message) for request in requests[start:] for message in request["messages"]
                         if message.get("tool_call_id") == FOLLOW_CALL]
            require(any("Deployment notes" in output for output in read_wire), "Model did not receive the remote notes")
            observed["resource_read"] = {"tool": follow, "wire": read_wire}
        if label != "visible":
            observed.pop("skills", None)
        comparison = json.dumps({**observed, "tool": result, "wire": wire}, ensure_ascii=False)
        if label == "large":
            comparison = comparison.replace(str(spill), "<spill>")
        checks[label] = json.loads(comparison.replace(str(workspace), "<workspace>"))

    with provider(*(Event() for _ in range(4)), chat_override=script) as (config, requests, _):
        config.update(mcp)
        config["policies"] = [{"action": "skill.use", "resource": "denied", "effect": "deny"}]
        settings.write_text(json.dumps(config))
        with server(daemon, state, workspace, env) as (port, _, _):
            turn("plain", {"id": "plain"})
            turn("large", {"id": "large"})
            until(lambda: any(skill["id"] == REMOTE for skill in call("GET", "/api/skill?" + scope)),
                  f"{daemon.source} connects to MCP skills")
            turn("remote-ask", {"id": REMOTE_ADDRESS}, permission="ask", resource=REMOTE, reply={"decision": "once"})
            turn("read-skill-denied", {"path": REMOTE_FILE}, "permission.rejected", permission="deny", resource=REMOTE)
            turn("read-path-denied", {"path": REMOTE_FILE + "/"}, "permission.rejected",
                 permission="deny", action="read", resource=REMOTE_FILE)
            behavior.write_text('{"notes.txt":"digest"}')
            turn("read-digest", {"path": REMOTE_FILE}, "tool.execution")
            behavior.write_text("{}")
            turn("read-skill-ask", {"path": REMOTE_FILE}, permission="ask", resource=REMOTE, reply={"decision": "once"})
            turn("read-path-ask", {"path": REMOTE_FILE}, permission="ask", action="read",
                 resource=REMOTE_FILE, reply={"decision": "once"})
            turn("read-directory", {"path": "skill://" + REMOTE + "/", "offset": 2, "limit": 1})
            turn("read-missing", {"path": "skill://" + REMOTE + "/missing.txt"}, "tool.execution")
            turn("read-binary", {"path": "skill://" + REMOTE + "/sample.bin"}, "unknown")
            turn("remote-follow", {"id": REMOTE})
            turn("remote-explicit", {"id": "team:skill://billing/disputes/SKILL.md"})
            turn("remote-missing", {"id": "team:skill://fixture/absent/SKILL.md"}, "unknown")
            turn("visible", {"id": "visible"})
            listing = checks["visible"]["skills"]
            require(listing and {"visible", REMOTE} <= set(re.findall(r"<id>(.*?)</id>", listing))
                    and not any(f"<id>{name}</id>" in listing for name in ("denied", "manual", "plain")),
                    f"Wrong skill listing: {listing!r}")
            turn("manual", {"id": "manual"})
            turn("policy-denied", {"id": "denied"}, "tool.execution")
            turn("permission-denied", {"id": "visible"}, "permission.rejected", permission="deny")
            turn("invalid", {"id": 7}, "tool.execution")
            turn("ask", {"id": "visible"}, permission="ask", reply={"decision": "once"})
            turn("decline", {"id": "visible"}, "aborted", permission="ask", reply={"decision": "reject"})
            turn("decline-feedback", {"id": "visible"}, "permission.rejected", permission="ask",
                 reply={"decision": "reject", "message": FEEDBACK})
            turn("global-deny", None, permission="deny", resource="*")
        config["experimental"]["full_codemode"] = True
        settings.write_text(json.dumps(config))
        with server(daemon, state, workspace, env) as (port, _, _):
            turn("full", {"id": "visible"})
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 model skill tool", __doc__)
