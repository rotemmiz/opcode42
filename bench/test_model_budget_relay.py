from contextlib import ExitStack
from http.client import HTTPConnection, IncompleteRead
import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from urllib.parse import urlsplit

from model_pair_recorder import recording_provider
from model_provider_usage import read_usage_journal
from model_run_budget import RunBudget, parse_budget
from test_model_pair_recorder import ACCESS_KEY, BODY, COMPLETIONS, complete_stream, fake_upstream, send_headers
from test_model_rate_card import synthetic_card


MODEL = "budget-fixture"
INPUT_LIMIT = 1024
OUTPUT_LIMIT = 4
OPTIONS = {"model": MODEL, "stream": True, "stream_options": {"include_usage": True},
           "max_completion_tokens": OUTPUT_LIMIT}


def request_bytes(**overrides):
    return json.dumps({**OPTIONS, "messages": [{"role": "user", "content": "Synthetic relay test"}],
                       "tools": [], **overrides}).encode()


def policy_for(upstream_url, ceiling):
    card = synthetic_card()
    card.update(valid_from="2020-01-01T00:00:00Z", valid_until="2090-01-01T00:00:00Z")
    card["scope"]["model_snapshot"] = MODEL
    # Worst-case request: 1024 input tokens at $2/M plus 4 output tokens at $5/M.
    card["rates_usd_per_million"].update(input_uncached="2", cache_read="0", output_visible="5", reasoning="0")
    rate_card = json.dumps(card).encode()
    policy = json.dumps({"schema_version": 1, "rate_card_sha256": hashlib.sha256(rate_card).hexdigest(),
                         "upstream": upstream_url, "ceiling_usd": ceiling, "max_input_tokens": INPUT_LIMIT,
                         "max_output_tokens": OUTPUT_LIMIT, "max_requests": 5}).encode()
    return parse_budget(policy, rate_card, upstream_url, OPTIONS)


class BudgetRelayTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.directory = Path(scratch.name)

    def upstream(self, stack, respond):
        try:
            return stack.enter_context(fake_upstream(respond))
        except PermissionError:
            self.skipTest("loopback sockets are unavailable in this sandbox")

    def relay(self, stack, upstream, directory, budget, attempt):
        directory.mkdir()
        try:
            return stack.enter_context(recording_provider(
                upstream, directory, ACCESS_KEY, reserve=lambda index, body: budget.reserve(attempt, index, body),
            ))
        except PermissionError:
            self.skipTest("loopback sockets are unavailable in this sandbox")

    def post(self, trace, payload):
        address = urlsplit(trace.base_url)
        self.assertEqual(address.hostname, "127.0.0.1")
        headers = {"Content-Type": "application/json", "Authorization": f"Bearer {ACCESS_KEY}"}
        connection = HTTPConnection(address.hostname, address.port, timeout=5)
        try:
            connection.request("POST", COMPLETIONS, payload, headers)
            with connection.getresponse() as reply:
                try:
                    body = reply.read()
                except IncompleteRead as error:
                    body = error.partial
                return reply.status, body
        finally:
            connection.close()

    def test_two_relays_share_ceiling_and_keep_reservations_after_failure_and_retry(self):
        rejected = b'{"error":"synthetic throttle"}'

        def respond(handler, count):
            if count == 1:
                send_headers(handler, len(rejected), status=429, media="application/json")
                handler.wfile.write(rejected)
            else:
                send_headers(handler, len(BODY) + (9 if count == 3 else 0))
                handler.wfile.write(BODY)

        first, second = self.directory / "first-relay", self.directory / "second-relay"
        payload = request_bytes()
        journal = self.directory / "budget.jsonl"
        with ExitStack() as fixtures:
            upstream, seen = self.upstream(fixtures, respond)
            budget = fixtures.enter_context(RunBudget(policy_for(upstream, "0.006204"), journal))
            with ExitStack() as relay_stack:
                relay = self.relay(relay_stack, upstream, first, budget, "first-attempt")
                self.assertEqual(self.post(relay, payload), (429, rejected))
                self.assertEqual(budget.summary()["reserved_usd"], "0.002068")
                self.assertEqual(self.post(relay, payload), (200, BODY))
                self.assertEqual(budget.summary()["reserved_usd"], "0.004136")
                self.assertEqual(relay.round_trips, 2)
                self.assertEqual(relay.budget_denials, 0)
            with ExitStack() as relay_stack:
                relay = self.relay(relay_stack, upstream, second, budget, "second-attempt")
                self.assertEqual(self.post(relay, payload), (200, BODY))
                charged = budget.summary()
                self.assertEqual((charged["admitted_requests"], charged["reserved_usd"], charged["remaining_usd"]),
                                 (3, "0.006204", "0"))
                self.assertEqual(self.post(relay, payload)[0], 402)
                self.assertEqual(budget.summary(), {**charged, "denied_requests": 1})
                self.assertEqual(relay.round_trips, 1)
                self.assertEqual(relay.budget_denials, 1)
                self.assertEqual(relay.local_rejections, 1)

        self.assertEqual([entry[3] for entry in seen], [payload, payload, payload])
        decisions = [json.loads(line) for line in journal.read_text(encoding="utf-8").splitlines()]
        self.assertEqual([(row["attempt_id"], row["request_index"], row["admitted"]) for row in decisions], [
            ("first-attempt", 1, True), ("first-attempt", 2, True),
            ("second-attempt", 1, True), ("second-attempt", 2, False),
        ])
        self.assertEqual([row["reservation_usd"] for row in decisions], ["0.002068"] * 3 + ["0"])
        self.assertEqual(decisions[-1]["reason"], "budget ceiling exceeded")
        for directory, count in ((first, 2), (second, 1)):
            requests = (directory / "provider-requests.jsonl").read_text(encoding="utf-8").splitlines()
            responses = (directory / "provider-responses.jsonl").read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(requests), count)
            summary = read_usage_journal(responses, count)
            self.assertIsNone(summary["usage"]["provider_total"])
            if directory == second:
                self.assertEqual(summary["receipts"][0]["outcome"], "interrupted")
                self.assertIsNone(summary["observed_subtotal"]["provider_total"])

    def test_model_and_option_drift_cannot_consume_unused_budget(self):
        evidence = self.directory / "relay"
        with ExitStack() as fixtures:
            upstream, seen = self.upstream(fixtures, complete_stream)
            budget = fixtures.enter_context(RunBudget(policy_for(upstream, "0.002068"), self.directory / "budget.jsonl"))
            relay = self.relay(fixtures, upstream, evidence, budget, "bounded-attempt")
            empty = budget.summary()
            changes_to_test = ({"model": "different-model"}, {"max_completion_tokens": OUTPUT_LIMIT + 1},
                               {"stream_options": {"include_usage": False}})
            for denied, changes in enumerate(changes_to_test, 1):
                with self.subTest(changes=changes):
                    self.assertEqual(self.post(relay, request_bytes(**changes))[0], 402)
                    self.assertEqual(budget.summary(), {**empty, "denied_requests": denied})
                    self.assertEqual(seen, [])
                    self.assertEqual(relay.round_trips, 0)
            self.assertEqual(self.post(relay, request_bytes()), (200, BODY))
            self.assertEqual(relay.budget_denials, 3)
            self.assertEqual(relay.local_rejections, 3)
            self.assertEqual(relay.round_trips, 1)
            self.assertEqual(budget.summary(), {**empty, "admitted_requests": 1, "denied_requests": 3,
                                               "reserved_usd": "0.002068", "remaining_usd": "0"})
        self.assertEqual(len(seen), 1)
        lines = (evidence / "provider-responses.jsonl").read_text(encoding="utf-8").splitlines()
        self.assertEqual(read_usage_journal(lines, 1)["usage"]["provider_total"], 15)


if __name__ == "__main__":
    unittest.main()
