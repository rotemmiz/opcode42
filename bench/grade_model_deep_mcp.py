#!/usr/bin/env python3
"""Grade the deep-conversation MCP workload from history and wire evidence."""

import argparse
from dataclasses import dataclass
import hashlib
import json
from pathlib import Path

from model_v2_history import observe_turn, read_rows, same_path, text_content
from model_workspace import exact_reply_report, prepare_workspace, seeded_tree, workspace_changes


FIXTURE = Path(__file__).with_name("workloads") / "model-deep-mcp.v1.json"
TOOL_NAME = "fixture_echo"


@dataclass(frozen=True)
class DeepMCPTask:
    fixture_id: str
    fixture_sha256: str
    variant: str
    prompt: str
    expected_reply: str
    marker: str
    history: list[dict]
    arguments: dict[str, str]


def load_task(variant):
    raw = FIXTURE.read_bytes()
    fixture = json.loads(raw)
    item = fixture["variants"][variant]
    history = item["history"]
    tool = item["tool"]
    arguments = tool["arguments"]
    prompt, expected_reply = item["prompt"], item["expected_reply"]
    if (len(history) < 12 or len(history) % 2 or history[0]["role"] != "user"
            or any(row["role"] != ("assistant" if index % 2 else "user") or not row["text"]
                   for index, row in enumerate(history))):
        raise ValueError("fixture must seed at least six complete alternating conversation pairs")
    if tool["name"] != TOOL_NAME or arguments.keys() != {"text"} or not arguments["text"] or not tool["marker"]:
        raise ValueError("fixture must specify one valid echo invocation")
    if (not prompt or expected_reply != f"{tool['marker']}:{arguments['text']}"
            or tool["marker"] in prompt or arguments["text"] in prompt
            or arguments["text"] not in history[0]["text"]
            or any(tool["marker"] in row["text"] for row in history)):
        raise ValueError("fixture must conceal the echo result and seed its argument in the first prompt")
    return DeepMCPTask(fixture["id"], hashlib.sha256(raw).hexdigest(), variant, prompt,
                       expected_reply, tool["marker"], history, arguments)


def prepare(task, workspace):
    prepare_workspace({}, workspace)


def matching_seed(rows, expected):
    if len(rows) != len(expected):
        return False
    for row, seed in zip(rows, expected):
        if row["type"] != seed["role"]:
            return False
        if row["type"] == "user":
            text = row.get("text")
        else:
            parts = row["content"]
            if any(part["type"] != "text" for part in parts):
                return False
            text = text_content(parts)
        if text != seed["text"]:
            return False
    return True


def mcp_call_matches(events, task, workspace):
    if [event.get("method") for event in events] != ["initialize", "tools/call"]:
        return False
    init, call = events
    cwd = init.get("cwd")
    pid, parent = init.get("pid"), init.get("ppid")
    return (type(pid) is int and pid > 0 and call.get("pid") == pid
            and type(parent) is int and parent > 0 and call.get("ppid") == parent
            and isinstance(cwd, str) and Path(cwd).is_absolute() and call.get("cwd") == cwd
            and same_path(cwd, Path("."), workspace)
            and call.get("name") == "echo" and call.get("arguments") == task.arguments)


def provider_text(message):
    content = message.get("content")
    if isinstance(content, list):
        if any(part.get("type") != "text" for part in content):
            return None
        return text_content(content)
    return content


def matching_continuation(messages, call_id, task):
    if len(messages) != 2:
        return None
    assistant, result = messages
    calls = assistant.get("tool_calls") or []
    if assistant["role"] != "assistant" or len(calls) != 1 or result["role"] != "tool":
        return None
    call = calls[0]
    function = call.get("function", {})
    if (call.get("id") != call_id or result.get("tool_call_id") != call_id
            or function.get("name") != TOOL_NAME or provider_text(result) != task.expected_reply):
        return None
    try:
        arguments = json.loads(function.get("arguments", "null"))
    except (TypeError, ValueError):
        return None
    return result if arguments == task.arguments else None


