import base64
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from model_provider_usage import response_record
from model_tool_quality import replay_tool_journals, replay_tool_quality


READ = {"type": "function", "function": {"name": "read", "parameters": {
    "type": "object",
    "properties": {"path": {"type": "string"}, "limit": {"type": "integer", "minimum": 1}},
    "required": ["path", "limit"],
    "additionalProperties": False,
}}}
VALID = '{"path":"fixture.txt","limit":1}'


def request(text="Read the fixture.", *, messages=None):
    return {"model": "fixture-model", "stream": True,
            "messages": [{"role": "user", "content": text}] if messages is None else messages, "tools": [READ]}


def call(identifier, arguments=VALID):
    return {"id": identifier, "type": "function", "function": {"name": "read", "arguments": arguments}}


def chunk(index=0, *, delta=None, finish=None):
    return {"index": index, "delta": delta or {}, "finish_reason": finish}


def sse(*frames, done=True):
    data = bytearray()
    for choices in frames:
        event = {"id": "response", "object": "chat.completion.chunk", "model": "fixture-model", "choices": choices}
        data.extend(b"data: " + json.dumps(event).encode() + b"\r\n\r\n")
    if done:
        data.extend(b"data: [DONE]\r\n\r\n")
    return bytes(data)


def stream_call(identifier, arguments=VALID):
    return sse([chunk(delta={"role": "assistant", "tool_calls": [{"index": 0, **call(identifier, arguments)}]})],
               [chunk(finish="tool_calls")])


def stream_text():
    return sse([chunk(delta={"role": "assistant", "content": "Read complete."})], [chunk(finish="stop")])


def receipt(index, body, *, status=200, media="text/event-stream", complete=True, downstream=True):
    return json.dumps({**response_record(index, status, media, body, complete), "downstream_complete": downstream})


def replay_raw(request_bodies, responses):
    with tempfile.TemporaryDirectory() as scratch:
        directory = Path(scratch)
        requests = [json.dumps({"request": index, "body_base64": base64.b64encode(body).decode("ascii")})
                    for index, body in enumerate(request_bodies, 1)]
        (directory / "provider-requests.jsonl").write_text("\n".join(requests) + "\n", encoding="utf-8")
        (directory / "provider-responses.jsonl").write_text("\n".join(responses) + "\n", encoding="utf-8")
        return replay_tool_journals(directory, len(request_bodies))


