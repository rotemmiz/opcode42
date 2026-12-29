#!/usr/bin/env python3
"""Pair the released client MCP SDK, browser tickets, and session tool calls."""

import json
import os
from pathlib import Path
import subprocess
import sys
from threading import Event

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, initialize_repository, pair_checks, server
from v2_instruction_fixture import provider
from v2_mcp_fixture import CALL, INPUT, TOOL
from v2_session_reads_fixture import BASIC


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace = state / "client MCP λ"
    initialize_repository(workspace, env)
    plain = state / "plain MCP"
    initialize_repository(plain, env)
    plugin_host = Path(os.environ["OPCODE42_V2_PLUGIN_PROBE"])
    sdk = plugin_host / "node_modules/@opencode/client"
    env["OPCODE42_V2_PLUGIN_HOST"] = str(plugin_host / "worker.ts")
    assert json.loads((sdk / "package.json").read_text())["version"] == "2.4.5"

    def script(text, request):
        last = request["messages"][-1]
        if last["role"] == "tool":
            return {"content": last["content"]}, "stop"
        tools = {tool["function"]["name"]: tool["function"] for tool in request.get("tools", [])}
        if text in ("code", "plain"):
            assert "execute" in tools and TOOL not in tools, sorted(tools)
            properties = tools["execute"]["parameters"]["properties"]
            assert set(properties) == ({"code", "background", "timeout"} if text == "code" else {"code"}), properties
            call = {"name": "execute", "arguments": json.dumps({"code": "return await tools.fixture.echo(" + json.dumps(INPUT) + ")"})}
            return {"tool_calls": [{"index": 0, "id": CALL, "type": "function", "function": call}]}, "tool_calls"
        offered = tools.get(TOOL)
        if not offered:
            return {"content": "Tool absent."}, "stop"
        if text == "stack" and not offered.get("description", "").startswith("Refreshed"):
            return {"content": "Tool refresh pending."}, "stop"
        return {"tool_calls": [{"index": 0, "id": CALL, "type": "function",
                                "function": {"name": TOOL, "arguments": json.dumps(INPUT)}}]}, "tool_calls"

    with provider(Event(), Event(), Event(), Event(), chat_override=script) as (config, requests, _):
        config["experimental"] = {"full_codemode": True}
        (workspace / "opencode.json").write_text(json.dumps(config))
        (plain / "opencode.json").write_text(json.dumps({**config, "experimental": {"full_codemode": False}}))
        try:
            with server(daemon, state, workspace, env) as (port, _, _):
                result = subprocess.run(
                    ["bun", str(Path(__file__).with_suffix(".mjs")), str(sdk / "dist/mcp.js")],
                    input=json.dumps({"base": f"http://{HOST}:{port}", "directory": str(workspace),
                                      "plainDirectory": str(plain), "authorization": BASIC}),
                    text=True, stdout=subprocess.PIPE, check=True, timeout=45,
                )
        except (subprocess.SubprocessError, ValueError):
            names = sorted({tool["function"]["name"] for request in requests for tool in request.get("tools", [])})
            print(f"{daemon.source} offered model tools: {names}", file=sys.stderr)
            print((state / "server.log").read_text()[-8000:], file=sys.stderr)
            raise
    return {**daemon.evidence(), "checks": json.loads(result.stdout)}


if __name__ == "__main__":
    pair_checks(exercise, "V2 client MCP", __doc__)
