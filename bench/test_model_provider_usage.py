import json
import unittest

from model_provider_usage import inspect_chat_response, summarize_usage


BUCKETS = ("input_uncached", "output_visible", "reasoning", "cache_read", "cache_write", "provider_total")
UNKNOWN = dict.fromkeys(BUCKETS)
NO_COVERAGE = dict.fromkeys(BUCKETS, 0)


def wire_usage(prompt, completion, total, *, cached=None, reasoning=None):
    usage = {"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": total}
    if cached is not None:
        usage["prompt_tokens_details"] = {"cached_tokens": cached}
    if reasoning is not None:
        usage["completion_tokens_details"] = {"reasoning_tokens": reasoning}
    return usage


# Raw provider counts and hand-verified disjoint counts from the offline audit.
CONTROLS = {
    "sse-final-split": (
        (200, "sse", True, wire_usage(120, 40, 160, cached=45, reasoning=11)),
        ("completed", True, True, (75, 29, 11, 45, None, 160)),
    ),
    "json-final-split": (
        (200, "json", True, wire_usage(63, 17, 80, cached=3, reasoning=5)),
        ("completed", True, True, (60, 12, 5, 3, None, 80)),
    ),
    "sse-explicit-zero": (
        (200, "sse", True, wire_usage(0, 0, 0, cached=0, reasoning=0)),
        ("completed", True, True, (0, 0, 0, 0, None, 0)),
    ),
    "sse-authoritative-total-omitted-details": (
        (200, "sse", True, wire_usage(42, 18, 60)), ("completed", True, True, (None, None, None, None, None, 60)),
    ),
    "http-failure-no-usage": ((429, "json", True, None), ("http_failure", False, False, tuple(UNKNOWN.values()))),
    "sse-interrupted-before-usage": ((200, "sse", False, None), ("interrupted", False, False, tuple(UNKNOWN.values()))),
    "sse-interrupted-after-usage-before-done": (
        (200, "sse", False, wire_usage(28, 9, 37, cached=4, reasoning=2)),
        ("interrupted", True, False, tuple(UNKNOWN.values())),
    ),
    "sse-completed-without-usage": ((200, "sse", True, None), ("completed", False, False, tuple(UNKNOWN.values()))),
}
RETRY_SEQUENCES = (
    (("http-failure-no-usage", "sse-final-split"), 160),
    (("sse-interrupted-after-usage-before-done", "sse-authoritative-total-omitted-details"), 60),
)


def sse_record(event):
    return b"data: " + json.dumps(event, separators=(",", ":")).encode() + b"\n\n"


def usage_event(usage):
    return {"id": "chatcmpl-example", "object": "chat.completion.chunk", "choices": [], "usage": usage}


FINISH = {"id": "chatcmpl-example", "object": "chat.completion.chunk",
          "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]}
DONE = b"data: [DONE]\n\n"


def control_response(name):
    (status, wire_format, complete, usage), (outcome, seen, authoritative, counts) = CONTROLS[name]
    if wire_format == "sse":
        body = sse_record({"id": "chatcmpl-example", "object": "chat.completion.chunk",
                           "choices": [{"index": 0, "delta": {"content": "Synthetic."}, "finish_reason": None}]})
        if name != "sse-interrupted-before-usage":
            body += sse_record(FINISH)
        if usage is not None:
            body += sse_record(usage_event(usage))
        if complete:
            body += DONE
        content_type = "text/event-stream"
    else:
        response = {"error": {"type": "rate_limit_error"}} if status >= 400 else {
            "id": "chatcmpl-example", "object": "chat.completion",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "Synthetic."},
                         "finish_reason": "stop"}],
            "usage": usage,
        }
        body = json.dumps(response).encode()
        content_type = "application/json"
    expected = {
        "outcome": outcome,
        "transport_complete": complete,
        "wire_usage_seen": seen,
        "usage_authoritative": authoritative,
        "usage": dict(zip(BUCKETS, counts)),
        "coverage": {key: int(value is not None) for key, value in zip(BUCKETS, counts)},
    }
    return (status, content_type, body, complete), expected


