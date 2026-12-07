#!/usr/bin/env python3
"""Serve one deterministic echo tool over legacy MCP stdio."""

import argparse
import json
import os
from pathlib import Path
import sys


def serve(marker, events):
    def record(method, request_id, **details):
        event = {
            "method": method,
            "id": request_id,
            "pid": os.getpid(),
            "ppid": os.getppid(),
            "cwd": os.getcwd(),
            **details,
        }
        print(json.dumps(event), file=events, flush=True)

    for line in sys.stdin:
        if not line.strip():
            continue
        request = json.loads(line)
        if "id" not in request:
            continue
        request_id = request["id"]
        method = request.get("method")
        params = request.get("params", {})
        response = {"jsonrpc": "2.0", "id": request_id}

        if method == "initialize":
            record(method, request_id, params=params)
            response["result"] = {
                "protocolVersion": "2025-11-25",
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "full-install-echo", "version": "1.0.0"},
            }
        elif method == "ping":
            response["result"] = {}
        elif method == "tools/list":
            response["result"] = {"tools": [{
                "name": "echo",
                "description": "Return the location's fixture marker and supplied text.",
                "inputSchema": {
                    "type": "object",
                    "properties": {"text": {"type": "string"}},
                    "required": ["text"],
                    "additionalProperties": False,
                },
                "annotations": {"readOnlyHint": True},
            }]}
        elif method == "tools/call":
            name = params.get("name")
            arguments = params.get("arguments")
            record(method, request_id, name=name, arguments=arguments)
            if (
                name == "echo"
                and isinstance(arguments, dict)
                and arguments.keys() == {"text"}
                and isinstance(arguments["text"], str)
            ):
                response["result"] = {
                    "content": [{"type": "text", "text": f"{marker}:{arguments['text']}"}],
                }
            else:
                response["error"] = {"code": -32602, "message": "Expected echo with string text"}
        else:
            response["error"] = {"code": -32601, "message": "Method not found"}

        print(json.dumps(response), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("marker", help="location-specific text returned only by this fixture")
    parser.add_argument("events", type=Path, help="JSONL event log path")
    args = parser.parse_args()
    with args.events.open("a", encoding="utf-8") as events:
        serve(args.marker, events)


if __name__ == "__main__":
    main()