class ToolQualityReplayTests(unittest.TestCase):
    def test_interleaved_fragmented_calls_validate_each_advertised_argument(self):
        body = sse(
            [chunk(delta={"role": "assistant", "tool_calls": [
                {"index": 0, **call("call_zero", '{"path":"a.txt",')},
            ]})],
            [chunk(delta={"tool_calls": [
                {"index": 1, **call("call_positive", '{"path":"b.txt",')},
                {"index": 0, "function": {"arguments": '"limit":'}},
            ]})],
            [chunk(delta={"tool_calls": [
                {"index": 1, "function": {"arguments": '"limit":2}'}},
                {"index": 0, "function": {"arguments": "0}"}},
            ]})],
            [chunk(finish="tool_calls")],
        )
        result = replay_tool_quality([request()], [receipt(1, body)], 1)
        self.assertEqual(result["first_arguments"], {"checked": 2, "valid": 1})
        self.assertEqual(result["observed_first_arguments"], {"checked": 2, "valid": 1})
        self.assertEqual(len(result["receipts"]), 1)

    def test_multiple_choices_make_tool_counts_ambiguous(self):
        body = sse([chunk(delta={"tool_calls": [{"index": 0, **call("call_a")}]}),
                    chunk(1, delta={"tool_calls": [{"index": 0, **call("call_b")}]})],
                   [chunk(finish="tool_calls"), chunk(1, finish="tool_calls")])
        result = replay_tool_quality([request()], [receipt(1, body)], 1)
        self.assertIsNone(result["first_arguments"])

    def test_duplicate_tool_index_in_one_stream_frame_cannot_supply_more_fragments(self):
        body = sse([chunk(delta={"tool_calls": [
            {"index": 0, **call("call_a", '{"path":"fixture.txt",')},
            {"index": 0, "function": {"arguments": '"limit":1}'}},
        ]})], [chunk(finish="tool_calls")])
        result = replay_tool_quality([request()], [receipt(1, body)], 1)
        self.assertIsNone(result["first_arguments"])
        self.assertEqual(result["observed_first_arguments"], {"checked": 0, "valid": 0})

    def test_partial_stream_cannot_authorize_first_argument_totals(self):
        delta = [chunk(delta={"tool_calls": [{"index": 0, **call("call_a")}]})]
        for body, complete, downstream in (
            (sse(delta, done=False), False, False),
            (sse(delta, [chunk(finish="tool_calls")], done=False), True, True),
        ):
            with self.subTest(complete=complete, downstream=downstream):
                result = replay_tool_quality([request()], [receipt(1, body, complete=complete, downstream=downstream)], 1)
                self.assertIsNone(result["first_arguments"])

    def test_http_rejection_then_identical_request_counts_one_retry_and_one_first_argument(self):
        posted = request()
        result = replay_tool_quality([posted, posted], [
            receipt(1, b'{"error":{"type":"rate_limit"}}', status=429, media="application/json"),
            receipt(2, stream_call("call_success")),
        ], 2)
        self.assertEqual(result["observed_retries"], 1)
        self.assertEqual(result["first_arguments"], {"checked": 1, "valid": 1})
        self.assertEqual(result["observed_first_arguments"], {"checked": 1, "valid": 1})
        self.assertEqual(len(result["receipts"]), 2)

    def test_retries_require_identical_adjacent_requests_after_incomplete_delivery(self):
        posted = request()
        success = receipt(2, stream_call("call_success"))
        prefix = stream_call("call_interrupted").removesuffix(b"data: [DONE]\r\n\r\n")
        interrupted = receipt(1, prefix, complete=False, downstream=False)
        undelivered = receipt(1, stream_call("call_undelivered"), downstream=False)
        for failure in (interrupted, undelivered):
            with self.subTest(failure=failure):
                replayed = replay_tool_quality([posted, posted], [failure, success], 2)
                changed = replay_tool_quality([posted, request("Use a different file.")], [failure, success], 2)
                self.assertEqual(replayed["observed_retries"], 1)
                self.assertEqual(changed["observed_retries"], 0)

    def test_exact_replay_of_an_undelivered_tool_call_does_not_double_count(self):
        posted = request()
        body = stream_call("call_a")
        result = replay_tool_quality([posted, posted], [receipt(1, body, downstream=False), receipt(2, body)], 2)
        self.assertEqual(result["observed_retries"], 1)
        self.assertEqual(result["first_arguments"], {"checked": 1, "valid": 1})

    def test_delivered_tool_id_reuse_is_ambiguous_but_new_id_same_arguments_is_distinct(self):
        requests = [request(), request()]
        first = receipt(1, stream_call("call_a"))
        reused = replay_tool_quality(requests, [first, receipt(2, stream_call("call_a"))], 2)
        self.assertIsNone(reused["first_arguments"])
        distinct = replay_tool_quality(requests, [first, receipt(2, stream_call("call_b"))], 2)
        self.assertEqual(distinct["first_arguments"], {"checked": 2, "valid": 2})
        self.assertEqual(distinct["observed_retries"], 0)

    def test_nonstreaming_chat_completion_validates_its_tool_arguments(self):
        body = json.dumps({
            "id": "response", "object": "chat.completion", "model": "fixture-model",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": None, "tool_calls": [call("call_a")]},
                         "finish_reason": "tool_calls"}],
        }).encode()
        result = replay_tool_quality([{**request(), "stream": False}], [receipt(1, body, media="application/json")], 1)
        self.assertEqual(result["first_arguments"], {"checked": 1, "valid": 1})

    def test_duplicate_choice_index_inside_nonstreaming_payload_is_ambiguous(self):
        body = json.dumps({
            "id": "response", "object": "chat.completion", "choices": [
                {"index": 0, "message": {"tool_calls": [call("call_a", '{"path":"fixture.txt",')]},
                 "finish_reason": None},
                {"index": 0, "message": {"tool_calls": [{"function": {"arguments": '"limit":1}'}}]},
                 "finish_reason": "tool_calls"},
            ],
        }).encode()
        result = replay_tool_quality([{**request(), "stream": False}], [receipt(1, body, media="application/json")], 1)
        self.assertIsNone(result["first_arguments"])
        self.assertEqual(result["observed_first_arguments"], {"checked": 0, "valid": 0})

    def test_raw_journals_preserve_decimal_schema_bounds_without_rounding(self):
        raw = json.dumps(request(), separators=(",", ":")).encode()
        raw = raw.replace(b'"type":"integer","minimum":1', b'"type":"number","minimum":0.100000000000000005')
        self.assertIn(b'"minimum":0.100000000000000005', raw)
        below_bound = stream_call("call_a", '{"path":"fixture.txt","limit":0.1}')
        result = replay_raw([raw], [receipt(1, below_bound)])
        self.assertEqual(result["first_arguments"], {"checked": 1, "valid": 0})

    def test_equal_json_requests_with_different_wire_bytes_are_not_exact_retries(self):
        first = json.dumps(request(), separators=(",", ":")).encode()
        reformatted = json.dumps(request(), indent=2).encode()
        self.assertEqual(json.loads(first), json.loads(reformatted))
        self.assertNotEqual(first, reformatted)
        failure = receipt(1, b'{"error":{"type":"rate_limit"}}', status=429, media="application/json")
        success = receipt(2, stream_call("call_success"))
        self.assertEqual(replay_raw([first, first], [failure, success])["observed_retries"], 1)
        self.assertEqual(replay_raw([first, reformatted], [failure, success])["observed_retries"], 0)

    def test_unrepresentable_journals_fail_with_a_handled_validation_error(self):
        body = b'{"value":1e999999999999999999999999999999999999}'
        with self.assertRaisesRegex(ValueError, "numeric or nesting limits"):
            replay_raw([body], [receipt(1, stream_text())])

    def test_decoder_recursion_error_becomes_a_handled_validation_error(self):
        # JSON decoder stack limits vary by Python runtime.
        with patch("model_tool_quality.parse_json", side_effect=RecursionError):
            with self.assertRaisesRegex(ValueError, "numeric or nesting limits"):
                replay_raw([json.dumps(request()).encode()], [receipt(1, stream_text())])

    def test_historical_request_calls_are_not_new_provider_outputs(self):
        posted = request(messages=[
            {"role": "user", "content": "Earlier request."},
            {"role": "assistant", "tool_calls": [call("call_history")]},
            {"role": "tool", "tool_call_id": "call_history", "content": "Earlier result."},
            {"role": "user", "content": "No additional tools needed."},
        ])
        result = replay_tool_quality([posted], [receipt(1, stream_text())], 1)
        self.assertEqual(result["first_arguments"], {"checked": 0, "valid": 0})
        self.assertEqual(result["observed_first_arguments"], {"checked": 0, "valid": 0})

    def test_no_receipts_is_unknown_rather_than_known_zero(self):
        result = replay_tool_quality([], [], 0)
        self.assertIsNone(result["first_arguments"])
        self.assertEqual(result["observed_first_arguments"], {"checked": 0, "valid": 0})
        self.assertEqual(result["receipts"], [])


if __name__ == "__main__":
    unittest.main()
