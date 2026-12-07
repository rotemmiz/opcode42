"""Interpret captured OpenAI-compatible Chat Completions response bodies."""

from __future__ import annotations

import base64
from dataclasses import dataclass
import json
import re

from report_v2_model_evaluation import BUCKETS, count


USAGE_FIELDS = (*BUCKETS, "provider_total")
LINE_END = re.compile(rb"\r\n|\r|\n")


def unique_object(fields):
    result = dict(fields)
    if len(result) != len(fields):
        raise ValueError("duplicate JSON object key")
    return result


def invalid_number(_):
    raise ValueError("nonfinite JSON number")


def parse_json(value, *, parse_float=float):
    return json.loads(value, object_pairs_hook=unique_object, parse_constant=invalid_number, parse_float=parse_float)


def optional_count(obj, key):
    value = obj.get(key)
    if value is not None and not count(value):
        raise ValueError("invalid provider token count")
    return value


def subset(usage, details_key, key, parent):
    details = usage.get(details_key)
    if details is None:
        return None
    if not isinstance(details, dict):
        raise ValueError("invalid provider token details")
    value = optional_count(details, key)
    if value is not None and parent is not None and value > parent:
        raise ValueError("invalid provider token subset")
    return value


def normalize_usage(usage):
    if not isinstance(usage, dict):
        raise ValueError("invalid provider usage object")
    prompt = optional_count(usage, "prompt_tokens")
    completion = optional_count(usage, "completion_tokens")
    total = optional_count(usage, "total_tokens")
    cached = subset(usage, "prompt_tokens_details", "cached_tokens", prompt)
    reasoning = subset(usage, "completion_tokens_details", "reasoning_tokens", completion)
    details = usage.get("completion_tokens_details") or {}
    other_output = any(not count(value) or value > 0
                       for key, value in details.items() if key != "reasoning_tokens")
    visible = completion - reasoning if completion is not None and reasoning is not None and not other_output else None
    known_minimum = (prompt if prompt is not None else cached or 0) + (
        completion if completion is not None else reasoning or 0
    )
    complete_split = prompt is not None and completion is not None
    if total is not None and (total < known_minimum or (complete_split and total != known_minimum)):
        raise ValueError("provider total disagrees with prompt and completion counts")
    return {
        "input_uncached": prompt - cached if prompt is not None and cached is not None else None,
        "cache_read": cached,
        "cache_write": None,
        "output_visible": visible,
        "reasoning": reasoning,
        "provider_total": total,
    }


def sse_events(body):
    lines = LINE_END.split(body.removeprefix(b"\xef\xbb\xbf"))
    fields = []
    for line in lines[:-1]:  # The final fragment has no line terminator.
        if not line:
            if fields:
                yield b"\n".join(fields)
                fields.clear()
            continue
        key, _, value = line.partition(b":")
        if key == b"data":
            fields.append(value.removeprefix(b" "))


def completion_payload(data, object_type):
    payload = parse_json(data.decode("utf-8"))
    if not (isinstance(payload, dict) and payload.get("object") == object_type
            and isinstance(payload.get("choices"), list) and "error" not in payload):
        raise ValueError("invalid Chat Completions response")
    return payload


def completion_payloads(receipt):
    media = (receipt.content_type or "").partition(";")[0].strip().lower()
    if media == "application/json":
        yield completion_payload(receipt.body, "chat.completion")
        return
    if media != "text/event-stream":
        raise ValueError("unsupported Chat Completions response type")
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


