"""Loopback OpenAI-compatible provider for deterministic paired tool turns."""

from contextlib import contextmanager
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import socket
import threading
import time
from typing import Callable


MODEL_ID = "scripted"
COMPLETIONS = "/v1/chat/completions"
MAX_BODY_BYTES = 4 << 20
MAX_REQUESTS = 64
IO_TIMEOUT = 5
INPUT_TOKENS = 80
OUTPUT_TOKENS = 12
BUCKETS = ("input_uncached", "output_visible", "reasoning", "cache_read", "cache_write", "provider_total")


@dataclass(frozen=True)
class ModelStep:
    name: str
    arguments: dict
    verify_result: Callable[[str], None]


@dataclass
class ProviderTrace:
    base_url: str
    requests: list = field(default_factory=list)
    round_trips: int = 0
    errors: list = field(default_factory=list)
    replies: int = 0
    completed: bool = False
    retries: int = 0
    usage: dict = field(default_factory=lambda: dict.fromkeys(BUCKETS, 0))

    def sent_usage(self):
        if self.usage["provider_total"] is not None:
            self.usage["input_uncached"] += INPUT_TOKENS
            self.usage["output_visible"] += OUTPUT_TOKENS
            self.usage["provider_total"] += INPUT_TOKENS + OUTPUT_TOKENS

    def incomplete_usage(self):
        self.usage.update(dict.fromkeys(BUCKETS))


class InvalidRequest(ValueError):
    """A validation failure with a fixture-authored diagnostic."""


def require(condition, message):
    if not condition:
        raise InvalidRequest(message)


def unique_object(fields):
    result = dict(fields)
    require(len(result) == len(fields), "duplicate JSON object key")
    return result


def invalid_number(_):
    raise ValueError("nonfinite JSON number")


def parse_json(value):
    return json.loads(value, object_pairs_hook=unique_object, parse_constant=invalid_number)


def text_content(message):
    value = message.get("content", message.get("text"))
    if isinstance(value, list):
        require(all(isinstance(part, dict) and part.get("type") == "text"
                    and isinstance(part.get("text"), str) for part in value), "invalid text message parts")
        return "".join(part["text"] for part in value)
    require(isinstance(value, str), "missing text message content")
    return value


def validate_argument(value, schema):
    """Check the JSON Schema types and constraints used by the fixture tools."""
    require(isinstance(schema, dict), "invalid advertised argument schema")
    value_types = {
        "object": isinstance(value, dict),
        "array": isinstance(value, list),
        "string": isinstance(value, str),
        "boolean": type(value) is bool,
        "integer": type(value) is int,
        "number": type(value) in (int, float),
        "null": value is None,
    }
    allowed = schema.get("type")
    if allowed is not None:
        kinds = allowed if isinstance(allowed, list) else [allowed]
        require(all(isinstance(kind, str) and kind in value_types for kind in kinds)
                and any(value_types[kind] for kind in kinds), "scripted argument violates its advertised type")
    if "enum" in schema:
        require(any(same_json(value, choice) for choice in schema["enum"]),
                "scripted argument is outside the advertised enum")
    if "const" in schema:
        require(same_json(value, schema["const"]), "scripted argument differs from the advertised constant")
    if isinstance(value, dict):
        properties = schema.get("properties", {})
        require(isinstance(properties, dict), "invalid advertised properties")
        required = schema.get("required", [])
        require(isinstance(required, list) and all(isinstance(key, str) and key in value for key in required),
                "scripted tool arguments omit an advertised required property")
        for key, item in value.items():
            constraint = properties.get(key, schema.get("additionalProperties", True))
            require(constraint is not False, "scripted tool arguments contain an unadvertised property")
            if constraint is not True:
                validate_argument(item, constraint)
    if isinstance(value, list) and "items" in schema:
        for item in value:
            validate_argument(item, schema["items"])
    if isinstance(value, str):
        require(schema.get("minLength", 0) <= len(value) <= schema.get("maxLength", len(value)),
                "scripted argument violates an advertised string length")
    if type(value) in (int, float):
        require(schema.get("minimum", value) <= value <= schema.get("maximum", value),
                "scripted argument violates an advertised numeric range")