class ChatResponseUsage(unittest.TestCase):
    def test_all_audited_wire_controls(self):
        for name in CONTROLS:
            with self.subTest(name=name):
                args, expected = control_response(name)
                self.assertEqual(inspect_chat_response(*args), expected)

    def test_sse_multiline_data_crlf_comments_and_non_data_fields(self):
        args, wanted = control_response("sse-final-split")
        usage = CONTROLS["sse-final-split"][0][3]
        body = (b": keepalive\r\n\r\n" + sse_record(FINISH).replace(b"\n", b"\r\n")
                + b"id: usage-1\r\nevent: message\r\ndata: {\r\n"
                + b'data: "object": "chat.completion.chunk",\r\n'
                + b'data: "choices": [],\r\ndata: "usage": ' + json.dumps(usage).encode()
                + b"\r\ndata: }\r\n\r\n" + DONE.replace(b"\n", b"\r\n"))
        self.assertEqual(inspect_chat_response(args[0], "text/event-stream; charset=utf-8", body, True), wanted)

    def test_cut_sse_records_cannot_authorize_seen_usage(self):
        (_, content_type, body, _), _ = control_response("sse-final-split")
        for cutoff in (-2, -7):
            with self.subTest(cutoff=cutoff):
                report = inspect_chat_response(200, content_type, body[:cutoff], False)
                self.assertEqual(report["outcome"], "interrupted")
                self.assertTrue(report["wire_usage_seen"])
                self.assertFalse(report["usage_authoritative"])
                self.assertEqual(report["usage"], UNKNOWN)

    def test_repeated_usage_or_data_after_terminal_is_invalid(self):
        usage = CONTROLS["sse-final-split"][0][3]
        event = sse_record(usage_event(usage))
        for case, body in (
            ("duplicate-usage", sse_record(FINISH) + event + event + DONE),
            ("usage-not-final", event + sse_record(FINISH) + DONE),
            ("data-after-done", sse_record(FINISH) + event + DONE + sse_record(FINISH)),
            ("duplicate-done", sse_record(FINISH) + event + DONE + DONE),
            ("invalid-json", sse_record(FINISH) + b"data: {bad}\n\n" + DONE),
        ):
            with self.subTest(case=case):
                self.assert_invalid(inspect_chat_response(200, "text/event-stream", body, True))

    def test_complete_capture_without_a_done_event_is_interrupted(self):
        (_, content_type, body, _), expected = control_response("sse-interrupted-after-usage-before-done")
        self.assertEqual(inspect_chat_response(200, content_type, body, True), expected)

    def test_chat_completion_object_and_choices_are_validated(self):
        usage = CONTROLS["sse-final-split"][0][3]
        for case, event in (
            ("wrong-object", {**usage_event(usage), "object": "unrelated"}),
            ("missing-object", {"choices": [], "usage": usage}),
            ("choices-not-array", {**usage_event(usage), "choices": {}}),
            ("usage-with-choices", {**usage_event(usage), "choices": FINISH["choices"]}),
        ):
            with self.subTest(case=case):
                self.assert_invalid(inspect_chat_response(
                    200, "text/event-stream", sse_record(FINISH) + sse_record(event) + DONE, True,
                ))

    def test_omitted_provider_total_does_not_erase_known_buckets(self):
        usage = dict(CONTROLS["sse-final-split"][0][3])
        del usage["total_tokens"]
        report = inspect_chat_response(200, "text/event-stream",
                                       sse_record(FINISH) + sse_record(usage_event(usage)) + DONE, True)
        self.assertTrue(report["usage_authoritative"])
        self.assertEqual(report["usage"], dict(zip(BUCKETS, (75, 29, 11, 45, None, None))))
        self.assertEqual(report["coverage"]["provider_total"], 0)

    def test_rejected_predictions_can_make_visible_output_unknown(self):
        usage = wire_usage(8, 10, 18, cached=2, reasoning=3)
        for rejected, visible in ((0, 7), (4, None), (None, None)):
            with self.subTest(rejected=rejected):
                usage["completion_tokens_details"]["rejected_prediction_tokens"] = rejected
                body = sse_record(FINISH) + sse_record(usage_event(usage)) + DONE
                report = inspect_chat_response(200, "text/event-stream", body, True)
                self.assertEqual(report["outcome"], "completed")
                self.assertTrue(report["usage_authoritative"])
                self.assertEqual(report["usage"], dict(zip(BUCKETS, (6, visible, 3, 2, None, 18))))

    def test_inconsistent_counts_and_invalid_usage_are_rejected(self):
        usage = CONTROLS["sse-final-split"][0][3]
        for case, malformed in (
            ("boolean", {**usage, "prompt_tokens": True}),
            ("negative", {**usage, "completion_tokens": -1}),
            ("fractional", {**usage, "prompt_tokens": 120.5}),
            ("incorrect-total", {**usage, "total_tokens": 159}),
            ("cached-exceeds-prompt", {**usage, "prompt_tokens_details": {"cached_tokens": 121}}),
            ("reasoning-exceeds-completion", {**usage, "completion_tokens_details": {"reasoning_tokens": 41}}),
            ("not-object", "usage is not an object"),
        ):
            with self.subTest(case=case):
                body = sse_record(FINISH) + sse_record(usage_event(malformed)) + DONE
                self.assert_invalid(inspect_chat_response(200, "text/event-stream", body, True))

    def test_duplicate_json_key_cannot_replace_usage(self):
        body = (b'{"object":"chat.completion","choices":[],"usage":{"prompt_tokens":8,"completion_tokens":2,'
                b'"total_tokens":10,"total_tokens":11}}')
        self.assert_invalid(inspect_chat_response(200, "application/json", body, True))

    def assert_invalid(self, report):
        self.assertEqual(report["outcome"], "invalid_response")
        self.assertFalse(report["usage_authoritative"])
        self.assertEqual(report["usage"], UNKNOWN)
        self.assertEqual(report["coverage"], NO_COVERAGE)


