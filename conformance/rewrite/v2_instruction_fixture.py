#!/usr/bin/env python3
"""Compare native session instruction entries and model delivery with OpenCode 2.4.5."""

import argparse
from contextlib import ExitStack, closing, contextmanager
import errno
from hashlib import sha256
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import gzip
import json
import os
from pathlib import Path
import re
import sys
import tempfile
from threading import Event, Thread
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, prepare, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream
from v2_session_reads_fixture import BASIC, difference


SOURCE = "ses_instruction_fixture"
HTTP = "ses_instruction_http"
GENERATION = "ses_generation_fixture"
MISSING = "ses_instruction_missing"
ENTRIES = "/api/experimental/session/{}/instructions/entries"
SESSION = "/api/session/{}"
LIMIT = 262_144
UPDATED = "session.instructions.updated"
FORKED = "session.forked"
ORDER = ("session.execution.started", UPDATED, "session.inbox.delivered", "session.step.started")
GENERATION_RESULT = {"text": "Buffered fixture response.", "cost": 57e-6,
                     "tokens": {"input": 9, "output": 7, "reasoning": 2, "cache": {"read": 3, "write": 0}}}
ANTHROPIC_RESULT = {"text": "Anthropic fixture response.", "cost": 53e-6,
                    "tokens": {"input": 9, "output": 7, "reasoning": 0, "cache": {"read": 3, "write": 2}}}
COMPACTION_SUMMARY = "## Objective\n- Resume the manual compaction fixture."
COMPACTION_TOOL_PROMPT = "Automatic compaction seed tool continuation."
COMPACTION_TOOL_RESULT = "Tool result before automatic compaction."
MODEL_RESOLVE_TOOL = "Use the model routing fixture tool."
OVERFLOW_PROMPT = "Primary overflow input "
NATIVE_TOOL_PROMPT = "Run the native Responses tool fixture."
NATIVE_REPLY = "Fixture Responses reply."
ENDPOINT_ORIGINAL = "Original user before endpoint compaction."
ENDPOINT_RETAINED = "User retained by the provider endpoint."
ENDPOINT_INVALID = "Endpoint compaction returns no checkpoint."
ENDPOINT_OVERFLOW = "Fill the endpoint provider context."
ENDPOINT_SESSION = "ses_native_endpoint_fixture"
BACKGROUND_SEED = "Background compaction seed."
BACKGROUND_REPLY = "Response retained beside the background summary."
BACKGROUND_SUMMARY = "## Objective\n- Prepared before the next request."
BACKGROUND_TOOL_PROMPT = "Background shell fixture "
BACKGROUND_TOOL_OPTIONS = {"manual": {}, "timeout": {"timeout": 500}, "explicit": {"background": True}}
BACKGROUND_TOOL_OUTPUT = "Background shell fixture finished."
PLUGIN_SUMMARY = "## Objective\n- Supplied by the plugin."
COMPACTION_PLUGIN = Path(__file__).resolve().parent / "fixtures" / "plugin-compaction"


def background_tool_command(mode):
    return f"touch .tool-ready-{mode}; cat .tool-release-{mode}"


@contextmanager
def provider(held, release, summary_started, summary_release, *, authorization=None, wire=None,
             chat_override=None, chat_failure=None):
    requests, hook_requests = [], []
    rate_limited = False

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def do_POST(self):
            nonlocal rate_limited
            path = self.path.replace("/v1/model-hook/", "/v1/", 1)
            if path not in ("/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/responses/compact"):
                self.send_error(404)
                return
            body = self.rfile.read(int(self.headers["Content-Length"]))
            if self.headers.get("Content-Encoding") == "gzip":
                body = gzip.decompress(body)
            value = json.loads(body)
            requests.append(value)
            if wire is not None:
                wire.append({"path": self.path, "headers": {key.lower(): item for key, item in self.headers.items()}, "body": value})
            if authorization is not None:
                authorization.append(self.headers.get("Authorization"))
            if self.headers.get("x-fixture-kind"):
                hook_requests.append({"path": self.path, "headers": {
                    key.lower(): value for key, value in self.headers.items()
                    if key.lower().startswith(("x-fixture-", "x-opencode-")) or key.lower() in ("x-session-affinity", "x-session-id")
                }})
            if path == "/v1/responses/compact":
                return self.responses_compact(value)
            if path == "/v1/responses":
                return self.responses_stream(value)
            if path == "/v1/messages":
                return self.anthropic_stream(value["model"])
            prompt = message_text(value["messages"][-1])
            if chat_failure is not None:
                failure = chat_failure(prompt)
                if failure is not None:
                    status, body = failure
                    return self.reply(json.dumps(body).encode(), "application/json", status)
            if prompt.startswith(OVERFLOW_PROMPT) or ("<conversation-checkpoint>" in prompt and OVERFLOW_PROMPT + "repeat" in prompt):
                body = {"error": {"code": "context_length_exceeded", "message": "Maximum context length exceeded",
                                  "type": "invalid_request_error"}}
                return self.reply(json.dumps(body).encode(), "application/json", 400)
            if prompt == "Reject this generation.":
                body = {"error": {"message": "Fixture rejected", "type": "invalid_request_error"}}
                return self.reply(json.dumps(body).encode(), "application/json", 400)
            if prompt == "Retry this generation." and not rate_limited:
                rate_limited = True
                body = {"error": {"message": "Fixture rate limit", "type": "rate_limit_error"}}
                return self.reply(json.dumps(body).encode(), "application/json", 429)
            generated = prompt in ("Generate from initial instructions.", "Retry this generation.")
            text = GENERATION_RESULT["text"] if generated else "Fixture response."
            if prompt == BACKGROUND_SEED:
                text = BACKGROUND_REPLY
            if prompt == "Hold before compaction.":
                held.set()
                if not release.wait(10):
                    return self.reply(b"Compaction fixture timed out", "text/plain", 500)
            if "<template>" in prompt:
                text = "Summary without a heading."
                history = "\n".join(message_text(item) for item in value["messages"][:-1])
                if BACKGROUND_SEED in history:
                    if BACKGROUND_REPLY in history:
                        text = COMPACTION_SUMMARY
                    else:
                        summary_started.set()
                        if not summary_release.wait(10):
                            return self.reply(b"Background fixture timed out", "text/plain", 500)
                        text = BACKGROUND_SUMMARY
                if "Automatic compaction seed" in history and "Automatic compaction seed rejected" not in history:
                    text = COMPACTION_SUMMARY
                if "Primary overflow seed" in history:
                    text = COMPACTION_SUMMARY
                if "Sized compaction " in history:
                    image = any(part.get("type") == "image_url" for item in value["messages"]
                                if isinstance(item.get("content"), list) for part in item["content"])
                    if "Sized compaction payload" in history and image:
                        body = {"error": {"message": "Payload too large", "type": "invalid_request_error"}}
                        return self.reply(json.dumps(body).encode(), "application/json", 413)
                    if ("Sized compaction impossible" in history or
                            "Sized compaction overflow" in history and "[User]: Sized compaction overflow" not in history):
                        body = {"error": {"code": "context_length_exceeded", "message": "Maximum context length exceeded",
                                          "type": "invalid_request_error"}}
                        return self.reply(json.dumps(body).encode(), "application/json", 400)
                    text = COMPACTION_SUMMARY
            elif len(value["messages"]) > 1 and "<template>" in message_text(value["messages"][-2]):
                history = "\n".join(message_text(item) for item in value["messages"][:-2])
                text = "Summary without a heading." if "Automatic compaction seed rejected" in history else COMPACTION_SUMMARY
            common = {"id": "chatcmpl-fixture", "created": 1, "model": value["model"], "object": "chat.completion.chunk"}
            mode = prompt.removeprefix(BACKGROUND_TOOL_PROMPT)
            shell_options = BACKGROUND_TOOL_OPTIONS.get(mode) if prompt.startswith(BACKGROUND_TOOL_PROMPT) else None
            tool_call = prompt in (COMPACTION_TOOL_PROMPT, MODEL_RESOLVE_TOOL) or shell_options is not None
            delta = {"role": "assistant", "content": text}
            finish = "stop"
            if tool_call:
                command = background_tool_command(mode) if shell_options is not None else "printf '%s' '" + COMPACTION_TOOL_RESULT + "'"
                args = {"command": command, "description": "Print a fixture marker", **(shell_options or {})}
                delta = {"role": "assistant", "tool_calls": [{"index": 0, "id": "call_automatic_compaction", "type": "function",
                                                             "function": {"name": "shell", "arguments": json.dumps(args)}}]}
                finish = "tool_calls"
            if chat_override is not None:
                override = chat_override(prompt, value)
                if override is not None:
                    delta, finish = override
            chunks = [
                [{"index": 0, "delta": delta, "finish_reason": None}],
                [{"index": 0, "delta": {}, "finish_reason": finish}],
                [],
            ]
            frames = [{**common, "choices": choices} for choices in chunks]
            frames[-1]["usage"] = ({
                "prompt_tokens": 12, "completion_tokens": 9, "total_tokens": 21,
                "prompt_tokens_details": {"cached_tokens": 3},
                "completion_tokens_details": {"reasoning_tokens": 2},
            } if generated else {"prompt_tokens": 22000 if prompt in (COMPACTION_TOOL_PROMPT, BACKGROUND_SEED) else 100,
                                 "completion_tokens": 4, "total_tokens": 22004 if prompt in (COMPACTION_TOOL_PROMPT, BACKGROUND_SEED) else 104})
            body = ("".join("data: " + json.dumps(frame) + "\n\n" for frame in frames) + "data: [DONE]\n\n").encode()
            self.reply(body, "text/event-stream")

        def responses_stream(self, value):
            number = len(requests)
            items = value["input"]
            last = items[-1]
            input_tokens = 175000 if message_text(last) == ENDPOINT_OVERFLOW else 22
            usage = {"input_tokens": input_tokens, "output_tokens": 5, "total_tokens": input_tokens + 5,
                     "input_tokens_details": {"cached_tokens": 2}}
            response = {"id": f"resp_fixture_{number}", "status": "completed", "usage": usage}
            frames = [{"type": "response.created", "response": {"id": response["id"], "status": "in_progress", "output": []}}]
            duplicate = False
            if last["type"] == "compaction_trigger":
                last_user = next((message_text(item) for item in reversed(items) if item.get("role") == "user"), "")
                if last_user == "Native compaction throttle.":
                    error = {"error": {"message": "Fixture native rate limit", "type": "rate_limit_error"}}
                    return self.reply(json.dumps(error).encode(), "application/json", 429, headers={"x-should-retry": "false"})
                item = {"type": "compaction", "id": f"cmp_fixture_{number}", "encrypted_content": f"fixture-encrypted-{number}"}
                duplicate = last_user == "Invalid native compaction output."
            elif last.get("role") == "user" and message_text(last) == NATIVE_TOOL_PROMPT:
                args = json.dumps({"command": "printf '%s' 'Native Responses tool result.'", "description": "Print a fixture marker"})
                item = {"type": "function_call", "id": f"item_fixture_{number}", "call_id": "call_responses_fixture",
                        "name": "shell", "arguments": args, "status": "completed"}
                frames.extend([
                    {"type": "response.output_item.added", "output_index": 0, "item": {**item, "arguments": "", "status": "in_progress"}},
                    {"type": "response.function_call_arguments.delta", "output_index": 0, "item_id": item["id"], "delta": args},
                ])
            else:
                item = {"type": "message", "id": f"item_fixture_{number}", "role": "assistant", "status": "completed",
                        "content": [{"type": "output_text", "text": NATIVE_REPLY, "annotations": []}]}
                frames.extend([
                    {"type": "response.output_item.added", "output_index": 0, "item": {**item, "content": [], "status": "in_progress"}},
                    {"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "item_id": item["id"], "delta": NATIVE_REPLY},
                ])
            frames.extend([
                {"type": "response.output_item.done", "output_index": 0, "item": item},
                {"type": "response.completed", "response": {**response, "output": [item, item] if duplicate else [item]}},
            ])
            self.reply("".join("data: " + json.dumps(frame) + "\n\n" for frame in frames).encode(), "text/event-stream")

        def responses_compact(self, value):
            number = len(requests)
            last_user = next((message_text(item) for item in reversed(value["input"]) if item.get("role") == "user"), "")
            response = {"object": "response.compaction", "output": [
                {"type": "message", "role": "developer", "content": "Provider echo of retired instructions."},
                {"type": "message", "id": "endpoint_user", "role": "user", "status": "completed", "content": [
                    {"type": "input_text", "text": ENDPOINT_RETAINED},
                    {"type": "input_image", "image_url": "https://example.invalid/fixture.png", "detail": "low"},
                    {"type": "input_file", "filename": "fixture.pdf", "file_data": "data:application/pdf;base64,JVBERg=="},
                ]},
                {"type": "reasoning", "id": "endpoint_reasoning", "encrypted_content": "reasoning-ciphertext", "summary": [
                    {"type": "summary_text", "text": "First note."}, {"type": "summary_text", "text": "Second note."},
                ]},
                {"type": "message", "id": "endpoint_assistant", "role": "assistant", "status": "completed", "phase": "final_answer",
                 "content": [{"type": "output_text", "text": "Assistant retained by the endpoint."}]},
            ], "usage": {"input_tokens": 31, "output_tokens": 9, "total_tokens": 40,
                         "input_tokens_details": {"cached_tokens": 4}, "output_tokens_details": {"reasoning_tokens": 3}}}
            if last_user != ENDPOINT_INVALID:
                response["output"].append({"type": "compaction", "id": f"cmp_endpoint_{number}",
                                           "encrypted_content": f"endpoint-encrypted-{number}"})
            self.reply(json.dumps(response).encode(), "application/json")

        def anthropic_stream(self, model):
            events = [
                {"type": "message_start", "message": {"id": "msg_fixture", "type": "message", "role": "assistant",
                    "model": model, "content": [], "stop_reason": None, "stop_sequence": None,
                    "usage": {"input_tokens": 9, "output_tokens": 0, "cache_read_input_tokens": 3,
                              "cache_creation_input_tokens": 2}}},
                {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}},
                {"type": "content_block_delta", "index": 0,
                 "delta": {"type": "text_delta", "text": ANTHROPIC_RESULT["text"]}},
                {"type": "content_block_stop", "index": 0},
                {"type": "message_delta", "delta": {"stop_reason": "end_turn", "stop_sequence": None},
                 "usage": {"output_tokens": 7}},
                {"type": "message_stop"},
            ]
            body = "".join(f'event: {event["type"]}\ndata: {json.dumps(event)}\n\n' for event in events)
            self.reply(body.encode(), "text/event-stream")

        def reply(self, body, content_type, status=200, headers=None):
            self.send_response(status)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            for name, value in (headers or {}).items():
                self.send_header(name, value)
            self.end_headers()
            try:
                self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass  # Interruption probes deliberately close the model connection.

    with ThreadingHTTPServer((HOST, 0), Handler) as listener:
        worker = Thread(target=listener.serve_forever, daemon=True)
        worker.start()
        config = {"model": "fixture/scripted", "providers": {"fixture": {
            "package": "@opencode/ai/providers/openai-compatible",
            "settings": {"baseURL": f"http://{HOST}:{listener.server_port}/v1", "apiKey": "fixture"},
            "models": {"scripted": {
                "name": "Scripted", "capabilities": {"tools": True, "input": ["text"], "output": ["text"]},
                "limit": {"context": 32768, "output": 4096},
            }},
        }}}
        try:
            models = config["providers"]["fixture"]["models"]
            models["alternate"] = {**models["scripted"], "name": "Alternate",
                                   "cost": {"input": 2, "output": 4, "cache": {"read": 1, "write": 2}}}
            models["hidden-route"] = {**models["alternate"], "name": "Plugin route", "modelID": "routed-wire-model", "disabled": True,
                                      "variants": [{"id": "fast", "headers": {"x-fixture-variant": "fast"}}]}
            models["sized"] = {**models["scripted"], "name": "Sized",
                               "capabilities": {"input": ["text", "image"], "output": ["text"]}}
            models["sized-tight"] = {**models["sized"], "name": "Tight window", "limit": {"context": 8192, "output": 2048}}
            config["providers"]["fixture-anthropic"] = {
                "package": "@opencode/ai/providers/anthropic",
                "settings": config["providers"]["fixture"]["settings"],
                "models": {"fixture-messages": models["alternate"]},
            }
            responses = {**models["scripted"], "name": "Responses fixture",
                         "limit": {"context": 200000, "output": 4096},
                         "capabilities": {"tools": True, "input": ["text", "image"], "output": ["text"]},
                         "settings": {"compaction": {"type": "native"}}}
            config["providers"]["fixture-responses"] = {
                "package": "@opencode/ai/providers/openai",
                "settings": {**config["providers"]["fixture"]["settings"], "transport": "http"},
                "models": {"gpt-5.4-mini": responses, "other": {**responses, "modelID": "gpt-5.4-mini"}},
            }
            config["providers"]["fixture-xai"] = {
                "package": "@opencode/ai/providers/xai",
                "settings": {**config["providers"]["fixture"]["settings"], "transport": "http"},
                "models": {"grok-4-1-fast": {**responses, "name": "xAI endpoint fixture",
                                            "capabilities": {"tools": True, "input": ["text", "image", "pdf"], "output": ["text"]}}},
            }
            yield config, requests, hook_requests
        finally:
            release.set()
            summary_release.set()
            listener.shutdown()
            worker.join(timeout=5)