def same_json(left, right):
    # bool is an int subclass in Python. Compare JSON types as well as values.
    return json.dumps(left, sort_keys=True) == json.dumps(right, sort_keys=True)


def call_id(stage):
    return f"call_pair_{stage + 1:02d}"


def verify_stage(request, prefix, steps, frontier):
    require(isinstance(request, dict) and request.get("model") == MODEL_ID and request.get("stream") is True,
            "unexpected provider model or stream mode")
    messages = request.get("messages")
    require(isinstance(messages, list) and all(isinstance(message, dict) for message in messages),
            "invalid provider messages")
    while messages and messages[0].get("role") in ("system", "developer"):
        messages = messages[1:]
    require(len(messages) >= len(prefix), "provider omitted the seeded transcript")
    for message, (role, text) in zip(messages, prefix):
        require(message.get("role") == role and not message.get("tool_calls") and text_content(message) == text,
                "provider changed the seeded transcript or prompt")
    continuation = messages[len(prefix):]
    stage, extra = divmod(len(continuation), 2)
    require(extra == 0 and stage <= frontier <= len(steps), "unexpected tool continuation stage")
    for index in range(stage):
        assistant, result = continuation[2 * index:2 * index + 2]
        calls = assistant.get("tool_calls")
        require(assistant.get("role") == "assistant" and assistant.get("content") in (None, "", [])
                and isinstance(calls, list) and len(calls) == 1, "expected one prior scripted tool call")
        call = calls[0]
        require(isinstance(call, dict) and call.get("id") == call_id(index)
                and call.get("type") == "function", "provider changed the prior tool call ID")
        step = steps[index]
        function = call.get("function")
        require(isinstance(function, dict) and function.get("name") == step.name
                and same_json(parse_json(function.get("arguments", "")), step.arguments),
                "provider changed a prior tool name or arguments")
        require(result.get("role") == "tool" and result.get("tool_call_id") == call_id(index),
                "provider changed the prior tool result ID or order")
        step.verify_result(text_content(result))
    tools = request.get("tools", [])
    require(isinstance(tools, list) and all(isinstance(tool, dict) for tool in tools),
            "invalid provider tool catalog")
    for step in steps:
        matches = [tool["function"] for tool in tools if tool.get("type") == "function"
                   and isinstance(tool.get("function"), dict) and tool["function"].get("name") == step.name]
        require(len(matches) == 1, f"provider did not advertise exactly one {step.name} tool")
        validate_argument(step.arguments, matches[0].get("parameters"))
    return stage


def response_frames(stage, steps, reply):
    if stage < len(steps):
        step = steps[stage]
        delta = {"tool_calls": [{"index": 0, "id": call_id(stage), "type": "function",
                                "function": {"name": step.name, "arguments": json.dumps(step.arguments)}}]}
        finish = "tool_calls"
    else:
        delta, finish = {"content": reply}, "stop"
    base = {"id": f"chatcmpl-model-pair-{stage:02d}", "object": "chat.completion.chunk",
            "created": 1, "model": MODEL_ID}
    return [
        {**base, "choices": [{"index": 0, "delta": {"role": "assistant"}, "finish_reason": None}]},
        {**base, "choices": [{"index": 0, "delta": delta, "finish_reason": None}]},
        {**base, "choices": [{"index": 0, "delta": {}, "finish_reason": finish}]},
        {**base, "choices": [], "usage": {"prompt_tokens": INPUT_TOKENS, "completion_tokens": OUTPUT_TOKENS,
                                         "total_tokens": INPUT_TOKENS + OUTPUT_TOKENS}},
        "[DONE]",
    ]


def append_record(stream, value):
    stream.write(json.dumps(value, ensure_ascii=False, allow_nan=False) + "\n")
    stream.flush()