class AttemptUsageSummary(unittest.TestCase):
    def test_retries_preserve_observed_subtotal_without_claiming_complete_usage(self):
        for receipt_names, expected_total in RETRY_SEQUENCES:
            with self.subTest(receipts=receipt_names):
                receipts = [inspect_chat_response(*control_response(name)[0]) for name in receipt_names]
                result = summarize_usage(receipts)
                self.assertEqual(result["round_trips"], 2)
                self.assertEqual(result["observed_subtotal"]["provider_total"], expected_total)
                self.assertEqual(result["coverage"]["provider_total"], 1)
                self.assertEqual(result["usage"], UNKNOWN)
                self.assertIsNone(result["observed_subtotal"]["cache_write"])

    def test_complete_totals_and_explicit_zero_preserve_dimension_coverage(self):
        receipts = [inspect_chat_response(*control_response(name)[0]) for name in (
            "sse-final-split", "sse-explicit-zero",
        )]
        result = summarize_usage(receipts)
        self.assertEqual(result["round_trips"], 2)
        self.assertEqual(result["usage"], dict(zip(BUCKETS, (75, 29, 11, 45, None, 160))))
        self.assertEqual(result["observed_subtotal"], result["usage"])
        self.assertEqual(result["coverage"], dict(zip(BUCKETS, (2, 2, 2, 2, 0, 2))))

    def test_totals_can_be_complete_while_breakdowns_are_partial(self):
        receipts = [inspect_chat_response(*control_response(name)[0]) for name in (
            "sse-explicit-zero", "sse-authoritative-total-omitted-details",
        )]
        result = summarize_usage(receipts)
        self.assertEqual(result["usage"], {**UNKNOWN, "provider_total": 60})
        self.assertEqual(result["observed_subtotal"]["input_uncached"], 0)
        self.assertEqual(result["coverage"]["input_uncached"], 1)
        self.assertIsNone(result["observed_subtotal"]["cache_write"])

    def test_zero_round_trips_is_unknown_not_zero(self):
        self.assertEqual(summarize_usage([]), {
            "round_trips": 0, "usage": UNKNOWN, "observed_subtotal": UNKNOWN, "coverage": NO_COVERAGE,
        })


if __name__ == "__main__":
    unittest.main()
