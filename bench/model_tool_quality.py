"""Measure tool argument validity from paired Chat Completions wire receipts."""

from __future__ import annotations

import argparse
from dataclasses import dataclass, field
from decimal import Decimal, DecimalException
import json
from pathlib import Path

from model_pair_outcome import read_json, read_provider_request_bodies
from model_provider_usage import completion_payload, parse_json, read_response_journal, sse_events
from model_tool_schema import check_arguments


@dataclass
class ToolCall:
    id: str | None = None
    name: str | None = None
    kind: str | None = None
    arguments: list[str] = field(default_factory=list)

    def add(self, tool):
        function = tool.get("function", {})
        if not isinstance(function, dict):
            raise ValueError("tool function must be an object")
        for attribute, value in (("id", tool.get("id")), ("name", function.get("name")), ("kind", tool.get("type"))):
            if value is None:
                continue
            if not isinstance(value, str) or not value or getattr(self, attribute) not in (None, value):
                raise ValueError("tool call metadata changed across fragments")
            setattr(self, attribute, value)
        if "arguments" in function:
            arguments = function["arguments"]
            if not isinstance(arguments, str):
                raise ValueError("tool argument fragment must be text")
            self.arguments.append(arguments)


@dataclass
class Choice:
    finish: str | None = None
    tools: dict[int, ToolCall] = field(default_factory=dict)


def index_of(value):
    if type(value) is not int or value < 0:
        raise ValueError("invalid choice or tool index")
    return value


def response_payloads(receipt, streamed):
    if not streamed:
        yield completion_payload(receipt.body, "chat.completion")
        return
    done = False
    for event in sse_events(receipt.body):
        if done:
            raise ValueError("data after terminal Chat Completions event")
        if event.strip() == b"[DONE]":
            done = True
        else:
            yield completion_payload(event, "chat.completion.chunk")
    if not done:
        raise ValueError("Chat Completions stream has no terminal event")


def extract_calls(receipt):
    """Return one complete choice, or raise when its tool calls cannot be resolved."""
    media = (receipt.content_type or "").partition(";")[0].strip().lower()
    if media not in ("text/event-stream", "application/json"):
        raise ValueError("unsupported Chat Completions response type")
    streamed = media == "text/event-stream"
    choices = {}
    for payload in response_payloads(receipt, streamed):
        seen_choices = set()
        for part in payload["choices"]:
            choice_index = index_of(part["index"])
            if choice_index in seen_choices:
                raise ValueError("choice index was repeated in a response payload")
            seen_choices.add(choice_index)
            choice = choices.setdefault(choice_index, Choice())
            if choice.finish is not None:
                raise ValueError("choice continued after its finish reason")
            message = part["delta" if streamed else "message"]
            tools = message.get("tool_calls")
            if message.get("function_call") is not None or (tools is not None and not isinstance(tools, list)):
                raise ValueError("unsupported tool call envelope")
            seen_tools = set()
            for position, tool in enumerate(tools or []):
                index = index_of(tool["index"] if streamed else position)
                if index in seen_tools:
                    raise ValueError("tool index was repeated in a choice payload")
                seen_tools.add(index)
                choice.tools.setdefault(index, ToolCall()).add(tool)
            choice.finish = part.get("finish_reason")
    if len(choices) != 1:
        raise ValueError("tool calls cannot be tied to one response choice")
    choice = next(iter(choices.values()))
    if choice.finish not in ("stop", "tool_calls") or (choice.finish == "tool_calls" and not choice.tools):
        raise ValueError("choice has no complete tool or stop outcome")
    return list(choice.tools.values())


def is_failed_delivery(receipt):
    return (not receipt.body_complete or receipt.status is None or not 200 <= receipt.status < 300
            or receipt.downstream_complete is False)


def replay_tool_quality(requests, response_lines, expected_count, *, request_bodies=None):
    """Bind tool arguments to each POST's own tool catalog and retain evidence gaps."""
    responses = read_response_journal(response_lines, expected_count)
    if len(requests) != expected_count or any(not isinstance(row, dict) for row in requests):
        raise ValueError("provider request journal does not match the response ordinals")
    request_keys = request_bodies if request_bodies is not None else [
        json.dumps(request, sort_keys=True, separators=(",", ":"), allow_nan=False) for request in requests
    ]
    if len(request_keys) != expected_count:
        raise ValueError("provider request bodies do not match the response ordinals")
    observed = {"checked": 0, "valid": 0}
    reports = []
    previous_calls = {}
    inspected = unknown_calls = retries = 0
    retry_ambiguous = False
    for offset, (request, receipt) in enumerate(zip(requests, responses)):
        same_request = offset > 0 and request_keys[offset] == request_keys[offset - 1]
        previous_failed = offset > 0 and is_failed_delivery(responses[offset - 1])
        retry = same_request and previous_failed
        retries += retry
        retry_ambiguous |= offset > 0 and (same_request != previous_failed)
        result = {"request": offset + 1, "status": "unknown", "retry": retry, "calls": []}
        reports.append(result)
        if not receipt.body_complete or receipt.status is None:
            continue
        if not 200 <= receipt.status < 300:
            result["status"] = "http_failure"
            inspected += 1
            continue
        try:
            calls = extract_calls(receipt)
        except (AttributeError, KeyError, RecursionError, TypeError, ValueError):
            continue
        result["status"] = "inspected"
        inspected += 1
        for call in calls:
            arguments = "".join(call.arguments)
            signature = (call.name, call.kind, arguments)
            previous = previous_calls.get(call.id)
            if call.id is not None and retry and previous == (offset - 1, signature):
                result["calls"].append({"id": call.id, "tool": call.name, "replayed": True})
                previous_calls[call.id] = (offset, signature)
                continue
            valid = None
            if call.id and call.name and call.kind == "function" and call.arguments and previous is None:
                valid = check_arguments(call.name, arguments, request.get("tools"))
            if call.id is not None:
                previous_calls[call.id] = (offset, signature)
            result["calls"].append({"id": call.id, "tool": call.name, "valid": valid})
            if valid is None:
                unknown_calls += 1
            else:
                observed["checked"] += 1
                observed["valid"] += valid

    complete = bool(expected_count and inspected == expected_count and not unknown_calls)
    return {
        "first_arguments": observed if complete else None,
        "observed_first_arguments": observed,
        "coverage": {"inspected_responses": inspected, "total_responses": expected_count, "unknown_calls": unknown_calls},
        "provider_retries": retries if expected_count and not retry_ambiguous else None,
        "observed_retries": retries,
        "receipts": reports,
    }


def replay_tool_journals(directory, expected_count):
    try:
        bodies = read_provider_request_bodies(directory / "provider-requests.jsonl")
        requests = [parse_json(body, parse_float=Decimal) for body in bodies]
        with (directory / "provider-responses.jsonl").open(encoding="utf-8") as response_lines:
            return replay_tool_quality(requests, response_lines, expected_count, request_bodies=bodies)
    except (DecimalException, RecursionError) as error:
        raise ValueError("provider tool journal exceeds supported numeric or nesting limits") from error


def replay_attempt(directory):
    attempt = read_json(directory / "attempt.json")
    return replay_tool_journals(directory, attempt["provider_round_trips"])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("attempt", type=Path, help="saved attempt directory with provider journals")
    args = parser.parse_args()
    try:
        result = replay_attempt(args.attempt)
    except (OSError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error))
    print(json.dumps(result, ensure_ascii=False, indent=2, allow_nan=False))


if __name__ == "__main__":
    main()
