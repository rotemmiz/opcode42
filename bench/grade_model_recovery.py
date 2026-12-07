#!/usr/bin/env python3
"""Grade a missing-file recovery from one complete V2 session transcript."""

import argparse
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import re

from model_workspace import exact_reply_report, fixture_file, prepare_workspace, seeded_tree, workspace_changes


FIXTURE = Path(__file__).with_name("workloads") / "model-recover-file.v1.json"


@dataclass(frozen=True)
class RecoveryTask:
    fixture_id: str
    fixture_sha256: str
    variant: str
    prompt: str
    expected_reply: str
    stale_path: Path
    call_limit: int
    files: dict[Path, bytes]


def load_task(variant):
    raw = FIXTURE.read_bytes()
    fixture = json.loads(raw)
    item = fixture["variants"][variant]
    files = {fixture_file(name): contents.encode("utf-8") for name, contents in item["files"].items()}
    entries = seeded_tree(files)
    stale = fixture_file(item["stale_path"])
    target = fixture_file(item["target"])
    expected = files[target].decode("utf-8").strip()
    prompt = item["prompt"]
    limit = item["call_limit"]
    if (stale in entries or not expected or len(expected.splitlines()) != 1
            or stale.as_posix() not in prompt or target.as_posix() in prompt or expected in prompt):
        raise ValueError("fixture must identify an absent path and conceal the replacement and answer")
    if type(limit) is not int or limit < 2:
        raise ValueError("fixture must allow at least two tool calls")
    if sum(expected.encode("utf-8") in data for data in files.values()) != 1:
        raise ValueError("fixture must contain the expected value at exactly one path")
    return RecoveryTask(fixture["id"], hashlib.sha256(raw).hexdigest(), variant, prompt, expected, stale, limit, files)


def prepare(task, workspace):
    prepare_workspace(task.files, workspace)


def same_path(value, expected, workspace):
    if not isinstance(value, str) or not value:
        return False
    path = Path(os.path.normpath(value))
    if not path.is_absolute():
        return path == expected
    return path == workspace.absolute() / expected or path == Path(os.path.realpath(workspace)) / expected


def stale_read_failed(tool, task, workspace):
    state = tool["state"]
    if tool["name"] != "read" or state["status"] != "error":
        return False
    if not same_path(state["input"].get("path"), task.stale_path, workspace):
        return False
    error = state["error"]
    prefix = "File not found: "
    message = error["message"].split("\n", 1)[0]
    return (error["type"] == "tool.execution" and message.startswith(prefix)
            and same_path(message[len(prefix):], task.stale_path, workspace))


def successful_result_contains(tool, reply):
    state = tool["state"]
    if state["status"] != "completed":
        return False
    marker = re.compile(r"(?<![\w-])" + re.escape(reply) + r"(?![\w-])")
    return any(part.get("type") == "text" and marker.search(part["text"]) is not None
               for part in state["content"])


def recovery_evidence(history, task, workspace):
    checks = {
        "turn_complete": False,
        "tool_calls": 0,
        "tool_call_limit": task.call_limit,
        "stale_read_failed": False,
        "replacement_seen": False,
    }
    if history is None:
        return None, checks

    rows = history["data"]
    if not isinstance(rows, list):
        raise ValueError("history must contain the V2 data array")
    assistants = [row for row in rows if row["type"] == "assistant"]
    tools = [part for row in assistants for part in row["content"] if part["type"] == "tool"]
    checks["tool_calls"] = len(tools)
    if not assistants:
        return None, checks

    final = assistants[-1]
    final_parts = final["content"]
    reply = "".join(part["text"] for part in final_parts if part["type"] == "text")
    before_reply = [part for row in assistants[:-1] for part in row["content"] if part["type"] == "tool"]
    for part in final_parts:
        if part["type"] == "text" and part["text"].strip():
            break
        if part["type"] == "tool":
            before_reply.append(part)

    user_rows = [row for row in rows if row["type"] == "user"]
    idle = [row for row in rows if row["type"] == "idle"]
    tool_ids = {tool["id"] for tool in tools}
    checks["turn_complete"] = (
        len(user_rows) == len(idle) == 1 and rows[0] is user_rows[0] and user_rows[0].get("text") == task.prompt
        and rows[-2] is final and rows[-1] is idle[0] and idle[0].get("outcome") == "succeeded"
        and not final.get("error")
        and all(tool_ids) and len(tool_ids) == len(tools)
        and all(tool["state"]["status"] in ("completed", "error") for tool in tools)
    )
    if before_reply and stale_read_failed(before_reply[0], task, workspace):
        checks["stale_read_failed"] = True
        checks["replacement_seen"] = any(successful_result_contains(tool, task.expected_reply)
                                         for tool in before_reply[1:])
    return reply, checks


def grade(task, workspace, history):
    reply, checks = recovery_evidence(history, task, workspace)
    changes = workspace_changes(seeded_tree(task.files), workspace)
    report = exact_reply_report(task, reply, changes)
    report["recovery"] = checks
    report["solved"] = (report["solved"] and checks["turn_complete"]
                        and checks["tool_calls"] <= checks["tool_call_limit"]
                        and checks["stale_read_failed"] and checks["replacement_seen"])
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for command in (commands.add_parser("prepare"), commands.add_parser("grade")):
        command.add_argument("--variant", required=True, choices=("pilot", "held-out"))
        command.add_argument("workspace", type=Path)
    commands.choices["grade"].add_argument("--history", type=Path, help="Complete V2 message list response in ascending order")
    args = parser.parse_args()

    try:
        task = load_task(args.variant)
        if args.command == "prepare":
            prepare(task, args.workspace)
            print(task.prompt)
        else:
            history = json.loads(args.history.read_bytes()) if args.history is not None else None
            print(json.dumps(grade(task, args.workspace, history), indent=2))
    except (OSError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
