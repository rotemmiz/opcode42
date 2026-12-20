#!/usr/bin/env python3
"""Compare Effect RPC codecs, events and HTTP cancellation with OpenCode 2.4.5."""

from contextlib import ExitStack, closing
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import shutil
import socket
import sys
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import probe
from capture_v2_persistent_restart import until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, PASSWORD, USER, credential, pair_checks, prepare, server
from v2_event_bootstrap_fixture import Stream

ID = "opcode42-effect-rpc-fixture"
BASE = "/api/rpc/" + ID + "/"
ATTACHED = f"rpc.{ID}.attached"
DETACHED = f"rpc.{ID}.detached"
FIXTURE = Path(__file__).resolve().parent / "fixtures" / "plugin-effect-rpc"


def exercise(daemon, state):
    env = isolated_environment(state)
    host = Path(os.environ["OPCODE42_V2_PLUGIN_PROBE"]).resolve()
    env["OPCODE42_V2_PLUGIN_HOST"] = str(host / "worker.ts")
    env["OPENCODE_CONFIG_CONTENT"] = json.dumps({
        "permissions": [
            {"action": "fixture.hooked", "resource": "configured", "effect": "deny"},
            {"action": "fixture.hooked", "resource": "confirm", "effect": "allow"},
            {"action": "fixture.hooked", "resource": "hook-deny", "effect": "ask"},
            {"action": "fixture.hooked", "resource": "saved", "effect": "ask"},
        ],
        "policies": [
            {"action": "tool.use", "resource": "fixture.hooked:managed", "effect": "deny"},
            {"action": "experimental.tool.auto", "resource": "fixture.hooked:confirm", "effect": "deny"},
        ],
    })
    workspace, destination, _, _, unrelated, *_ = prepare(state, env)
    plugin = state / "effect-plugin"
    shutil.copytree(FIXTURE, plugin)
    (plugin / "node_modules").symlink_to(host / "node_modules", target_is_directory=True)
    for directory in (workspace, destination, unrelated):
        (directory / "opencode.json").write_text(json.dumps({"plugins": [{"package": str(plugin)}]}))
    workspace = str(workspace.resolve())
    destination = str(destination.resolve())
    unrelated = str(unrelated.resolve())
    scope = "?" + urlencode({"location[directory]": workspace})
    checks = {}

    def check(label, actual, expected):
        if actual != expected:
            raise ValueError(f"{daemon.source} {label}: expected {expected!r}, got {actual!r}")
        checks[label] = actual

    with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as opens:
        def call(method, path, body=None, *, directory=workspace):
            query = "?" + urlencode({"location[directory]": directory})
            return probe(port, method, path + query, USER, body, password=PASSWORD)

        def rpc(name, body=None, *, directory=workspace):
            return call("POST", BASE + name, {} if body is None else body, directory=directory)

        def active(directory=workspace):
            call("GET", "/api/command", directory=directory)
            rows = call("GET", "/api/plugin", directory=directory)["body"]["data"]
            for row in rows:
                if row.get("id") == ID or row["source"].get("path") == str(plugin):
                    if row["state"]["status"] == "failed":
                        raise ValueError(f"{daemon.source}: activation failed: {row!r}")
                    return row if row["state"]["status"] == "active" else None
            return None

        plugin_row = until(active, "Effect plugin activation")
        check("current plugin exposes Effect RPC", plugin_row["features"], {"server": True, "rpc": True})
        check("Effect location carries the native project context",
              rpc("locationInfo")["body"]["output"] == call("GET", "/api/location")["body"], True)
        check("Effect output encoding", rpc("echo", {"input": "41"})["body"], {"output": "42"})
        check("Effect void success has no output field", rpc("empty")["body"], {})
        failure = rpc("failure")
        check("declared failure status and payload", [failure["status"], failure["body"]],
              [400, {"_tag": "RpcError", "type": "unavailable", "message": "Fixture is unavailable",
                     "data": {"label": "declared error"}}])
        invalid = rpc("echo", {"input": 41})
        check("Effect input codec rejects encoded type mismatch", [invalid["status"], invalid["body"]["type"]],
              [400, "rpc.invalid_input"])
        output = rpc("invalidOutput")
        check("Effect output codec rejects handler mismatch", [output["status"], output["body"]["type"]],
              [500, "rpc.invalid_output"])

        def skill_catalog():
            return [entry["description"] for entry in call("GET", "/api/skill")["body"]["data"]
                    if entry["id"] == "effect-fixture"]

        check("Effect skill registers through the existing catalog", until(skill_catalog, "Effect skill publication"),
              ["Effect skill revision 1"])
        check("Effect skill reload completes", rpc("reloadSkill")["status"], 200)
        check("Effect skill reload republishes its transform", skill_catalog(), ["Effect skill revision 2"])
        check("Effect skill dispose completes", rpc("disposeSkill")["status"], 200)
        check("disposed Effect skill disappears from the catalog", skill_catalog(), [])

        def build_agent():
            result = call("GET", "/api/agent/build")
            if result["status"] != 200:
                return None
            return result["body"]["data"]

        row = until(build_agent, "Effect agent transform")
        check("Effect agent transform updates the agent catalog", row["description"], "Effect agent revision 1")
        check("Effect agent editor can remove a catalog entry", call("GET", "/api/agent/plan")["status"], 404)
        grant_session = "ses_effect_agent_fixture"
        created = call("POST", "/api/session",
                       {"id": grant_session, "title": "Effect agent permissions", "location": {"directory": workspace}})
        check("created session for Effect agent permissions", created["status"], 200)

        def permission(resource):
            reply = call("POST", f"/api/session/{grant_session}/permission",
                         {"action": "read", "resources": [resource], "agent": "build"})
            if reply["status"] != 200:
                raise ValueError(f"{daemon.source}: effect agent permission request failed: {reply!r}")
            return reply["body"]["data"]["effect"]

        check("transformed deny reaches the native permission evaluator", permission("fixture-agent-blocked"), "deny")
        check("unrelated permission retains its base effect", permission("fixture-agent-normal"), "allow")
        check("Effect agent reload completes", rpc("reloadAgent")["status"], 200)
        check("Effect agent reload republishes its transform", build_agent()["description"], "Effect agent revision 2")
        check("Effect agent dispose completes", rpc("disposeAgent")["status"], 200)
        check("disposed agent transform restores its catalog entry", call("GET", "/api/agent/plan")["status"], 200)
        check("disposed agent deny leaves the permission evaluator", permission("fixture-agent-blocked"), "allow")

        hook_path = "/api/session/" + grant_session

        def hooked(resource, **fields):
            reply = call("POST", hook_path + "/permission", {
                "action": "fixture.hooked", "resources": [resource], **fields,
            })
            if reply["status"] != 200:
                raise ValueError(f"{daemon.source} permission hook request failed: {reply!r}")
            return reply["body"]["data"]

        def reply_to(request, decision):
            return call("POST", hook_path + "/permission/" + request["id"] + "/reply",
                        {"decision": decision})["status"]

        def hook_pending():
            return call("GET", hook_path + "/permission")["body"]["data"]

        for resource in ("configured", "managed"):
            check(f"{resource} deny short-circuits the Effect hook", hooked(resource)["effect"], "deny")
        check("pre-hook denies never call the worker", rpc("permissionHookEvents")["body"], {"output": []})
        check("Effect hook can read and update its session before returning a deny", hooked("hook-deny")["effect"], "deny")
        check("session update from the hook persisted", call("GET", hook_path)["body"]["data"]["title"],
              "Evaluated by the permission hook")
        confirm = hooked("confirm")
        check("Effect hook cannot remove managed approval", [confirm["effect"], hook_pending()[0]["metadata"]],
              ["ask", {"required": True}])
        check("managed approval can still be answered", reply_to(confirm, "once"), 204)
        first = hooked("saved", save=["saved"])
        second = hooked("saved", metadata={"keep": True})
        check("two matching hook requests await approval", [first["effect"], second["effect"]], ["ask", "ask"])
        check("always reply saves the first approval", reply_to(first, "always"), 204)
        check("always re-evaluates the remaining request without bypassing its hook", [row["id"] == second["id"] for row in hook_pending()], [True])
        check("hook sees the saved rule before applying its own effect", rpc("permissionHookEvents")["body"], {
            "output": [["hook-deny", "ask"], ["confirm", "allow"], ["saved", "ask"], ["saved", "ask"], ["saved", "allow"]],
        })
        check("remaining request can be rejected", reply_to(second, "reject"), 204)
        check("Effect permission hook disposal completes", rpc("disposePermissionHook")["status"], 200)
        after_dispose = hooked("hook-deny")
        check("disposed permission hook leaves the base decision", after_dispose["effect"], "ask")
        check("base request remains answerable after disposal", reply_to(after_dispose, "reject"), 204)

        stream = Stream(opens, port, "RPC events", query=urlencode({"types": [ATTACHED, DETACHED]}, doseq=True))
        headers = {"Authorization": f"Basic {credential()}", "Content-Type": "application/json"}
        marker = {"label": "desktop attachment"}
        with closing(HTTPConnection(HOST, port, timeout=3)) as client:
            client.request("POST", BASE + "attach" + scope, json.dumps({"input": marker}), headers=headers)
            deadline = time.monotonic() + 3
            started = stream.frame(deadline)
            check("live RPC emits the attached control event",
                  [started["type"], started["data"], started["location"] == {"directory": workspace}],
                  [ATTACHED, marker, True])
            client.sock.shutdown(socket.SHUT_RDWR)
        stopped = stream.frame(time.monotonic() + 3)
        check("HTTP cancellation interrupts the RPC and finalizes it",
              [stopped["type"], stopped["data"], stopped["location"]["directory"] == workspace], [DETACHED, marker, True])
        check("plugin still serves after cancellation", rpc("echo", {"input": "16"})["body"], {"output": "17"})

        with closing(HTTPConnection(HOST, port, timeout=5)) as client:
            client.request("POST", BASE + "attach" + scope, json.dumps({"input": marker}), headers=headers)
            live = stream.frame(time.monotonic() + 3)
            check("second long-lived call started", live["type"], ATTACHED)
            evicted = call("DELETE", "/api/debug/location")
            check("location eviction can proceed with a long-lived call", evicted["status"], 204)
            reply = client.getresponse()
            check("location eviction ends the live call", [reply.status, json.loads(reply.read())["type"]],
                  [400, "rpc.unavailable"])
        check("eviction finalizes the RPC", stream.frame(time.monotonic() + 3)["type"], DETACHED)

        until(active, "Effect plugin reactivation")
        permission_path = "/api/session/ses_effect_permission_fixture"
        created_permissions = call("POST", "/api/session", {
            "id": "ses_effect_permission_fixture", "title": "Effect permission fixture",
            "location": {"directory": workspace},
            "permissions": [{"action": "fixture.permission", "resource": resource, "effect": resource}
                            for resource in ("allow", "deny", "ask")],
        })
        check("permission assertion session exists", created_permissions["status"], 200)

        def assertion(resource, session_id="ses_effect_permission_fixture"):
            return {"input": {"sessionID": session_id, "resource": resource}}

        def pending():
            return call("GET", permission_path + "/permission")["body"]["data"]

        for resource, message in (("allow", "allowed"), ("deny", "Permission denied: fixture.permission")):
            check(f"Effect permission assertion {resource}", rpc("assertPermission", assertion(resource))["body"],
                  {"output": message})
        check("Effect permission assertion reports missing session",
              rpc("assertPermission", assertion("allow", "ses_effect_unknown"))["body"],
              {"output": "Session not found: ses_effect_unknown"})

        def send_assertion(client):
            client.request("POST", BASE + "assertPermission" + scope,
                           json.dumps(assertion("ask")), headers=headers)

        def start_assertion(client):
            send_assertion(client)
            return until(lambda: next(iter(pending()), None), "Effect permission ask")

        for label, decision, feedback, outcome in (
            ("approval", "once", None, "allowed"),
            ("feedback", "reject", "Use the approved resource", "Use the approved resource"),
            ("plain rejection", "reject", None, "declined"),
        ):
            with closing(HTTPConnection(HOST, port, timeout=5)) as client:
                request = start_assertion(client)
                check(f"Effect ask uses native {label} request",
                      [request["action"], request["resources"], request["source"]["id"]],
                      ["fixture.permission", ["ask"], "call_effect_permission"])
                check(f"native {label} settles the Effect ask",
                      call("POST", permission_path + "/permission/" + request["id"] + "/reply",
                           {"decision": decision, **({"message": feedback} if feedback else {})})["status"], 204)
                response = client.getresponse()
                check(f"Effect assertion receives {label}", [response.status, json.loads(response.read())],
                      [200, {"output": outcome}])

        with ExitStack() as waiting:
            clients = [waiting.enter_context(closing(HTTPConnection(HOST, port, timeout=5))) for _ in range(4)]
            for client in clients:
                send_assertion(client)
            until(lambda: len(pending()) == len(clients), "concurrent Effect permission asks")
            check("another Effect RPC can run while four approvals are pending", rpc("echo", {"input": "2"})["body"],
                  {"output": "3"})
            for client in clients:
                client.sock.shutdown(socket.SHUT_RDWR)
        check("disconnect withdraws the Effect permission request",
              until(lambda: pending() == [], "Effect permission cancellation"), True)

        session_path = "/api/session/ses_effect_grant_fixture"
        rule = {"action": "shell", "resource": "*", "effect": "deny"}
        created = call("POST", "/api/session", {"id": "ses_effect_grant_fixture", "title": "Effect session",
                       "location": {"directory": workspace}, "permissions": [rule]})
        check("created session for grant", created["status"], 200)
        session_input = {"input": {"sessionID": "ses_effect_grant_fixture"}}
        grant = rpc("grant", session_input)
        check("plugin stores grant and updates native session permissions", [grant["status"], grant["body"]], [200, {}])
        check("grant durable state",
              rpc("grantStatus", session_input)["body"], {"output": {"browserAllowed": True, "grantTracked": True}})
        moved = call("POST", session_path + "/move", {"directory": destination})
        check("moved session out of plugin location", moved["status"], 204)
        retry = rpc("grant", session_input)
        check("plugin rejects a grant in a sibling location",
              [retry["status"], retry["body"]["type"]], [400, "unavailable"])

    with server(daemon, state, workspace, env) as (port, _, _):
        until(active, "restarted Effect plugin activation")
        check("restart retains grant ownership and permissions",
              rpc("grantStatus", session_input)["body"], {"output": {"browserAllowed": True, "grantTracked": True}})
        revoked = rpc("revoke", session_input)
        check("original grant owner can revoke permissions after the move", [revoked["status"], revoked["body"]], [200, {}])
        check("revoke removes grant record and overlay",
              rpc("grantStatus", session_input)["body"], {"output": {"browserAllowed": False, "grantTracked": False}})
        observed = call("GET", session_path)["body"]["data"]
        check("user permission and new session location survive revoke",
              [observed["permissions"], observed["location"]["directory"] == destination], [[rule], True])

        for directory in (destination, unrelated):
            until(lambda: active(directory), "sibling Effect plugin activation")

        linked = rpc("locationInfo", directory=destination)["body"]["output"]
        check("Effect linked worktree keeps its checkout and canonical project paths",
              [linked["directory"] == destination, linked["project"]["directory"] == destination,
               linked["project"]["canonical"] == workspace,
               linked == call("GET", "/api/location", directory=destination)["body"]], [True, True, True, True])

        def create(directory, name):
            session_id = "ses_effect_event_" + name
            created = call("POST", "/api/session", {"id": session_id, "title": "Effect lifecycle fixture",
                           "location": {"directory": directory}}, directory=directory)
            if created["status"] != 200:
                raise ValueError(f"{daemon.source}: could not create lifecycle fixture session {created!r}")
            return session_id

        crossing = create(workspace, "crossing")
        source_marker = create(workspace, "source")
        unrelated_marker = create(unrelated, "unrelated")
        new_owner = call("POST", f"/api/session/{crossing}/move", {"directory": destination})
        check("second session moves for subscriber routing", new_owner["status"], 204)
        for directory, session_id in ((destination, crossing), (workspace, source_marker), (unrelated, unrelated_marker)):
            deleted = call("DELETE", f"/api/session/{session_id}", directory=directory)
            if deleted["status"] != 204:
                raise ValueError(f"{daemon.source}: could not delete lifecycle fixture session {deleted!r}")

        def observe(directory, marker):
            def received():
                reply = rpc("sessionEvents", directory=directory)
                if reply["status"] != 200 or "output" not in reply["body"]:
                    raise ValueError(f"{daemon.source} session event read for {directory}: {reply!r}")
                rows = reply["body"]["output"]
                return rows if any(row["type"] == "session.deleted" and row["sessionID"] == marker for row in rows) else None

            rows = until(received, "session delete marker")
            return [{**row, **({"to": "<destination>"} if row.get("to") == destination else {})} for row in rows]

        lifecycle = [
            {"type": "session.moved", "sessionID": crossing, "to": "<destination>"},
            *({"type": "session.deleted", "sessionID": session_id}
              for session_id in (crossing, source_marker, unrelated_marker)),
        ]
        for label, directory in (("old owner", workspace), ("new owner", destination), ("unrelated", unrelated)):
            check(f"{label} plugin gets the daemon's lifecycle events", observe(directory, unrelated_marker), lifecycle)

        check("evict source while sibling plugins are active",
              call("DELETE", "/api/debug/location")["status"], 204)
        for label, directory in (("new owner", destination), ("unrelated", unrelated)):
            check(f"{label} plugin keeps its event history after source eviction",
                  observe(directory, unrelated_marker), lifecycle)

    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 Effect RPC", __doc__)
