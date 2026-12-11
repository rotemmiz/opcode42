#!/usr/bin/env python3
"""Compare native session instruction entries and model delivery with OpenCode 2.4.5."""

import argparse
from contextlib import ExitStack, closing, contextmanager
from hashlib import sha256
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import re
import sys
import tempfile
from threading import Thread
import time
from urllib.parse import quote

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, prepare, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream
from v2_session_reads_fixture import BASIC, difference


SOURCE = "ses_instruction_fixture"
HTTP = "ses_instruction_http"
MISSING = "ses_instruction_missing"
ENTRIES = "/api/experimental/session/{}/instructions/entries"
SESSION = "/api/session/{}"
LIMIT = 262_144
UPDATED = "session.instructions.updated"
FORKED = "session.forked"
ORDER = ("session.execution.started", UPDATED, "session.inbox.delivered", "session.step.started")


@contextmanager
def provider():
    requests = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def do_POST(self):
            if self.path != "/v1/chat/completions":
                self.send_error(404)
                return
            requests.append(json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
            common = {"id": "chatcmpl-fixture", "created": 1, "model": "scripted", "object": "chat.completion.chunk"}
            chunks = [
                [{"index": 0, "delta": {"role": "assistant", "content": "Fixture response."}, "finish_reason": None}],
                [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                [],
            ]
            frames = [{**common, "choices": choices} for choices in chunks]
            frames[-1]["usage"] = {"prompt_tokens": 100, "completion_tokens": 4, "total_tokens": 104}
            body = ("".join("data: " + json.dumps(frame) + "\n\n" for frame in frames) + "data: [DONE]\n\n").encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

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
            yield config, requests
        finally:
            listener.shutdown()
            worker.join(timeout=5)


def instruction_blocks(messages):
    relevant = []
    for message in messages:
        content = message.get("content", "")
        if isinstance(content, list):
            content = "".join(part.get("text", "") for part in content if part.get("type") == "text")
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

    with provider() as (config, model_requests):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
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
    report["provider_requests"] = model_requests


def comparable(report):
    # Apply only stable, feature-specific projections. The raw report keeps IDs,
    # clocks, complete model requests, and the native stream for audit.
    records = report["http"]
    http = {label: {key: value for key, value in result.items() if key != "request"}
            for label, result in records.items() if label not in ("fork", "rewind-stage")
            and not label.startswith("create-") and not label.endswith(("-prompt", "-history", "-detail"))}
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