def marker_disclosed(request, task, result):
    messages = request["messages"]
    if result is not None:
        content = result["content"]
        visible = [{**part, "text": ""} for part in content] if isinstance(content, list) else ""
        messages = [{**row, "content": visible} if row is result else row for row in messages]
    return task.marker in json.dumps({**request, "messages": messages}, ensure_ascii=False)


def provider_checks(requests, task, call_id):
    expected = task.history + [{"role": "user", "text": task.prompt}]
    initial = received = False
    for request in requests:
        messages = [row for row in request["messages"] if row["role"] != "system"]
        prefix = messages[:len(expected)]
        original = [{"role": row["role"], "text": provider_text(row)} for row in prefix]
        matches_seed = original == expected and not any(row.get("tool_calls") for row in prefix)
        continuation = messages[len(expected):]
        result = None
        if initial and call_id and matches_seed:
            result = matching_continuation(continuation, call_id, task)
        if marker_disclosed(request, task, result):
            return False, False
        if request.get("stream") is not True or not matches_seed:
            continue
        if not continuation:
            initial = initial or any(tool.get("function", {}).get("name") == TOOL_NAME
                                     for tool in request.get("tools", []))
        elif result is not None:
            received = True
    return initial, received


def grade(task, workspace, history, provider_requests, mcp_events):
    rows = read_rows(history)
    seed_length = len(task.history)
    seeded = matching_seed(rows[:seed_length], task.history)
    turn = observe_turn(rows[seed_length:], task.prompt)
    call_id = None
    if len(turn.tools) == len(turn.before_reply) == 1:
        call = turn.before_reply[0]
        state = call["state"]
        if (call["name"] == TOOL_NAME and state["status"] == "completed" and state["input"] == task.arguments
                and state["content"] == [{"type": "text", "text": task.expected_reply}]):
            call_id = call["id"]
    origin_seen, result_seen = provider_checks(provider_requests, task, call_id)
    checks = {
        "seed_matches": seeded,
        "turn_complete": turn.complete,
        "one_mcp_invocation": mcp_call_matches(mcp_events, task, workspace),
        "result_persisted_before_reply": bool(call_id),
        "provider_received_seed_and_prompt": origin_seen,
        "provider_received_tool_result": result_seen,
    }
    changes = workspace_changes(seeded_tree({}), workspace)
    for change in changes:
        change["path"] = change["path"].replace(task.expected_reply, "<tool-result>").replace(task.marker, "<marker>")
    report = exact_reply_report(task, turn.reply, changes)
    report["mcp"] = checks
    report["solved"] = report["solved"] and all(checks.values())
    return report


def read_jsonl(path):
    if path is None:
        return []
    with path.open(encoding="utf-8") as stream:
        records = [json.loads(line) for line in stream if line.strip()]
    if any(not isinstance(record, dict) for record in records):
        raise ValueError("Evidence must contain JSON objects, one per line")
    return records


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for command in (commands.add_parser("prepare"), commands.add_parser("grade")):
        command.add_argument("--variant", required=True, choices=("pilot", "held-out"))
        command.add_argument("workspace", type=Path)
    commands.choices["grade"].add_argument("--history", type=Path, help="Complete V2 message list response in ascending order")
    commands.choices["grade"].add_argument("--provider-requests", type=Path, help="OpenAI-compatible request JSONL")
    commands.choices["grade"].add_argument("--mcp-events", type=Path, help="Stdio echo fixture event JSONL")
    args = parser.parse_args()
    try:
        task = load_task(args.variant)
        if args.command == "prepare":
            prepare(task, args.workspace)
            print(task.prompt)
        else:
            history = json.loads(args.history.read_bytes()) if args.history is not None else None
            report = grade(task, args.workspace, history, read_jsonl(args.provider_requests), read_jsonl(args.mcp_events))
            print(json.dumps(report, indent=2))
    except (OSError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