def message_text(message):
    content = message.get("content", "")
    if isinstance(content, list):
        return "".join(part.get("text", "") for part in content if part.get("type") in ("text", "input_text", "output_text"))
    return content or ""


def instruction_blocks(messages):
    relevant = []
    for message in messages:
        content = message_text(message)
        role = message["role"]
        if role == "system":
            relevant.extend((role, block) for block in re.findall(r'<context key="[a-z0-9._-]+">.*?</context>', content, re.S))
        elif role == "user":
            relevant.extend((role, block) for block in re.findall(r"<system-update>.*?</system-update>|Fixture turn [a-z-]+\.", content, re.S))
    return relevant


def invalid(message, kind="Payload"):
    return {"_tag": "InvalidRequestError", "message": message, "kind": kind}


def data(value):
    return value.get("body", {}).get("data")


def capture(daemon, state, report):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    records, turns, frames, checks, failures = {}, {}, [], {}, []
    report.update(http=records, turns=turns, frames=frames, checks=checks, expectation_failures=failures)

    def call(label, method, path, value=None, *, wire=None, auth=BASIC, media="application/json", expect=None):
        body = wire if wire is not None else (json.dumps(value, ensure_ascii=False) if value is not None else None)
        encoded = body.encode() if body is not None else None
        headers = {"Accept": "application/json"}
        if auth is not None:
            headers["Authorization"] = auth
        if media is not None and encoded is not None:
            headers["Content-Type"] = media
        with closing(http.client.HTTPConnection(HOST, port, timeout=12)) as conn:
            conn.request(method, path, encoded, headers)
            reply = conn.getresponse()
            raw = reply.read().decode()
            content_type = reply.headers.get_content_type() if reply.getheader("Content-Type") else None
            result = {"status": reply.status, "media_type": content_type}
            if raw:
                result["body"] = json.loads(raw) if content_type == "application/json" else raw
            if challenge := reply.getheader("WWW-Authenticate"):
                result["www_authenticate"] = challenge
            request_body = body if encoded is None or len(encoded) <= 1024 else {
                "wire_bytes": len(encoded), "sha256": sha256(encoded).hexdigest(),
            }
            records[label] = {"request": {"method": method, "path": path, "auth": bool(auth), "body": request_body,
                                           "media_type": headers.get("Content-Type")}, **result}
        if isinstance(expect, int) and result["status"] != expect:
            raise ValueError(f"{label}: expected HTTP {expect}, got {result!r}")
        if isinstance(expect, tuple) and (result["status"], result.get("body")) != expect:
            failures.append(f"{label}: expected {expect!r}, got {result!r}")
        return result

    def entry(label, method, key="", value=None, *, sid=HTTP, **kwargs):
        path = ENTRIES.format(sid) + ("/" + quote(key, safe="") if key else "")
        return call(label, method, path, value, **kwargs)

    def put(label, key, value, *, sid=SOURCE):
        return entry(label, "PUT", key, {"value": value}, sid=sid, expect=(204, None))

    def create(sid):
        call("create-" + sid, "POST", "/api/session", {"id": sid, "title": sid, "location": {"directory": str(workspace)}}, expect=200)

    def drain(label, stream):
        marker = "ses_instruction_marker_" + label.replace("-", "_")
        create(marker)
        deadline = time.monotonic() + 10
        events = []
        for _ in range(250):
            event = stream.frame(deadline)
            if event is not None:
                events.append(event)
                if event["type"] == "session.created" and event["data"]["sessionID"] == marker:
                    return events
        raise ValueError(f"missing event marker for {label}")

    def event_view(event):
        payload = event["data"]
        delta = {key: value for key, value in payload["delta"].items() if key.startswith("api/")}
        expected_location = {"directory": str(workspace)}
        return {"version": event["durable"]["version"], "aggregate": event["durable"]["aggregateID"] == payload["sessionID"],
                "location": event.get("location") == expected_location, "metadata": event.get("metadata"),
                "delta": delta, "text": payload.get("text")}

    def turn(label, stream, sid=SOURCE):
        previous = len(model_requests)
        path = SESSION.format(sid)
        call(label + "-prompt", "POST", path + "/prompt", {"id": "msg_instruction_" + label, "text": f"Fixture turn {label}."}, expect=200)
        call(label + "-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
        events = [item for item in drain(label, stream) if item.get("data", {}).get("sessionID") == sid]
        if len(model_requests) != previous + 1:
            raise ValueError(f"{label}: expected one provider request, got {len(model_requests) - previous}")
        updates = [event for event in events if event["type"] == UPDATED]
        history = data(call(label + "-history", "GET", path + "/message?order=asc", expect=200))
        rows = {row["id"]: row for row in history}
        for event in updates:
            projected = rows.get("msg_" + event["id"].removeprefix("evt_"))
            text = event["data"].get("text")
            if text:
                keys = list(event["data"]["delta"])
                expected = {"id": "msg_" + event["id"].removeprefix("evt_"), "type": "system",
                            "time": {"created": event["created"]}, "text": text,
                            "description": "Instructions updated: " + ", ".join(keys),
                            "metadata": {"notice": "instructions", "instructionSources": keys}}
                if projected != expected:
                    failures.append(f"{label}: incorrect event projection {projected!r}, expected {expected!r}")
            elif projected is not None:
                failures.append(f"{label}: initial update made a transcript row")
        ordered_events = [event for event in events if event["type"] in ORDER]
        order = [event["type"] for event in ordered_events]
        expected_order = [kind for kind in ORDER if kind != UPDATED or label != "unchanged"]
        if label == "child":
            expected_order.insert(-1, "session.inbox.delivered")  # The fork notice and user input.
        sequences = [event["durable"]["seq"] for event in ordered_events]
        if order != expected_order or sequences != sorted(set(sequences)):
            failures.append(f"{label}: expected ordered durable events {expected_order!r}, got {list(zip(order, sequences))!r}")
        turns[label] = {"order": order, "updates": [event_view(event) for event in updates],
                        "model": instruction_blocks(model_requests[-1]["messages"]),
                        "history": [(row["type"], row["text"]) for row in history
                                    if row["type"] == "system" or row.get("text", "").startswith("Fixture turn ")]}
        return history

    def generate_cases(stream):
        create(GENERATION)
        path = SESSION.format(GENERATION)
        generate = path + "/generate"
        call("generate-unauthorized", "POST", generate, {"prompt": "Example."}, auth=None, expect=401)
        call("generate-invalid-id", "POST", SESSION.format("bad") + "/generate", {"prompt": "Example."},
             expect=(400, {"_tag": "InvalidRequestError", "message": "Invalid session ID", "field": "sessionID"}))
        call("generate-invalid-prompt", "POST", generate, {"prompt": 5},
             expect=(400, invalid('Expected string\n  at ["prompt"]')))
        call("generate-missing-session", "POST", SESSION.format(MISSING) + "/generate", {"prompt": "Example."},
             expect=(404, {"_tag": "SessionNotFoundError", "sessionID": MISSING, "message": f"Session not found: {MISSING}"}))
        removed = workspace / "Removed generation location"
        removed.mkdir()
        call("create-generate-removed-location", "POST", "/api/session", {
            "id": "ses_generate_removed", "location": {"directory": str(removed)},
        }, expect=200)
        removed.rmdir()
        call("generate-missing-location", "POST", SESSION.format("ses_generate_removed") + "/generate",
             {"prompt": "Example."}, expect=(404, {"_tag": "LocationNotFoundError", "location": {"directory": str(removed)},
                                                   "message": f"Location not found: {removed}"}))
        call("generate-select-model", "POST", path + "/model", {"model": {"id": "alternate", "providerID": "fixture"}},
             expect=(204, None))
        put("generate-initial", "first", "Generation initial.", sid=GENERATION)

        def buffered(label, prompt, instruction, history_input=None, requests=1):
            drain(label + "-before", stream)
            before_request = len(model_requests)
            before = data(call(label + "-before-detail", "GET", path, expect=200))
            before_history = data(call(label + "-before-history", "GET", path + "/message?order=asc", expect=200))
            call(label, "POST", generate, {"prompt": prompt}, expect=(200, {"data": GENERATION_RESULT}))
            after = data(call(label + "-after-detail", "GET", path, expect=200))
            after_history = data(call(label + "-after-history", "GET", path + "/message?order=asc", expect=200))
            call(label + "-empty-inbox", "GET", path + "/inbox", expect=(200, {"data": []}))
            model = model_requests[-1]
            messages = model["messages"]
            relevant = [item for item in drain(label, stream) if item.get("data", {}).get("sessionID") == GENERATION]
            expected_tokens = {key: before["tokens"][key] + GENERATION_RESULT["tokens"][key]
                               for key in ("input", "output", "reasoning")}
            expected_tokens["cache"] = {key: before["tokens"]["cache"][key] + GENERATION_RESULT["tokens"]["cache"][key]
                                        for key in ("read", "write")}
            checks[label] = {
                "request-count": model.get("stream") is True and len(model_requests) == before_request + requests,
                "model": model["model"] == "alternate",
                "new-prompt": messages[-1]["role"] == "user" and message_text(messages[-1]) == prompt,
                "instruction": any(instruction in message_text(item) for item in messages),
                "environment": any(item["role"] == "system" and f"Working directory: {workspace}\n" in message_text(item)
                                   for item in messages),
                "history-in-model": history_input is None or all(
                    (role, text) in [(item["role"], message_text(item)) for item in messages]
                    for role, text in (("user", history_input), ("assistant", "Fixture response."))),
                "read-only-history": before_history == after_history and before["time"] == after["time"],
                "accounted": after["tokens"] == expected_tokens and abs(after["cost"] - before["cost"] - GENERATION_RESULT["cost"]) < 1e-12,
                "events": [item["type"] for item in relevant] == ["session.usage.updated"]
                          and relevant[0]["data"] == {"sessionID": GENERATION, "tokens": after["tokens"], "cost": after["cost"]},
            }
            if not all(checks[label].values()):
                failures.append(f"{label}: {checks[label]!r}")

        buffered("generate-initial-preview", "Generate from initial instructions.", "Generation initial.")
        initial = turn("generate-history", stream, GENERATION)
        put("generate-pending-edit", "first", "Generation pending edit.", sid=GENERATION)
        buffered("generate-with-retry", "Retry this generation.", "Generation pending edit.",
                 history_input=next(row["text"] for row in initial if row["type"] == "user"), requests=2)
        before = data(call("generate-before-error-detail", "GET", path, expect=200))
        call("generate-provider-error", "POST", generate, {"prompt": "Reject this generation."},
             expect=(503, {"_tag": "ServiceUnavailableError", "service": "session generation", "message": "Fixture rejected"}))
        after = data(call("generate-after-error-detail", "GET", path, expect=200))
        checks["generate-failure-did-not-charge"] = before == after
        if before != after:
            failures.append("a rejected generation changed session state")
        turn("generate-observe", stream, GENERATION)
        updates = turns["generate-observe"]["updates"]
        checks["generate-did-not-consume-instructions"] = len(updates) == 1 and "Generation pending edit." in updates[0]["text"]
        if not checks["generate-did-not-consume-instructions"]:
            failures.append(f"generation consumed a pending instruction update: {updates}")
        call("generate-select-anthropic", "POST", path + "/model",
             {"model": {"id": "fixture-messages", "providerID": "fixture-anthropic"}}, expect=(204, None))
        call("generate-anthropic", "POST", generate, {"prompt": "Use the Anthropic fixture."},
             expect=(200, {"data": ANTHROPIC_RESULT}))
        last = model_requests[-1]
        checks["generate-anthropic-selection"] = last["model"] == "fixture-messages" and last.get("stream") is True
        if not checks["generate-anthropic-selection"]:
            failures.append("generation did not use the selected Messages provider")

    def http_cases():
        entry("empty", "GET", expect=(200, {"data": []}))
        for method, key in (("GET", ""), ("PUT", "key"), ("DELETE", "key")):
            missing = {"_tag": "SessionNotFoundError", "sessionID": MISSING, "message": f"Session not found: {MISSING}"}
            entry("missing-" + method, method, key, {"value": 1} if method == "PUT" else None, sid=MISSING, expect=(404, missing))
        entry("unauthenticated", "PUT", "Bad", wire="{", sid="bad", auth=None, expect=401)
        bad_session = invalid('Expected a string starting with "ses"\n  at ["sessionID"]', "Params")
        entry("invalid-session-before-key", "PUT", "Bad", wire="{", sid="bad", expect=(400, bad_session))
        entry("no-body", "PUT", "payload", expect=(400, invalid("Expected object")))
        bad_key = invalid('Expected a string matching the RegExp ^[a-z0-9][a-z0-9._-]*$\n  at ["key"]', "Params")
        for key in ("Upper", "_first", "a/b", "a b", "π"):
            entry("invalid-key-" + key, "PUT", key, wire="{", expect=(400, bad_key))
        for label, wire, message in [
            ("empty", "", "Expected object"), ("whitespace", " ", "Expected a valid JSON body"),
            ("malformed", "{", "Expected a valid JSON body"), ("null", "null", "Expected object"),
            ("array", "[]", "Expected object"), ("missing", "{}", 'Missing key\n  at ["value"]'),
            ("nonfinite", '{"value":1e400}', 'Expected JSON value\n  at ["value"]'),
        ]:
            entry("payload-" + label, "PUT", "payload", wire=wire, expect=(400, invalid(message)))
        entry("unsupported-media", "PUT", "media", {"value": 5}, media="text/plain", expect=(415, "Unsupported content-type: text/plain"))
        entry("no-content-type", "PUT", "z", {"value": [True, None, "π"], "extra": 1}, media=None, expect=(204, None))
        entry("null-entry", "PUT", "a", {"value": None}, expect=(204, None))
        entry("numeric-rounding", "PUT", "n", wire='{"value":[9007199254740995,-0]}', expect=(204, None))
        listed = [{"key": "a", "value": None}, {"key": "n", "value": [9007199254740996, 0]}, {"key": "z", "value": [True, None, "π"]}]
        entry("sorted-list", "GET", expect=(200, {"data": listed}))
        for label, key in (("delete", "a"), ("delete-repeated", "a"), ("delete-missing", "unknown")):
            entry(label, "DELETE", key, expect=(204, None))
        entry("deleted-list", "GET", expect=(200, {"data": listed[1:]}))
        entry("size-at-limit", "PUT", "large", {"value": "π" * (LIMIT // 2 - 1)}, expect=(204, None))
        for label, value, actual in (("multibyte", "π" * (LIMIT // 2), LIMIT + 2),
                                     ("escaped", '"' * (LIMIT // 2), LIMIT + 2),
                                     ("ascii", "a" * (LIMIT - 1), LIMIT + 1)):
            oversized = {"_tag": "InstructionEntryValueTooLargeError", "actualBytes": actual, "maxBytes": LIMIT,
                         "message": f"Instruction entry value is {actual} bytes; the limit is {LIMIT} bytes"}
            entry("size-over-" + label, "PUT", "large", {"value": value}, expect=(413, oversized))
        entry("size-ignores-whitespace", "PUT", "large", wire='{"value":' + " " * LIMIT + "0}", expect=(204, None))

    def import_history(label, sid, title, model, directory, messages):
        info = {"id": sid, "title": title, "location": {"directory": str(directory)}, "model": model,
                "projectID": "fixture", "cost": 0, "tokens": {"input": 0, "output": 0, "reasoning": 0,
                                                               "cache": {"read": 0, "write": 0}},
                "time": {"created": 1_730_000_000_000, "updated": 1_730_000_000_000}}
        call("create-" + label, "POST", "/api/experimental/session/import", {"info": info, "messages": messages,
                                                                           "location": info["location"]}, expect=200)

    def replay_checkpoint():
        sid = "ses_replay_checkpoint"
        path = SESSION.format(sid)
        model = {"providerID": "fixture", "id": "scripted"}

        def row(label, kind, **fields):
            return {"id": "msg_replay_" + label, "type": kind, "time": {"created": 1_730_000_000_000}, **fields}

        retained = row("retained", "user", text="Keep this question.")
        answer = row("answer", "assistant", agent="build", model=model, content=[{"type": "text", "text": "Keep this answer."}])
        answer["time"]["completed"] = answer["time"]["created"] + 1
        summary = row("summary", "compaction", status="completed", reason="manual", summary="Existing summary.", metadata={
            "keepID": retained["id"],
            "subagents": [{"id": "ses_replay_child", "agent": "explore", "status": "running", "title": "Review the fixture"}],
            "background": [{"kind": "shell", "sessionID": sid, "shellID": "sh_fixture", "command": "echo  test"}],
        })
        native = row("provider", "compaction", status="completed", reason="manual", model={**model, "id": "alternate"},
                     summary="Unreplayable provider summary", native={"messages": []})
        messages = [row("old", "user", text="This older input must be omitted."), retained, answer, summary,
                    row("superseded", "system", text="Expired setup note.", description="Old setup"), native,
                    row("tail", "user", text="Newer retained input."),
                    row("current", "system", text="Current setup note.", description="Current setup")]
        import_history("checkpoint-replay", sid, "Checkpoint replay", model, workspace, messages)
        expected = (
            "<summary>\nExisting summary.\n</summary>",
            "<recent-context>\n[User]: Keep this question.\n\n[Assistant]: Keep this answer.\n</recent-context>",
            "<subagents>\n- ses_replay_child (explore, running): Review the fixture\n</subagents>",
            "<background-work>\n- shell (sh_fixture): echo test\n</background-work>",
        )

        def verify(label, request):
            user = "\n".join(message_text(item) for item in request["messages"] if item["role"] == "user")
            model_text = "\n".join(message_text(item) for item in request["messages"])
            checkpoint = re.findall(r"<conversation-checkpoint>(.*?)</conversation-checkpoint>", user, re.S)
            checks[label] = {"summary-and-retained-work": len(checkpoint) == 1 and all(text in checkpoint[0] for text in expected),
                             "new-input": "Newer retained input." in user and "Continue the fixture." in user,
                             "checkpoint-bounds": all(text not in model_text for text in (
                                 "This older input must be omitted.", "Expired setup note.", "Unreplayable provider summary")),
                             "current-system": "Current setup note." in model_text}
            if not all(checks[label].values()):
                failures.append(f"{label}: {checks[label]!r}")
            checks[label]["checkpoint-text"] = checkpoint

        before = data(call("checkpoint-before-history", "GET", path + "/message?order=asc", expect=200))
        call("checkpoint-generate", "POST", path + "/generate", {"prompt": "Continue the fixture."}, expect=200)
        verify("checkpoint-generate", model_requests[-1])
        after = data(call("checkpoint-after-history", "GET", path + "/message?order=asc", expect=200))
        if before != after:
            failures.append("Buffered generation rewrote an imported checkpoint")
        call("checkpoint-prompt", "POST", path + "/prompt", {"id": "msg_replay_followup", "text": "Continue the fixture."}, expect=200)
        call("checkpoint-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
        verify("checkpoint-prompt", model_requests[-1])

    def compact_cases(stream):
        sid = "ses_manual_compaction_fixture"
        create(sid)
        path = SESSION.format(sid)
        wait_path = f"/api/experimental/session/{sid}/wait"
        history_path = path + "/message?order=asc"
        call("compact-invalid-payload", "POST", path + "/compact", {"delivery": "invalid"}, expect=400)
        call("compact-unauthorized", "POST", path + "/compact", {}, auth=None, expect=401)
        call("compact-missing-session", "POST", SESSION.format(MISSING) + "/compact", {}, expect=404)
        previous = len(model_requests)
        empty_id, summary_id = "msg_compaction_empty", "msg_compaction_summary"
        call("compact-empty-receipt", "POST", path + "/compact", {"id": empty_id}, expect=200)
        call("compact-empty-wait", "POST", wait_path, expect=(204, None))
        empty_history = data(call("compact-empty-history", "GET", history_path, expect=200))
        empty_row = next(row for row in empty_history if row["id"] == empty_id)
        empty_error = {"type": "compaction.unavailable", "message": "Nothing to compact yet"}
        checks["compact-empty"] = {
            "checkpoint": empty_row["status"] == "failed" and empty_row["error"] == empty_error and "summary" not in empty_row,
            "no-provider-request": len(model_requests) == previous,
        }
        call("compact-id-conflict", "POST", path + "/compact", {"id": empty_id}, expect=(409, {
            "_tag": "ConflictError", "message": "Compaction input ID conflicts with an existing durable record: " + empty_id,
            "resource": empty_id,
        }))

        first_id, held_id = "msg_compaction_first", "msg_compaction_held"
        put("compact-initial-entry", "compaction", "Initial manual compaction instructions.", sid=sid)
        call("compact-first-prompt", "POST", path + "/prompt", {"id": first_id, "text": "Earlier exercise."}, expect=200)
        call("compact-first-wait", "POST", wait_path, expect=(204, None))
        call("compact-held-prompt", "POST", path + "/prompt", {"id": held_id, "text": "Hold before compaction."}, expect=200)
        if not held.wait(8):
            raise ValueError("the regular provider request did not start")
        try:
            put("compact-pending-entry", "compaction", "Pending manual compaction instructions.", sid=sid)
            receipt = data(call("compact-pending-receipt", "POST", path + "/compact",
                                {"id": summary_id, "delivery": "queue"}, expect=200))
            different = data(call("compact-coalesced-receipt", "POST", path + "/compact",
                                  {"id": "msg_compaction_other"}, expect=200))
            pending = data(call("compact-inbox-receipt", "GET", path + "/inbox", expect=200))
        finally:
            release.set()
        call("compact-completed-wait", "POST", wait_path, expect=(204, None))
        items = data(call("compact-completed-history", "GET", history_path, expect=200))
        checkpoint = next(row for row in items if row["id"] == summary_id)
        window = data(call("compact-context", "GET", path + "/context", expect=200))
        events = [event for event in drain("compaction", stream) if event.get("data", {}).get("sessionID") == sid]
        start, = [event for event in events if event["type"] == "session.compaction.started" and event["data"]["inputID"] == summary_id]
        end, = [event for event in events if event["type"] == "session.compaction.ended"]
        event_types = [event["type"] for event in events if event["created"] >= start["created"]]
        requests = model_requests[previous:]
        call("compact-followup-prompt", "POST", path + "/prompt",
             {"id": "msg_compaction_followup", "text": "Continue from the checkpoint."}, expect=200)
        call("compact-followup-wait", "POST", wait_path, expect=(204, None))
        replay = "\n".join(message_text(item) for item in model_requests[-1]["messages"])
        summary_request = "\n".join(message_text(item) for item in requests[-2]["messages"])
        usage = {"input": 200, "output": 8, "reasoning": 0, "cache": {"read": 0, "write": 0}}
        checks["compact-completed"] = {
            "receipt": receipt == different and pending == [receipt] and receipt["id"] == summary_id
                       and receipt["delivery"] == "queue" and receipt["payload"] == {} and receipt["type"] == "compaction",
            "checkpoint": checkpoint["status"] == "completed" and checkpoint["summary"] == COMPACTION_SUMMARY
                          and checkpoint["reason"] == "manual" and checkpoint["metadata"]["keepID"] == held_id
                          and checkpoint["tokens"] == usage and checkpoint["cost"] == 0,
            "context": window[0]["id"] == summary_id and window[0]["metadata"]["recent"] ==
                       "[User]: Hold before compaction.\n\n[Assistant]: Fixture response.",
            "event": end["location"] == start["location"] == {"directory": str(workspace)} and
                     end["data"]["text"] == COMPACTION_SUMMARY and end["data"]["tokens"] == usage and
                     end["metadata"] == {"keepID": held_id} and end["durable"]["seq"] == start["durable"]["seq"] + 3 and
                     event_types.count("session.compaction.delta") == 2,
            "model-retry": len(requests) == 4 and "<template>" in message_text(requests[-2]["messages"][-1]) and
                           "<template>" in message_text(requests[-1]["messages"][-2]),
            "instructions": "Initial manual compaction instructions." in summary_request and
                            "Pending manual compaction instructions." not in summary_request and
                            "Pending manual compaction instructions." in replay,
            "replay": COMPACTION_SUMMARY in replay and "[User]: Hold before compaction." in replay
                      and "Earlier exercise." not in replay and "Continue from the checkpoint." in replay,
        }
        for label in ("compact-empty", "compact-completed"):
            for name, result in checks[label].items():
                if not result:
                    failures.append(f"{label}: {name} did not match")

    def sized_compactions():
        png = ("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8"
               "/x8AAwMCAO+aYZ0AAAAASUVORK5CYII=")
        for case in ("overflow", "payload", "planned", "impossible"):
            sid = "ses_compaction_sized_" + case
            message_id = "msg_compaction_sized_" + case
            path = SESSION.format(sid)
            model = {"providerID": "fixture", "id": "sized-tight" if case in ("planned", "impossible") else "sized"}
            marker = "Sized compaction " + case

            def row(label, kind, **fields):
                return {"id": message_id + "_" + label, "type": kind, "time": {"created": 1_730_000_000_000}, **fields}

            previous = "Earlier checkpoint." + (" x" * 20000 if case == "impossible" else "")
            if case == "planned":
                previous += "\n" + marker
            checkpoint = row("previous", "compaction", status="completed", reason="manual", summary=previous)
            latest = row("latest", "user", text=marker)
            if case == "payload":
                latest["files"] = [{"data": png, "name": "pixel.png", "mime": "image/png", "source": {"type": "inline"}}]
            if case == "overflow":
                latest["text"] += ". Keep the start. " + "x" * 12000 + " Keep the end."
            old = row("older", "user", text="Keep the start. " + "x" * 35000 + " Keep the end.")
            messages = [checkpoint, old, latest] if case == "planned" else [checkpoint, latest]
            if case == "payload":
                tool = {"type": "tool", "id": "call_sized", "name": "read", "time": latest["time"],
                        "state": {"status": "completed", "input": {"filePath": "result.png"}, "content": [
                            {"type": "file", "uri": "data:image/png;base64," + png, "mime": "image/png", "name": "result.png"},
                            {"type": "text", "text": "Result text must survive."},
                        ]}}
                answer = row("tool-result", "assistant", agent="build", model=model, content=[tool])
                answer["time"]["completed"] = answer["time"]["created"] + 1
                messages.append(answer)
            import_history("compaction-sized-" + case, sid, sid, model, workspace, messages)
            offset = len(model_requests)
            call(case + "-compact-receipt", "POST", path + "/compact", {"id": message_id}, expect=200)
            call(case + "-compact-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
            history = data(call(case + "-compact-history", "GET", path + "/message?order=asc", expect=200))
            result = next(item for item in history if item["id"] == message_id)
            attempts = model_requests[offset:]
            model_input = ["\n".join(message_text(item) for item in request["messages"][:-1]) for request in attempts]
            proof = checks["compaction-sized-" + case] = {
                "preserved-checkpoint": all("<summary>\nEarlier checkpoint." in text for text in model_input),
            }
            if case != "planned":
                proof["preserved-latest-exchange"] = all(marker in text for text in model_input)
            if case == "impossible":
                context = data(call(case + "-compact-context-history", "GET", path + "/context", expect=200))
                proof.update(attempts=1 <= len(attempts) <= 2, failed=result["status"] == "failed" and
                             result["error"]["type"] == "compaction.failed",
                             previous=context[0]["id"] == checkpoint["id"] and context[0]["summary"] == previous)
            else:
                proof.update(attempts=len(attempts) == (1 if case == "planned" else 2), completed=result["status"] == "completed" and
                             result["summary"] == COMPACTION_SUMMARY and result["tokens"]["input"] == 100)
                if case == "overflow" and model_input:
                    proof["flattened-retry"] = "[User]: " + marker in model_input[-1] and "Keep the start." in model_input[-1] and "Keep the end." in model_input[-1]
                if case == "planned" and model_input:
                    proof["clipped-transcript"] = ("Keep the start." in model_input[-1] and "Keep the end." in model_input[-1]
                                                   and "characters omitted" in model_input[-1])
                    context = data(call(case + "-compact-context-history", "GET", path + "/context", expect=200))
                    proof["preserved-latest-exchange"] = context[0]["metadata"] == {
                        "keepID": latest["id"], "recent": "[User]: " + marker,
                    }
                if case == "payload" and attempts:
                    proof["omitted-image"] = ("image_url" in json.dumps(attempts[0]["messages"])
                                              and "[image/png omitted]" in model_input[-1] and
                                              "image_url" not in json.dumps(attempts[-1]["messages"]) and png not in model_input[-1]
                                              and "[Attached image/png: result.png]" in model_input[-1]
                                              and "Result text must survive." in model_input[-1])
            if not all(proof.values()):
                failures.append(f"compaction-sized-{case}: {proof!r}")

    def automatic_compactions(stream):
        for case in ("due", "disabled", "below-ceiling", "rejected"):
            sid = "ses_automatic_compaction_" + case.replace("-", "_")
            directory = workspace / sid
            directory.mkdir()
            settings = {"auto": case != "disabled", "background": False, "keep": {"tokens": 0}}
            if case == "below-ceiling":
                settings["buffer"] = "10%"
            (directory / "opencode.json").write_text(json.dumps({"compaction": settings}))
            path = SESSION.format(sid)
            prompt = "Check the automatic checkpoint."
            model = {"providerID": "fixture", "id": "sized"}
            clock = 1_730_000_000_000
            intro = "Automatic compaction seed " + case
            messages = [
                {"id": "msg_" + sid + "_user", "type": "user", "text": intro, "time": {"created": clock}},
                {"id": "msg_" + sid + "_reply", "type": "assistant", "agent": "build", "model": model,
                 "time": {"created": clock, "completed": clock + 1}, "content": [{"type": "text", "text": "Seed reply."}],
                 "tokens": {"input": 100, "output": 4, "reasoning": 0, "cache": {"read": 22000, "write": 0}}, "cost": 0},
            ]
            import_history("automatic-" + case, sid, sid, model, directory, messages)
            offset = len(model_requests)
            input_id = "msg_" + sid + "_next"
            call("automatic-" + case + "-prompt", "POST", path + "/prompt", {"id": input_id, "text": prompt}, expect=200)
            call("automatic-" + case + "-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
            history = data(call("automatic-" + case + "-history", "GET", path + "/message?order=asc", expect=200))
            checkpoints = [row for row in history if row["type"] == "compaction"]
            trace = [event for event in drain("automatic-" + case, stream) if event.get("data", {}).get("sessionID") == sid]
            started = [event for event in trace if event["type"] == "session.compaction.started"]
            attempts = model_requests[offset:]
            model_input = ["\n".join(message_text(item) for item in request["messages"]) for request in attempts]
            proof = checks["automatic-" + case] = {}
            if case in ("due", "rejected"):
                proof.update(delivery_before_compaction=bool(started) and any(
                    event["type"] == "session.inbox.delivered" and event["data"]["inboxID"] == input_id
                    for event in trace[:trace.index(started[0])]),
                    started=len(started) == 1 and started[0]["data"] == {"sessionID": sid, "reason": "auto"} and
                    started[0]["location"] == {"directory": str(directory)},
                    summary_request=bool(model_input) and "<template>" in model_input[0] and intro in model_input[0])
            if case == "due":
                context = data(call("automatic-due-context-history", "GET", path + "/context", expect=200))
                proof.update(completed=len(checkpoints) == 1 and checkpoints[0]["status"] == "completed" and
                             checkpoints[0]["summary"] == COMPACTION_SUMMARY and checkpoints[0]["reason"] == "auto" and
                             not checkpoints[0].get("metadata", {}).get("keepID") and context[0]["id"] == checkpoints[0]["id"],
                             replay=len(model_input) == 2 and COMPACTION_SUMMARY in model_input[-1] and intro not in model_input[-1])
            elif case == "rejected":
                failed = [event for event in trace if event["type"] == "session.compaction.failed"]
                proof.update(failed=len(checkpoints) == 1 and checkpoints[0]["status"] == "failed" and
                             history[-1]["outcome"] == "failed" and len(failed) == 1 and
                             "inputID" not in failed[0]["data"] and failed[0]["data"]["error"]["type"] == "compaction.failed",
                             no_primary=len(model_input) == 2 and all(event["type"] != "session.step.started" for event in trace))
            else:
                proof.update(skipped=not checkpoints and not started and history[-1]["outcome"] == "succeeded",
                             direct=len(model_input) == 1 and prompt in model_input[0] and intro in model_input[0])
            if not all(proof.values()):
                failures.append(f"automatic-{case}: {proof!r}")

    def compact_during_tool_turn(stream):
        sid = "ses_automatic_tool_compaction"
        directory = workspace / sid
        directory.mkdir()
        (directory / "opencode.json").write_text(json.dumps({"compaction": {"background": False}}))
        model = {"providerID": "fixture", "id": "sized"}
        import_history("automatic-tool", sid, sid, model, directory, [])
        offset = len(model_requests)
        call("automatic-tool-prompt", "POST", SESSION.format(sid) + "/prompt",
             {"id": "msg_automatic_tool_compaction", "text": COMPACTION_TOOL_PROMPT}, expect=200)
        call("automatic-tool-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
        trace = [event for event in drain("automatic-tool", stream) if event.get("data", {}).get("sessionID") == sid]
        relevant = {"session.step.started", "session.tool.success", "session.step.ended",
                    "session.compaction.started", "session.compaction.ended", "session.execution.succeeded"}
        order = [event["type"] for event in trace if event["type"] in relevant]
        model_input = ["\n".join(message_text(item) for item in request["messages"]) for request in model_requests[offset:]]
        proof = checks["automatic-tool"] = {
            "order": order == ["session.step.started", "session.tool.success", "session.step.ended",
                               "session.compaction.started", "session.compaction.ended",
                               "session.step.started", "session.step.ended", "session.execution.succeeded"],
            "tool-result-in-summary": len(model_input) == 3 and COMPACTION_TOOL_RESULT in model_input[1] and "<template>" in model_input[1],
            "continuation-replays-summary": len(model_input) == 3 and COMPACTION_SUMMARY in model_input[-1],
        }
        if not all(proof.values()):
            failures.append(f"automatic-tool: {proof!r}, events={order!r}")

    def primary_overflow_cases(stream):
        events = {"session.compaction.started", "session.compaction.ended", "session.step.started",
                  "session.step.failed", "session.step.ended", "session.execution.succeeded", "session.execution.failed"}
        for case in ("recover", "repeat", "disabled"):
            sid = "ses_primary_overflow_" + case
            directory = workspace / sid
            directory.mkdir()
            settings = {"auto": case != "disabled", "background": False}
            (directory / "opencode.json").write_text(json.dumps({"compaction": settings}))
            model = {"providerID": "fixture", "id": "sized"}
            clock = 1_730_000_000_000
            messages = [
                {"id": "msg_" + sid + "_user", "type": "user", "text": "Primary overflow seed.", "time": {"created": clock}},
                {"id": "msg_" + sid + "_reply", "type": "assistant", "agent": "build", "model": model,
                 "time": {"created": clock, "completed": clock + 1}, "content": [{"type": "text", "text": "Seed reply."}]},
            ]
            import_history("primary-overflow-" + case, sid, sid, model, directory, messages)
            offset = len(model_requests)
            path = SESSION.format(sid)
            call("overflow-" + case + "-prompt", "POST", path + "/prompt",
                 {"id": "msg_overflow_" + case, "text": OVERFLOW_PROMPT + case}, expect=200)
            call("overflow-" + case + "-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
            history = data(call("overflow-" + case + "-history", "GET", path + "/message?order=asc", expect=200))
            trace = [event for event in drain("overflow-" + case, stream) if event.get("data", {}).get("sessionID") == sid]
            order = [event["type"] for event in trace if event["type"] in events]
            recent = history[len(messages):]
            attempts = ["\n".join(message_text(item) for item in request["messages"]) for request in model_requests[offset:]]
            tail = ["session.step.started", "session.step.ended", "session.execution.succeeded"] if case == "recover" else [
                "session.step.started", "session.step.failed", "session.execution.failed",
            ]
            proof = checks["primary-overflow-" + case] = {
                "event-order": order == (["session.compaction.started", "session.compaction.ended"] if case != "disabled" else []) + tail,
                "history": [row["type"] for row in recent] == (
                    ["user", "compaction", "assistant", "idle"] if case != "disabled" else ["user", "assistant", "idle"]),
                "one-retry": len(attempts) == (3 if case != "disabled" else 1),
            }
            if case != "disabled":
                proof.update(text_compaction=len(attempts) > 1 and "[User]: Primary overflow seed." in attempts[1] and "<template>" in attempts[1],
                             replay=len(attempts) == 3 and COMPACTION_SUMMARY in attempts[2] and OVERFLOW_PROMPT + case in attempts[2])
            if not all(proof.values()):
                failures.append(f"primary-overflow-{case}: {proof!r}, events={order!r}")

    def native_checkpoint_cases(stream):
        sid = "ses_native_responses_fixture"
        path = SESSION.format(sid)
        wait_path = f"/api/experimental/session/{sid}/wait"
        model = {"providerID": "fixture-responses", "id": "gpt-5.4-mini", "variant": "default"}
        png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aYZ0AAAAASUVORK5CYII="

        def row(label, kind, **fields):
            return {"id": "msg_native_" + label, "type": kind, "time": {"created": 1_730_000_000_000}, **fields}

        user = row("seed", "user", text="First real user.", files=[
            {"data": png, "name": "pixel.png", "mime": "image/png", "source": {"type": "inline"}},
        ])
        synthetic = row("synthetic_seed", "synthetic", text="Synthetic input excluded from the retained window.")
        import_history("native-responses", sid, sid, model, workspace, [user, synthetic])
        offset = len(model_requests)
        call("native-tool-prompt", "POST", path + "/prompt",
             {"id": "msg_native_responses_prompt", "text": NATIVE_TOOL_PROMPT}, expect=200)
        call("native-tool-wait", "POST", wait_path, expect=(204, None))
        primary = model_requests[offset:]

        def compact(label):
            mid = "msg_native_" + label
            call(label + "-native-receipt", "POST", path + "/compact", {"id": mid}, expect=200)
            call(label + "-native-wait", "POST", wait_path, expect=(204, None))
            history = data(call(label + "-native-history", "GET", path + "/message?order=asc", expect=200))
            return next(item for item in history if item["id"] == mid)

        first = compact("first")
        window = first["native"]["messages"]
        checkpoint = window[-1]["content"][0]
        first_trigger = model_requests[-1]["input"]
        before = len(model_requests)
        empty = compact("empty")
        no_provider = len(model_requests) == before
        call("native-generate", "POST", path + "/generate", {"prompt": "Continue from native state."}, expect=200)
        replay = model_requests[-1]["input"]
        call("native-followup-prompt", "POST", path + "/prompt",
             {"id": "msg_native_followup", "text": "Another native user."}, expect=200)
        call("native-followup-wait", "POST", wait_path, expect=(204, None))
        second = compact("second")
        repeated = second["native"]["messages"]
        call("native-throttle-prompt", "POST", path + "/prompt",
             {"id": "msg_native_throttle", "text": "Native compaction throttle."}, expect=200)
        call("native-throttle-wait", "POST", wait_path, expect=(204, None))
        before = len(model_requests)
        failed = compact("throttled")
        prior = data(call("native-after-failure-history", "GET", path + "/context", expect=200))
        failures_stay_local = len(model_requests) == before + 1 and prior[0]["id"] == second["id"]
        call("native-invalid-output-prompt", "POST", path + "/prompt",
             {"id": "msg_invalid_native_output", "text": "Invalid native compaction output."}, expect=200)
        call("native-invalid-output-wait", "POST", wait_path, expect=(204, None))
        invalid_output = compact("invalid_output")
        after_invalid = data(call("native-after-invalid-history", "GET", path + "/context", expect=200))
        call("native-model-switch", "POST", path + "/model", {"model": {**model, "id": "other"}}, expect=(204, None))
        call("native-other-model-generate", "POST", path + "/generate", {"prompt": "Use the original history."}, expect=200)
        reexpanded = model_requests[-1]["input"]
        ended = [event for event in drain("native-checkpoint", stream) if event["type"] == "session.compaction.ended"
                 and event["data"]["sessionID"] == sid]
        checks["native-responses"] = {
            "tool-round-trip": len(primary) == 2 and any(item["type"] == "function_call_output" and
                               "Native Responses tool result." in item["output"] for item in primary[-1]["input"]),
            "native-trigger": first_trigger[-1] == {"type": "compaction_trigger"} and
                              "Synthetic input excluded" in json.dumps(first_trigger),
            "checkpoint": first["summary"] == "" and first["model"] == model and first["tokens"] ==
                          {"input": 20, "output": 5, "reasoning": 0, "cache": {"read": 2, "write": 0}} and
                          [item.get("id") for item in window[:-1]] == [user["id"], "msg_native_responses_prompt"] and
                          checkpoint["type"] == "compaction" and checkpoint["provider"] == model["providerID"] and
                          png in json.dumps(window[:-1]) and "Synthetic input excluded" not in json.dumps(window),
            "event": [event["data"]["native"] for event in ended] == [first["native"], second["native"]] and
                     all(event["data"]["text"] == "" for event in ended),
            "repeat": repeated[:-1] == window[:-1] + [
                {"id": "msg_native_followup", "role": "user", "content": [{"type": "text", "text": "Another native user."}]},
            ] and checkpoint["encrypted"] not in json.dumps(repeated),
            "same-model-replay": any(item["type"] == "compaction" and item["id"] == checkpoint["id"] and
                                     item["encrypted_content"] == checkpoint["encrypted"] for item in replay),
            "other-model-replay": all(item["type"] != "compaction" for item in reexpanded) and
                                  "First real user." in json.dumps(reexpanded) and "Synthetic input excluded" in json.dumps(reexpanded),
            "empty": no_provider and empty["error"]["type"] == "compaction.unavailable",
            "failed": failures_stay_local and failed["error"]["type"] == "provider.rate-limit",
            "duplicate-checkpoint": after_invalid[0]["id"] == second["id"] and
                                    invalid_output["error"]["type"] == "provider.invalid-output",
        }

        malformed = row("malformed", "compaction", status="completed", reason="manual", model=model, summary="",
                        native={"messages": [{"role": "assistant", "content": [{"type": "bad-part"}]}]})
        original = row("invalid_window_user", "user", text="Original input before malformed window.")
        corrupt_id = "ses_native_window_malformed"
        import_history("native-malformed", corrupt_id, corrupt_id, model, workspace, [original, malformed])
        call("native-invalid-window-generate", "POST", SESSION.format(corrupt_id) + "/generate",
             {"prompt": "Recover the original context."}, expect=200)
        checks["native-responses"]["unreadable-checkpoint"] = (
            "Original input before malformed window." in json.dumps(model_requests[-1]["input"]) and
            all(item["type"] != "compaction" for item in model_requests[-1]["input"]))
        for label, valid in checks["native-responses"].items():
            if not valid:
                failures.append(f"native-responses: {label} did not match")

    def endpoint_compaction_cases():
        sid = ENDPOINT_SESSION
        path = SESSION.format(sid)
        waiting = f"/api/experimental/session/{sid}/wait"
        model = {"providerID": "fixture-xai", "id": "grok-4-1-fast", "variant": "default"}
        user = {"id": "msg_native_endpoint_seed", "type": "user", "text": ENDPOINT_ORIGINAL, "time": {"created": 1_730_000_000_000}}
        import_history("native-endpoint", sid, sid, model, workspace, [user])

        def compact(label):
            mid = "msg_native_endpoint_" + label
            offset = len(model_requests)
            call(label + "-endpoint-receipt", "POST", path + "/compact", {"id": mid}, expect=200)
            call(label + "-endpoint-wait", "POST", waiting, expect=(204, None))
            history = data(call(label + "-endpoint-history", "GET", path + "/message?order=asc", expect=200))
            checkpoint = next(item for item in history if item["id"] == mid)
            return checkpoint, model_requests[offset:]

        first, requests = compact("initial")
        proof = checks["native-endpoint"] = {
            "standalone-body": len(requests) == 1 and requests[0]["tools"] and any(
                item.get("role") == "user" and message_text(item) == ENDPOINT_ORIGINAL for item in requests[0]["input"])
                and all(field not in requests[0] for field in ("stream", "store", "tool_choice", "max_output_tokens"))
                and all(item["type"] != "compaction_trigger" for item in requests[0]["input"]),
            "completed": first["status"] == "completed",
        }
        if not proof["completed"]:
            raise ValueError(f"standalone checkpoint did not complete: {first!r}")
        window = first["native"]["messages"]
        checkpoint = window[-1]["content"][0]
        proof.update(replacement=[row["role"] for row in window] == ["user", "assistant", "assistant", "assistant"] and
                     window[0]["content"][0]["text"] == ENDPOINT_RETAINED and ENDPOINT_ORIGINAL not in json.dumps(window) and
                     checkpoint["provider"] == model["providerID"] and first["model"] == model,
                     usage=first["tokens"] == {"input": 27, "output": 6, "reasoning": 3, "cache": {"read": 4, "write": 0}})
        call("endpoint-generate", "POST", path + "/generate", {"prompt": "Continue after endpoint compaction."}, expect=200)
        replay = model_requests[-1]["input"]
        retained = next((item for item in replay if item.get("id") == "endpoint_user"), {})
        reasoning = [item for item in replay if item["type"] == "reasoning"]
        proof.update(replay=retained.get("content") == [
            {"type": "input_text", "text": ENDPOINT_RETAINED},
            {"type": "input_image", "image_url": "https://example.invalid/fixture.png", "detail": "low"},
            {"type": "input_file", "filename": "fixture.pdf", "file_data": "data:application/pdf;base64,JVBERg=="},
        ] and {"type": "compaction", "id": checkpoint["id"], "encrypted_content": checkpoint["encrypted"]} in replay and
            any(item.get("id") == "endpoint_assistant" and item.get("phase") == "final_answer" for item in replay) and
            all(text not in json.dumps(replay) for text in (ENDPOINT_ORIGINAL, "retired instructions")),
            reasoning=reasoning == [{"type": "reasoning", "id": "endpoint_reasoning", "encrypted_content": "reasoning-ciphertext",
                                     "summary": [{"type": "summary_text", "text": "First note."},
                                                 {"type": "summary_text", "text": "Second note."}]}])
        call("endpoint-overflow-prompt", "POST", path + "/prompt", {"text": ENDPOINT_OVERFLOW}, expect=200)
        call("endpoint-overflow-wait", "POST", waiting, expect=(204, None))
        offset = len(model_requests)
        call("endpoint-after-overflow-prompt", "POST", path + "/prompt", {"text": "Continue after automatic compaction."}, expect=200)
        call("endpoint-after-overflow-wait", "POST", waiting, expect=(204, None))
        second = data(call("endpoint-automatic-history", "GET", path + "/context", expect=200))[0]
        requests = model_requests[offset:]
        proof["automatic"] = (second.get("reason") == "auto" and second["status"] == "completed" and len(requests) == 2 and
                              "stream" not in requests[0] and checkpoint["encrypted"] in json.dumps(requests[0]) and
                              second["native"]["messages"][:-1] == window[:-1] and checkpoint["encrypted"] not in json.dumps(second) and
                              second["native"]["messages"][-1]["content"][0]["encrypted"] in json.dumps(requests[1]))
        call("invalid-endpoint-prompt", "POST", path + "/prompt", {"text": ENDPOINT_INVALID}, expect=200)
        call("invalid-endpoint-prompt-wait", "POST", waiting, expect=(204, None))
        invalid, requests = compact("invalid")
        current = data(call("endpoint-after-invalid-history", "GET", path + "/context", expect=200))
        proof["invalid"] = invalid["status"] == "failed" and invalid["error"]["type"] == "provider.invalid-output" and (
            len(requests) == 1 and current[0]["id"] == second["id"])
        if not all(proof.values()):
            failures.append(f"native-endpoint: {proof!r}")
        return current[0]["native"]["messages"][-1]["content"][0]["encrypted"]

    def background_compaction_cases(stream):
        for case in ("held", "stale", "disabled"):
            summary_started.clear()
            summary_release.clear()
            sid = "ses_background_compaction_" + case
            path = SESSION.format(sid)
            waiting = f"/api/experimental/session/{sid}/wait"
            model = {"providerID": "fixture", "id": "sized"}
            location = workspace
            if case == "disabled":
                location = workspace / sid
                location.mkdir()
                (location / "opencode.json").write_text(json.dumps({"compaction": {"background": False}}))
            import_history("background-" + case, sid, sid, model, location, [])
            offset = len(model_requests)
            call(case + "-background-seed-prompt", "POST", path + "/prompt",
                 {"id": "msg_background_" + case, "text": BACKGROUND_SEED}, expect=200)
            try:
                call(case + "-background-seed-wait", "POST", waiting, expect=(204, None))
                if case != "disabled" and not summary_started.wait(7):
                    raise ValueError(f"{case}: no background summary request")
                before = data(call(case + "-background-before-history", "GET", path + "/context", expect=200))
                anchor = next(row["id"] for row in before if row["type"] == "assistant")
                prompt = "New tail. " + "x" * 33000 if case == "stale" else "Continue the background compaction fixture."
                call(case + "-background-followup-prompt", "POST", path + "/prompt", {"text": prompt}, expect=200)
                if case == "held":
                    deadline = time.monotonic() + 10
                    for _ in range(250):
                        event = stream.frame(deadline)
                        if event is not None and event["type"] == "session.compaction.started" and event["data"]["sessionID"] == sid:
                            break
                    else:
                        raise ValueError("the automatic compaction did not adopt the pending summary")
                    running = data(call(case + "-background-running-history", "GET", path + "/message?order=asc", expect=200))
                    present = any(row["type"] == "compaction" and row["status"] == "running" for row in running)
                else:
                    # The replacement must finish without waiting for the old provider call.
                    call(case + "-background-unblocked-wait", "POST", waiting, expect=(204, None))
                    present = True
            finally:
                summary_release.set()
            call(case + "-background-final-wait", "POST", waiting, expect=(204, None))
            context = data(call(case + "-background-final-history", "GET", path + "/context", expect=200))
            checkpoint = context[0]
            requests = model_requests[offset:]
            attempts = ["\n".join(message_text(item) for item in request["messages"]) for request in requests]
            trace = [event for event in drain("background-" + case, stream) if event.get("data", {}).get("sessionID") == sid]
            proof = checks["background-" + case] = {
                "held-off-transcript": all(row["type"] != "compaction" for row in before) and present,
            }
            if case != "disabled":
                proof.update(prefix=len(attempts) >= 3 and "<template>" in attempts[1] and BACKGROUND_REPLY not in attempts[1],
                             cache_prefix=len(requests) >= 2 and requests[0].get("tools") == requests[1].get("tools") and
                             requests[0]["messages"] == requests[1]["messages"][:-1])
            if case == "held":
                totals = data(call("background-held-detail", "GET", path, expect=200))
                proof.update(one_summary=len(attempts) == 3 and all(event["type"] != "session.compaction.delta" for event in trace),
                             checkpoint=checkpoint["summary"] == BACKGROUND_SUMMARY and checkpoint["metadata"]["keepID"] == anchor and
                             BACKGROUND_REPLY in checkpoint["metadata"]["recent"] and prompt in checkpoint["metadata"]["recent"],
                             once_billed=checkpoint["tokens"]["input"] == 100 and totals["tokens"]["input"] == 22200)
            elif case == "stale":
                proof.update(replaced=len(attempts) == 4 and BACKGROUND_REPLY in attempts[2] and
                             checkpoint["summary"] == COMPACTION_SUMMARY)
            else:
                proof.update(disabled=not summary_started.is_set() and len(attempts) == 3 and BACKGROUND_REPLY in attempts[1] and
                             checkpoint["summary"] == COMPACTION_SUMMARY)
            if not all(proof.values()):
                failures.append(f"background-{case}: {proof!r}")

    def plugin_compaction_cases(stream):
        location = workspace / "Compaction plugin"
        location.mkdir()
        (location / "opencode.json").write_text(json.dumps({
            "plugins": [{"package": str(COMPACTION_PLUGIN)}], "compaction": {"keep": {"tokens": 0}},
        }))
        scope = urlencode({"location[directory]": str(location)})
        deadline = time.monotonic() + 10
        while True:
            call("hook-command-detail", "GET", "/api/command?" + scope, expect=200)
            plugins = data(call("hook-plugin-detail", "GET", "/api/plugin?" + scope, expect=200))
            if any(row.get("id") == "opcode42-compaction-fixture" and row["state"]["status"] == "active" for row in plugins):
                break
            if time.monotonic() >= deadline:
                raise ValueError(f"compaction fixture plugin did not activate: {plugins!r}")
            time.sleep(0.08)
        for case in ("shape", "text", "window", "native"):
            sid = "ses_plugin_compaction_" + case
            path = SESSION.format(sid)
            waiting = f"/api/experimental/session/{sid}/wait"
            model = ({"providerID": "fixture-responses", "id": "gpt-5.4-mini"} if case == "native" else
                     {"providerID": "fixture", "id": "alternate"})
            seed = {"id": "msg_plugin_compaction_seed_" + case, "type": "user", "text": "Original plugin fixture history.",
                    "time": {"created": 1_730_000_000_000}, "metadata": {"fixture": case}}
            import_history("plugin-compaction-" + case, sid, sid, model, location, [seed])
            offset = len(model_requests)
            mid = "msg_plugin_compaction_" + case
            call(case + "-hook-receipt", "POST", path + "/compact", {"id": mid}, expect=200)
            call(case + "-hook-wait", "POST", waiting, expect=(204, None))
            history = data(call(case + "-hook-history", "GET", path + "/message?order=asc", expect=200))
            checkpoint = next(row for row in history if row["id"] == mid)
            events = [event for event in drain("compaction-hook-" + case, stream) if event["data"].get("sessionID") == sid]
            proof = checks["compaction-hook-" + case] = {"completed": checkpoint["status"] == "completed"}
            if case == "shape":
                requests = model_requests[offset:]
                proof.update(attempts=len(requests) == 2,
                             messages=all("Plugin-edited history." in [message_text(row) for row in request["messages"]]
                                          and seed["text"] not in [message_text(row) for row in request["messages"]] for request in requests),
                             system=all(any("Plugin compaction system text." in message_text(row)
                                            for row in request["messages"] if row["role"] == "system") for request in requests),
                             options=all(request.get("max_completion_tokens", request.get("max_tokens")) == 275 for request in requests),
                             tools=all(not request.get("tools") for request in requests),
                             summary=checkpoint.get("summary") == COMPACTION_SUMMARY)
            else:
                (ended,) = [event for event in events if event["type"] == "session.compaction.ended"]
                tokens = {"input": 10, "output": 5, "reasoning": 0, "cache": {"read": 1, "write": 0}}
                expected_native = {
                    "window": {"messages": [{"role": "user", "content": [{"type": "text", "text": "Plugin replacement window."}]}]},
                    "native": {"responseId": "fixture-state"},
                }.get(case)
                totals = data(call(case + "-hook-usage-detail", "GET", path, expect=200))
                cost = 0 if case == "native" else 41e-6
                proof.update(bypassed=len(model_requests) == offset and all(event["type"] != "session.compaction.delta" for event in events),
                             summary=checkpoint.get("summary") == ended["data"]["text"] == PLUGIN_SUMMARY,
                             native=checkpoint.get("native") == ended["data"].get("native") == expected_native,
                             metadata=checkpoint["metadata"] == ended["metadata"] == {"origin": "plugin"},
                             billed=checkpoint["tokens"] == ended["data"]["tokens"] == totals["tokens"] == tokens and
                             all(abs(row["cost"] - cost) < 1e-10 for row in (checkpoint, ended["data"], totals)))
                call(case + "-hook-followup-prompt", "POST", path + "/prompt",
                     {"id": "msg_hook_followup_" + case, "text": "Continue after the plugin checkpoint."}, expect=200)
                call(case + "-hook-followup-wait", "POST", waiting, expect=(204, None))
                previous = model_requests[-1]
                replay = "\n".join(message_text(row) for row in previous.get("messages", previous.get("input", [])))
                proof["replay"] = len(model_requests) == offset + 1 and seed["text"] not in replay and (
                    "Plugin replacement window." in replay and PLUGIN_SUMMARY not in replay if case == "window" else PLUGIN_SUMMARY in replay)
            if not all(proof.values()):
                failures.append(f"compaction-hook-{case}: {proof!r}")

        sid = "ses_plugin_compaction_background"
        path = SESSION.format(sid)
        waiting = f"/api/experimental/session/{sid}/wait"
        import_history("plugin-compaction-background", sid, sid, {"providerID": "fixture", "id": "sized"}, location, [])
        offset = len(model_requests)
        call("hook-background-seed-prompt", "POST", path + "/prompt", {"text": BACKGROUND_SEED}, expect=200)
        call("hook-background-seed-wait", "POST", waiting, expect=(204, None))
        deadline = time.monotonic() + 8
        while True:
            totals = data(call("hook-background-prepared-detail", "GET", path, expect=200))
            if totals["tokens"]["input"] >= 22010 or time.monotonic() >= deadline:
                break
            time.sleep(0.08)
        before = data(call("hook-background-before-history", "GET", path + "/context", expect=200))
        call("hook-background-followup-prompt", "POST", path + "/prompt", {"text": "Continue after the held plugin summary."}, expect=200)
        call("hook-background-final-wait", "POST", waiting, expect=(204, None))
        history = data(call("hook-background-final-history", "GET", path + "/context", expect=200))
        checkpoint = history[0]
        final = data(call("hook-background-final-detail", "GET", path, expect=200))
        proof = checks["compaction-hook-background"] = {
            "prepared": totals["tokens"]["input"] == 22010 and all(row["type"] != "compaction" for row in before),
            "adopted": checkpoint["type"] == "compaction" and checkpoint["reason"] == "auto" and
                       checkpoint["summary"] == PLUGIN_SUMMARY and checkpoint["metadata"]["origin"] == "plugin" and
                       BACKGROUND_REPLY in checkpoint["metadata"]["recent"],
            "billed-once": final["tokens"]["input"] == 22110 and len(model_requests) == offset + 2,
        }
        if not all(proof.values()):
            failures.append(f"compaction-hook-background: {proof!r}")
        return location

    def model_request_cases(location):
        models = (
            ("chat", "fixture", "alternate", "chat/completions"),
            ("messages", "fixture-anthropic", "fixture-messages", "messages"),
            ("responses", "fixture-responses", "gpt-5.4-mini", "responses"),
            ("endpoint", "fixture-xai", "grok-4-1-fast", "responses"),
        )
        for case, provider_id, model_id, route in models:
            sid = "ses_model_request_" + case
            path = SESSION.format(sid)
            model = {"providerID": provider_id, "id": model_id}
            seed = {"id": "msg_model_request_seed_" + case, "type": "user", "text": "Model request hook seed.",
                    "time": {"created": 1_730_000_000_000}}
            import_history("model-request-" + case, sid, sid, model, location, [seed])
            proof = checks["model-request-" + case] = {}

            def observed(offset, kind, expected_route, *, session_id=sid, count=1):
                seen = hook_requests[offset:]
                return len(seen) == count and all(
                    row["path"] == "/v1/model-hook/" + expected_route and
                    row["headers"].get("x-fixture-kind") == kind and
                    row["headers"].get("x-fixture-model") == f"{provider_id}/{model_id}" and
                    bool(row["headers"].get("x-fixture-agent")) and row["headers"].get("x-fixture-base") == "/v1" and
                    row["headers"].get("x-opencode-session-id") == session_id and row["headers"].get("x-session-affinity") == sid and
                    row["headers"].get("x-fixture-scoped") == ("chat" if case == "chat" else None) and
                    "x-session-id" not in row["headers"] for row in seen
                )

            offset = len(hook_requests)
            call(case + "-model-hook-generate", "POST", path + "/generate", {"prompt": "Generate through the model hook."}, expect=200)
            proof["generate"] = observed(offset, "generate", route)
            if case == "chat":
                offset = len(hook_requests)
                call("model-hook-primary-prompt", "POST", path + "/prompt", {"text": "Prompt through the model hook."}, expect=200)
                call("model-hook-primary-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
                proof["primary"] = observed(offset, "primary", route)
            if case != "messages":
                offset = len(hook_requests)
                mid = "msg_model_request_compact_" + case
                call(case + "-model-hook-compact-receipt", "POST", path + "/compact", {"id": mid}, expect=200)
                call(case + "-model-hook-compact-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
                history = data(call(case + "-model-hook-compact-history", "GET", path + "/message?order=asc", expect=200))
                proof["compact"] = any(row["id"] == mid and row["status"] == "completed" for row in history) and observed(
                    offset, "compaction", "responses/compact" if case == "endpoint" else route, count=2 if case == "chat" else 1)
                if case == "chat":
                    proof["retry"] = len({row["headers"].get("x-fixture-request") for row in hook_requests[offset:]}) == 1
                    child = data(call("model-hook-fork-detail", "POST", path + "/fork", {}, expect=200))["id"]
                    fork_offset = len(hook_requests)
                    call("model-hook-fork-generate-detail", "POST", SESSION.format(child) + "/generate",
                         {"prompt": "Generate in a fork."}, expect=200)
                    proof["fork-affinity"] = observed(fork_offset, "generate", route, session_id=child)
            if not all(proof.values()):
                failures.append(f"model-request-{case}: {proof!r}")

    def model_resolve_cases(location):
        sid = "ses_model_resolve_main"
        path = SESSION.format(sid)
        waiting = f"/api/experimental/session/{sid}/wait"
        model = {"providerID": "fixture", "id": "scripted", "variant": "default"}
        routed = {"providerID": "fixture", "id": "hidden-route", "variant": "fast"}
        alternate = {"providerID": "fixture", "id": "alternate", "variant": "default"}

        def compact(sid, label):
            path = SESSION.format(sid)
            mid = "msg_model_route_" + label
            call(label + "-model-route-compact-receipt", "POST", path + "/compact", {"id": mid}, expect=200)
            call(label + "-model-route-compact-wait", "POST", f"/api/experimental/session/{sid}/wait", expect=(204, None))
            history = data(call(label + "-model-route-compact-history", "GET", path + "/message?order=asc", expect=200))
            return next(row for row in history if row["id"] == mid)

        import_history("model-route-main", sid, sid, model, location, [])
        offset, trace_offset = len(model_requests), len(hook_requests)
        call("model-route-tool-prompt", "POST", path + "/prompt", {"id": "msg_model_route_tool", "text": MODEL_RESOLVE_TOOL}, expect=200)
        call("model-route-tool-wait", "POST", waiting, expect=(204, None))
        history = data(call("model-route-primary-history", "GET", path + "/message?order=asc", expect=200))
        detail = data(call("model-route-session-detail", "GET", path, expect=200))
        scope = urlencode({"location[directory]": str(location)})
        picker = data(call("model-route-picker-detail", "GET", "/api/model?" + scope, expect=200))
        visible = {row["id"] for row in picker if row["providerID"] == "fixture"}
        trace = hook_requests[trace_offset:]
        proof = checks["model-resolve"] = {
            "request-models": [request["model"] for request in model_requests[offset:]] == ["routed-wire-model", "alternate"],
            "recorded-models": [row["model"] for row in history if row["type"] == "assistant"] == [routed, alternate],
            "saved-model": detail["model"] == model,
            "hidden-from-picker": "scripted" in visible and "hidden-route" not in visible,
            "variant-overlay": [row["headers"].get("x-fixture-variant") for row in trace] == ["fast", None] and
                               [row["headers"]["x-fixture-model"] for row in trace] == ["fixture/hidden-route", "fixture/alternate"],
        }
        generated = data(call("model-route-generate", "POST", path + "/generate", {"prompt": "Generate on the routed model."}, expect=200))
        proof["generate"] = abs(generated["cost"] - 216e-6) < 1e-10 and model_requests[-1]["model"] == "routed-wire-model" and (
            hook_requests[-1]["headers"].get("x-fixture-variant") == "fast")
        checkpoint = compact(sid, "manual")
        proof["compaction"] = checkpoint["status"] == "completed" and checkpoint["model"] == routed and model_requests[-1]["model"] == "routed-wire-model"

        separate = location / "Dedicated compaction model"
        separate.mkdir()
        (separate / "opencode.json").write_text(json.dumps({
            "agents": {"compaction": {"model": {"providerID": "fixture", "model": "alternate", "variant": "default"}}},
        }))
        agent_sid = "ses_model_resolve_agent"
        user = {"id": "msg_model_route_agent_seed", "type": "user", "text": "Choose the compaction agent's model.",
                "time": {"created": 1_730_000_000_000}}
        import_history("model-route-agent", agent_sid, agent_sid, model, separate, [user])
        alternate_checkpoint = compact(agent_sid, "alternate-agent")
        proof["compaction-agent"] = alternate_checkpoint["status"] == "completed" and alternate_checkpoint["model"] == routed

        offset = len(model_requests)
        for case, message in (("cross", "Model unavailable: fixture-anthropic/fixture-messages"),
                              ("unknown", "Model unavailable: fixture/missing-route"),
                              ("variant", "Variant unavailable for fixture/scripted: missing-variant")):
            invalid = "ses_model_resolve_" + case
            import_history("model-route-" + case, invalid, invalid, model, location, [])
            error = {"_tag": "ServiceUnavailableError", "message": message, "service": "session generation"}
            call(case + "-model-route-unavailable", "POST", SESSION.format(invalid) + "/generate",
                 {"prompt": "Reject the plugin's invalid choice."}, expect=(503, error))
        proof["rejected-before-provider"] = len(model_requests) == offset
        if not all(proof.values()):
            failures.append(f"model-resolve: {proof!r}")

    def background_tool_case(stream, mode):
        sid = "ses_background_tool_" + mode
        path = SESSION.format(sid)
        endpoint = path + "/background"
        waiting = f"/api/experimental/session/{sid}/wait"
        history = path + "/message?order=asc"
        manual = mode == "manual"

        def probe(label, *args, **kwargs):
            return call(f"background-tool-{mode}-{label}", *args, **kwargs)

        create(sid)
        if manual:
            probe("invalid", "POST", SESSION.format("invalid") + "/background", expect=400)
            probe("unknown", "POST", SESSION.format("ses_background_missing") + "/background", expect=404)
            probe("unauthorized", "POST", endpoint, auth=None, expect=401)
            probe("idle", "POST", endpoint, expect=(204, None))
        empty = data(probe("idle-history", "GET", history, expect=200))
        release_file = workspace / (".tool-release-" + mode)
        os.mkfifo(release_file)
        ready = workspace / (".tool-ready-" + mode)
        offset = len(model_requests)
        probe("prompt", "POST", path + "/prompt", {"id": "msg_background_tool_" + mode, "text": BACKGROUND_TOOL_PROMPT + mode}, expect=200)
        deadline = time.monotonic() + 8
        shell_id = None
        try:
            for _ in range(250):
                event = stream.frame(deadline)
                if event is not None and event["type"] == "session.tool.progress" and event["data"]["sessionID"] == sid:
                    shell_id = event["data"].get("metadata", {}).get("shellID")
                    if shell_id:
                        break
            while not ready.exists() and time.monotonic() < deadline:
                time.sleep(0.05)
            if not shell_id or not ready.exists():
                raise ValueError(f"background fixture shell did not start: {shell_id!r}")
            if manual:
                probe("move", "POST", endpoint, expect=(204, None))
            probe("detached-wait", "POST", waiting, expect=(204, None))
            probe("repeat", "POST", endpoint, expect=(204, None))
            before = data(probe("detached-history", "GET", history, expect=200))
            scope = urlencode({"location[directory]": str(workspace)})
            shell = data(probe("still-running-detail", "GET", f"/api/shell/{shell_id}?{scope}", expect=200))
            continued = model_requests[offset:]
        finally:
            deadline = time.monotonic() + 2
            while ready.exists() and time.monotonic() < deadline:
                try:
                    fd = os.open(release_file, os.O_WRONLY | os.O_NONBLOCK)
                except OSError as error:
                    if error.errno != errno.ENXIO:
                        raise
                    time.sleep(0.03)
                else:
                    with os.fdopen(fd, "w") as release:
                        release.write(BACKGROUND_TOOL_OUTPUT)
                    break

        deadline = time.monotonic() + 8
        while True:
            after = data(probe("completed-history", "GET", history, expect=200))
            notices = [row for row in after if row["type"] == "synthetic"]
            if any(row.get("metadata", {}).get("shellID") == shell_id for row in notices) or time.monotonic() >= deadline:
                break
            time.sleep(0.08)
        probe("final-wait", "POST", waiting, expect=(204, None))
        tools = [part for row in before if row["type"] == "assistant" for part in row.get("content", []) if part["type"] == "tool"]
        move_notes = [row for row in notices if "User requested that active blocking work" in row["text"]]
        done_notes = [row for row in notices if row.get("metadata", {}).get("shellID") == shell_id]
        early = json.dumps(continued[-1]["messages"]) if len(continued) > 1 else ""
        final = json.dumps(model_requests[-1]["messages"])
        proof = checks["session-background-" + mode] = {
            "idle": empty == [],
            "running-after-detach": shell["status"] == "running" and len(continued) == 2,
            "same-tool": len(tools) == 1 and tools[0]["state"]["status"] == "completed" and
                         tools[0]["state"]["metadata"]["shellID"] == shell_id and tools[0]["state"]["metadata"]["status"] == "running",
            "move-note": (len(move_notes) == 1 and background_tool_command(mode) in move_notes[0]["text"] and
                          "User requested that active blocking work" in early) if manual else not move_notes,
            "one-completion": len(done_notes) == 1 and done_notes[0]["metadata"]["state"] == "completed" and
                              done_notes[0]["metadata"]["jobID"] == shell_id and BACKGROUND_TOOL_OUTPUT in done_notes[0]["text"] and
                              "<background-result" in final and BACKGROUND_TOOL_OUTPUT in final,
        }
        if not all(proof.values()):
            failures.append(f"session-background-{mode}: {proof!r}")

    held, release, summary_started, summary_release = Event(), Event(), Event(), Event()
    with provider(held, release, summary_started, summary_release) as (config, model_requests, hook_requests):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
        report["provider_requests"] = model_requests
        report["model_request_hooks"] = hook_requests
        with server(daemon, state, workspace, env) as (port, _pid, _ready), ExitStack() as stack:
            stream = Stream(stack, port, "instruction fixture")
            frames.append(stream.frames)
            create(SOURCE)
            create(HTTP)
            http_cases()
            detail_path = SESSION.format(SOURCE)
            before = data(call("before-write-detail", "GET", detail_path, expect=200))
            put("initial-string", "first", "Initial <entry>.")
            put("initial-object", "object", {"z": 2, "a": [False, None]})
            prior = drain("writes", stream)
            after = data(call("after-write-detail", "GET", detail_path, expect=200))
            checks["writes-have-no-session-update"] = before == after and all(
                not event["type"].startswith("session.") or event["type"] == "session.created"
                or event.get("data", {}).get("sessionID") not in (SOURCE, HTTP) for event in prior
            )
            turn("initial", stream)
            put("same-object", "object", {"a": [False, None], "z": 2})
            put("same-string", "first", "Initial <entry>.")
            turn("unchanged", stream)
            put("change", "first", "Replacement.")
            put("new-key", "fresh", {"active": True})
            entry("remove-observed", "DELETE", "object", sid=SOURCE, expect=(204, None))
            source_history = turn("changed", stream)
            put("pending", "first", "Pending & <edit>.")
            forked = data(call("fork", "POST", SESSION.format(SOURCE) + "/fork", {}, expect=200))
            child = forked["id"]
            entry("child-entries", "GET", sid=child, expect=(200, {"data": [
                {"key": "first", "value": "Pending & <edit>."}, {"key": "fresh", "value": {"active": True}},
            ]}))
            fork_event, = [event for event in drain("fork", stream) if event["type"] == FORKED]
            payload = fork_event["data"]
            checks["fork"] = {"durable": fork_event["durable"] == {"aggregateID": child, "version": 2, "seq": 0},
                              "lineage": forked["fork"] == {"sessionID": SOURCE, "boundary": {"type": "through", "messageID": source_history[-1]["id"]}},
                              "event-links": payload["sessionID"] == child and payload["parentID"] == SOURCE and
                                             payload["boundary"] == forked["fork"]["boundary"],
                              "entries": payload["instructionEntries"],
                              "observed": {key: value for key, value in payload.get("instructions", {}).items() if key.startswith("api/")}}
            turn("child", stream, child)

        with server(daemon, state, workspace, env) as (port, _pid, _ready), ExitStack() as stack:
            stream = Stream(stack, port, "instruction restart")
            frames.append(stream.frames)
            current = entry("restart-source-entries", "GET", sid=SOURCE, expect=200)
            restored = entry("restart-child-entries", "GET", sid=child, expect=200)
            checks["restart-entry-state"] = data(current) == data(restored) == data(records["child-entries"])
            child_history = data(call("restart-child-history", "GET", SESSION.format(child) + "/message?order=asc", expect=200))
            checks["restart-child-history"] = child_history == data(records["child-history"])
            latest = turn("restart", stream)
            notices = [row for row in latest if row.get("metadata", {}).get("notice") == "instructions"]
            if len(notices) != 2:
                raise ValueError(f"rewind: expected two chronological notices, got {notices!r}")
            earlier, removed = notices
            boundary = {"messageID": removed["id"], "files": False}
            staged = data(call("rewind-stage", "POST", SESSION.format(SOURCE) + "/revert/stage", boundary, expect=200))
            call("rewind-commit", "POST", SESSION.format(SOURCE) + "/revert/commit", expect=(204, None))
            put("rewind-current", "first", "After rewind.")
            rewound = turn("rewind", stream)
            retained = [row for row in rewound if row["type"] == "system"]
            model = turns["rewind"]["model"]
            delta = turns["rewind"]["updates"]
            checks["rewind"] = {
                "staged-at-notice": staged.get("messageID") == removed["id"],
                "history-retains-earlier-notice-only": retained == [earlier],
                "current-value-in-new-baseline": ("system", '<context key="first">\nAfter rewind.\n</context>') in model,
                "earlier-notice-excluded-from-model": all(not text.startswith("<system-update>") for _, text in model),
                "new-baseline-event": len(delta) == 1 and delta[0]["metadata"] == {"instructions": {"initial": True}}
                                      and delta[0]["text"] is None,
            }
            if not all(checks["rewind"].values()):
                failures.append(f"rewind: epoch or history mismatch {checks['rewind']!r}")
            generate_cases(stream)
            replay_checkpoint()
            compact_cases(stream)
            sized_compactions()
            automatic_compactions(stream)
            compact_during_tool_turn(stream)
            primary_overflow_cases(stream)
            native_checkpoint_cases(stream)
            endpoint_ciphertext = endpoint_compaction_cases()
            background_compaction_cases(stream)
            plugin_location = plugin_compaction_cases(stream)
            model_request_cases(plugin_location)
            model_resolve_cases(plugin_location)
            for mode in BACKGROUND_TOOL_OPTIONS:
                background_tool_case(stream, mode)
        with server(daemon, state, workspace, env) as (port, _pid, _ready):
            call("endpoint-restart-generate", "POST", SESSION.format(ENDPOINT_SESSION) + "/generate",
                 {"prompt": "Continue from the stored endpoint checkpoint."}, expect=200)
            replay = json.dumps(model_requests[-1]["input"])
            restored = endpoint_ciphertext in replay and ENDPOINT_RETAINED in replay and ENDPOINT_ORIGINAL not in replay
            checks["native-endpoint"]["restart"] = restored
            if not restored:
                failures.append("native-endpoint: restart did not replay the stored provider window")


def comparable(report):
    # Apply only stable, feature-specific projections. The raw report keeps IDs,
    # clocks, complete model requests, and the native stream for audit.
    records = report["http"]
    http = {label: {key: value for key, value in result.items() if key != "request"}
            for label, result in records.items() if label not in ("fork", "rewind-stage", "generate-missing-location", "compact-context")
            and not label.startswith("create-") and not label.endswith(("-prompt", "-history", "-detail", "-receipt"))}
    return {"http": http, "turns": report["turns"], "checks": report["checks"]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--candidate-config", type=Path)
    parser.add_argument("--stock-control", action="store_true")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.stock_control:
        if args.candidate or args.candidate_config:
            parser.error("--stock-control cannot be combined with a candidate")
    elif not args.candidate or not args.candidate_config:
        parser.error("--candidate and --candidate-config are required without --stock-control")
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-instructions-") as temporary:
        root = Path(temporary).resolve()
        oracle = select_daemon(args.oracle, None, root)
        candidate = oracle if args.stock_control else select_daemon(args.candidate, args.candidate_config, root)
        for label, daemon in (("oracle", oracle), ("candidate", candidate)):
            report = results[label] = daemon.evidence()
            try:
                capture(daemon, root / label, report)
            except (OSError, ValueError, KeyError, TypeError, http.client.HTTPException) as error:
                failures.append(f"{label}: {error}")
            failures.extend(f"{label}: {problem}" for problem in report.get("expectation_failures", []))
    if all("provider_requests" in side for side in results.values()):
        expected, actual = (comparable(results[side]) for side in ("oracle", "candidate"))
        for section in expected:
            left, right = expected[section], actual[section]
            for label in sorted(left.keys() | right.keys()):
                problem = difference(right.get(label), left.get(label))
                if problem is not None:
                    failures.append(f"paired {section}.{label}: {problem}")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({
        **results, "failures": failures,
        "comparison": "Generated IDs and clocks, unrelated model preambles, core instruction sources, absolute sequences, and background events are retained in raw evidence. Compare API instruction payloads, relative event order, and projected history.",
    }, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 instructions passed {len(results['oracle']['http'])} paired HTTP probes. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