@contextmanager
def scripted_provider(prompt, history, steps, reply, evidence_dir):
    """Serve a single scripted transcript, allowing replays at verified stages."""
    prefix = [(message["role"], text_content(message)) for message in history]
    require(all(role in ("user", "assistant") for role, _ in prefix), "invalid seeded history role")
    prefix.append(("user", prompt))
    steps = tuple(steps)
    trace = ProviderTrace("")
    frontier = 0
    attempted_stages = set()
    evidence_dir = Path(evidence_dir)
    evidence_dir.mkdir(parents=True, exist_ok=True)

    class BoundedServer(HTTPServer):
        def finish_request(self, connection, client_address):
            def close_overdue_request():
                try:
                    connection.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass

            # Bound the entire request, including HTTP headers, even if a peer
            # sends one byte at a time. HTTPServer handles only one at once.
            deadline = threading.Timer(3 * IO_TIMEOUT, close_overdue_request)
            deadline.daemon = True
            deadline.start()
            try:
                super().finish_request(connection, client_address)
            finally:
                deadline.cancel()

    class Handler(BaseHTTPRequestHandler):
        timeout = IO_TIMEOUT

        def log_message(self, *args):
            pass

        def read_request(self):
            require(self.path == COMPLETIONS, "unexpected provider path")
            require(len(self.headers.get_all("Content-Length", [])) == 1 and not self.headers.get("Transfer-Encoding"),
                    "a single provider Content-Length is required")
            size = int(self.headers.get("Content-Length"))
            require(0 < size <= MAX_BODY_BYTES, "provider request exceeded its byte limit")
            data = bytearray()
            deadline = time.monotonic() + IO_TIMEOUT
            while len(data) < size:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("provider request body timed out")
                self.connection.settimeout(remaining)
                block = self.rfile.read1(min(65536, size - len(data)))
                require(block, "provider request body ended early")
                data.extend(block)
            return parse_json(data)

        def do_POST(self):
            nonlocal frontier
            trace.round_trips += 1
            stage = None
            frames = []
            try:
                require(trace.round_trips <= MAX_REQUESTS, "scripted provider request limit exceeded")
                request = self.read_request()
                trace.requests.append(request)
                append_record(requests, request)
                stage = verify_stage(request, prefix, steps, frontier)
                if stage in attempted_stages:
                    trace.retries += 1
                attempted_stages.add(stage)
                frames = response_frames(stage, steps, reply)
            except (AssertionError, KeyError, TypeError, ValueError, OSError, RecursionError) as error:
                # Validation failures may come from fixture verifiers. Never echo their
                # arguments, request headers, or unexpected results into error logs.
                reason = str(error) if isinstance(error, InvalidRequest) else type(error).__name__
                trace.errors.append(f"request {trace.round_trips}: rejected ({reason})")
                append_record(responses, {"request": trace.round_trips, "status": 400, "stage": stage,
                                          "frames": frames, "dispatched": False})
                try:
                    self.send_error(400, "Scripted provider rejected the request")
                except OSError:
                    pass
                return

            body = "".join(f"data: {frame if frame == '[DONE]' else json.dumps(frame)}\n\n"
                           for frame in frames).encode()
            dispatched = False
            try:
                self.connection.settimeout(IO_TIMEOUT)
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                self.wfile.flush()
                dispatched = True
                trace.sent_usage()
                trace.replies += 1
                if stage == len(steps):
                    trace.completed = True
                else:
                    frontier = max(frontier, stage + 1)
            except OSError as error:
                trace.incomplete_usage()
                trace.errors.append(f"request {trace.round_trips}: response not dispatched ({type(error).__name__})")
            finally:
                append_record(responses, {"request": trace.round_trips, "status": 200, "stage": stage,
                                          "frames": frames, "dispatched": dispatched})

    with (evidence_dir / "provider-requests.jsonl").open("w", encoding="utf-8") as requests, (
        evidence_dir / "provider-responses.jsonl"
    ).open("w", encoding="utf-8") as responses, BoundedServer(("127.0.0.1", 0), Handler) as server:
        trace.base_url = f"http://127.0.0.1:{server.server_port}/v1"
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        thread.start()
        try:
            yield trace
        finally:
            server.shutdown()
            thread.join(IO_TIMEOUT)