def inspect_chat_response(status, content_type, body, body_complete):
    """Account for one HTTP response without inferring usage or charges from an error."""
    media_type = (content_type or "").partition(";")[0].lower().strip()
    streamed = media_type == "text/event-stream"
    events = list(sse_events(body)) if streamed else []
    terminal = b"[DONE]"
    transport_complete = status is not None and body_complete and (
        not streamed or any(event.strip() == terminal for event in events)
    )
    outcome = "completed" if transport_complete else "interrupted"
    observed = False
    authoritative = False
    usage = dict.fromkeys(USAGE_FIELDS)
    if status is not None and not 200 <= status < 300:
        outcome = "http_failure"
    elif status is not None:
        try:
            raw_usage = None
            if streamed:
                finished = False
                for event in events:
                    if finished:
                        raise ValueError("data after terminal Chat Completions event")
                    if event.strip() == terminal:
                        finished = True
                        continue
                    payload = completion_payload(event, "chat.completion.chunk")
                    observed = observed or payload.get("usage") is not None
                    if raw_usage is not None or (payload.get("usage") is not None and payload["choices"]):
                        raise ValueError("expected a single final Chat Completions usage event")
                    raw_usage = payload.get("usage")
            elif media_type == "application/json" and transport_complete:
                raw_usage = completion_payload(body, "chat.completion").get("usage")
                observed = raw_usage is not None
            elif transport_complete:
                raise ValueError("unrecognized Chat Completions content type")
            if transport_complete and observed:
                usage = normalize_usage(raw_usage)
                authoritative = any(value is not None for value in usage.values())
        except (ValueError, RecursionError):
            outcome = "invalid_response"
    return {
        "outcome": outcome,
        "transport_complete": transport_complete,
        "wire_usage_seen": observed,
        "usage_authoritative": authoritative,
        "usage": usage,
        "coverage": {key: int(value is not None) for key, value in usage.items()},
    }


def summarize_usage(receipts):
    """Retain observed subtotals and mark each ledger total with incomplete coverage unknown."""
    subtotals, coverage = {}, {}
    for key in USAGE_FIELDS:
        values = [receipt["usage"][key] for receipt in receipts if receipt["usage"][key] is not None]
        subtotals[key] = sum(values) if values else None
        coverage[key] = len(values)
    return {
        "round_trips": len(receipts),
        "usage": {key: value if coverage[key] == len(receipts) and count(value) else None
                  for key, value in subtotals.items()},
        "observed_subtotal": subtotals,
        "coverage": coverage,
    }


def response_record(request, status, content_type, body, body_complete):
    return {
        "request": request, "status": status, "content_type": content_type,
        "body_base64": base64.b64encode(body).decode("ascii"), "body_complete": body_complete,
    }


@dataclass(frozen=True)
class ResponseReceipt:
    status: int | None
    content_type: str | None
    body: bytes
    body_complete: bool
    downstream_complete: bool | None


def read_response_journal(lines, expected_count):
    """Require one ordered receipt per request before interpreting saved bytes."""
    receipts = []
    for index, line in enumerate(lines, 1):
        record = parse_json(line)
        if not isinstance(record, dict) or type(record.get("request")) is not int or record["request"] != index:
            raise ValueError("provider response journal contains an unexpected request index")
        status = record["status"]
        content_type = record["content_type"]
        complete = record["body_complete"]
        downstream = record.get("downstream_complete", record.get("dispatched"))
        if ((status is not None and (type(status) is not int or not 100 <= status <= 599))
                or (content_type is not None and not isinstance(content_type, str)) or type(complete) is not bool
                or (downstream is not None and type(downstream) is not bool)):
            raise ValueError("invalid provider response journal metadata")
        body = base64.b64decode(record["body_base64"], validate=True)
        receipts.append(ResponseReceipt(status, content_type, body, complete, downstream))
    if len(receipts) != expected_count:
        raise ValueError("provider response journal is missing request receipts or contains extra receipts")
    return receipts


def read_usage_journal(lines, expected_count):
    """Recompute usage accounting from the saved response bodies."""
    receipts = [inspect_chat_response(row.status, row.content_type, row.body, row.body_complete)
                for row in read_response_journal(lines, expected_count)]
    return {**summarize_usage(receipts), "receipts": receipts}
