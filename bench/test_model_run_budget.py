from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from model_run_budget import RunBudget, parse_budget
from test_model_rate_card import synthetic_card


URL = "http://127.0.0.1:38001/v1"
NOW = datetime(2030, 1, 15, tzinfo=timezone.utc)


def encoded(data):
    return json.dumps(data).encode("utf-8")


def options():
    return {"model": "synthetic-model-v1", "stream": True, "stream_options": {"include_usage": True},
            "max_completion_tokens": 10}


def policy_fields(card_bytes):
    return {"schema_version": 1, "rate_card_sha256": hashlib.sha256(card_bytes).hexdigest(),
            "upstream": URL, "ceiling_usd": "0.00066", "max_input_tokens": 100, "max_output_tokens": 15,
            "max_requests": 20}


def make_policy(card=None, profile=None, **overrides):
    card_bytes = encoded(synthetic_card() if card is None else card)
    fields = {**policy_fields(card_bytes), **overrides}
    return parse_budget(encoded(fields), card_bytes, URL, options() if profile is None else profile)


def request(**changes):
    return encoded({**options(), "messages": [{"role": "user", "content": "Synthetic prompt"}],
                    "tools": [], **changes})


class RunBudgetTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.path = Path(scratch.name) / "budget.jsonl"
        clock = patch("model_run_budget.utc_now", return_value=NOW)
        self.clock = clock.start()
        self.addCleanup(clock.stop)

    def decisions(self):
        return [json.loads(line) for line in self.path.read_bytes().splitlines()]

    def test_policy_binds_rate_card_and_exact_options_with_worst_case_charge(self):
        opts = options()
        policy = make_policy(profile=opts)
        opts["stream_options"]["include_usage"] = False
        evidence = policy.evidence()
        self.assertEqual(evidence["expected_options"], options())
        self.assertEqual(evidence["rate_card_sha256"], hashlib.sha256(encoded(synthetic_card())).hexdigest())
        # 100 at the highest input rate (2.5) and 10 at the highest output rate (8).
        self.assertEqual(evidence["request_reservation_usd"], "0.00033")
        self.assertEqual(evidence["max_output_tokens"], 15)

    def test_invalid_policy_scope_digest_and_options_are_rejected(self):
        card = encoded(synthetic_card())
        original = policy_fields(card)
        for changes in ({"schema_version": True}, {"unexpected": 0}, {"ceiling_usd": "-0.01"},
                        {"ceiling_usd": "0.0000000000000000001"}, {"ceiling_usd": 0.01},
                        {"max_input_tokens": 0}, {"max_output_tokens": False}, {"max_requests": 0},
                        {"upstream": "http://127.0.0.1:38002/v1"}, {"rate_card_sha256": "0" * 64}):
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                parse_budget(encoded({**original, **changes}), card, URL, options())
        for origin in ("https://127.0.0.1:38001/v1", "http://localhost:38001/v1",
                       URL + "?query", URL + "/", "http://127.0.0.1/v1", URL + "\n"):
            with self.subTest(origin=origin), self.assertRaises(ValueError):
                parse_budget(encoded({**original, "upstream": origin}), card, origin, options())
        for changes in ({"model": "another-model"}, {"stream": 1}, {"stream_options": {"include_usage": False}},
                        {"max_completion_tokens": 16}, {"temperature": 0}, {"messages": []}):
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                make_policy(profile={**options(), **changes})
        with self.assertRaises(ValueError):
            parse_budget(encoded(original), card + b"\n", URL, options())

    def test_identical_retry_has_independent_reservation_and_one_over_ceiling_is_denied(self):
        body = request()
        with RunBudget(make_policy(), self.path) as budget:
            self.assertTrue(budget.reserve("attempt-1", 1, body))
            self.assertEqual(len(self.decisions()), 1)
            self.assertTrue(budget.reserve("attempt-1", 1, body))
            self.assertFalse(budget.reserve("attempt-2", 1, body))
            summary = budget.summary()
        self.assertEqual(summary["admitted_requests"], 2)
        self.assertEqual(summary["denied_requests"], 1)
        self.assertEqual(summary["reserved_usd"], "0.00066")
        self.assertEqual(summary["remaining_usd"], "0")
        rows = self.decisions()
        self.assertEqual([row["decision"] for row in rows], [1, 2, 3])
        self.assertEqual([row["admitted"] for row in rows], [True, True, False])
        self.assertEqual({row["body_sha256"] for row in rows}, {hashlib.sha256(body).hexdigest()})
        self.assertEqual(rows[-1]["reason"], "budget ceiling exceeded")
        self.assertNotIn("Synthetic prompt", self.path.read_text())

    def test_common_lock_serializes_different_attempts_at_the_ceiling(self):
        with RunBudget(make_policy(ceiling_usd="0.001"), self.path) as budget:
            with ThreadPoolExecutor(max_workers=8) as pool:
                allowed = list(pool.map(lambda index: budget.reserve(f"attempt-{index}", 1, request()), range(12)))
            summary = budget.summary()
        self.assertEqual(sum(allowed), 3)
        self.assertEqual(summary["admitted_requests"], 3)
        self.assertEqual(summary["reserved_usd"], "0.00099")
        self.assertEqual(summary["denied_requests"], 9)
        self.assertEqual([row["decision"] for row in self.decisions()], list(range(1, 13)))

    def test_fixed_profile_drift_malformed_requests_and_rate_interval_fail_before_dispatch(self):
        with RunBudget(make_policy(), self.path) as budget:
            for body in (
                b'{"model":"first","model":"second"}',
                b"[]",
                request(model="another-model"),
                request(max_completion_tokens=11),
                request(max_completion_tokens=10.0),
                request(messages=[{"role": "tool", "content": "unbound"}]),
                request(messages=[]),
                request(tools=[{"type": "function"}]),
                request(stream_options={"include_usage": 1}),
            ):
                with self.subTest(body=body):
                    self.assertFalse(budget.reserve("attempt-1", 1, body))
            self.clock.return_value = datetime(2029, 12, 31, tzinfo=timezone.utc)
            self.assertFalse(budget.reserve("attempt-1", 1, request()))
            self.clock.return_value = datetime(2030, 2, 1, tzinfo=timezone.utc)
            self.assertFalse(budget.reserve("attempt-1", 1, request()))
            self.clock.return_value = datetime(2030, 1, 1, tzinfo=timezone.utc)
            self.assertTrue(budget.reserve("attempt-1", 1, request()))
            self.assertEqual(budget.summary()["reserved_usd"], "0.00033")

    def test_zero_rate_never_bypasses_total_request_limit(self):
        card = synthetic_card()
        for bucket, rate in card["rates_usd_per_million"].items():
            if rate is not None:
                card["rates_usd_per_million"][bucket] = "0"
        with RunBudget(make_policy(card=card, max_requests=1, ceiling_usd="0"), self.path) as budget:
            self.assertTrue(budget.reserve("attempt-1", 1, request()))
            self.assertFalse(budget.reserve("attempt-1", 2, request()))
            self.assertEqual(budget.summary()["reserved_usd"], "0")
        self.assertEqual(self.decisions()[-1]["reason"], "request limit exceeded")

    def test_fsync_failure_is_sticky_and_future_attempts_never_forward(self):
        with RunBudget(make_policy(), self.path) as budget:
            self.assertTrue(budget.reserve("attempt", 1, request()))
            with patch("model_run_budget.os.fsync", side_effect=OSError("synthetic journal failed")) as sync:
                self.assertFalse(budget.reserve("attempt", 2, request()))
                sync.assert_called_once()
            self.assertFalse(budget.reserve("attempt", 3, request()))
            summary = budget.summary()
        self.assertTrue(summary["journal_failed"])
        self.assertEqual(summary["admitted_requests"], 1)
        self.assertEqual(summary["reserved_usd"], "0.00033")
        self.assertEqual(summary["denied_requests"], 2)

    def test_exclusive_journal_cannot_be_reopened_or_truncated(self):
        manager = RunBudget(make_policy(), self.path)
        with manager as budget:
            self.assertTrue(budget.reserve("attempt", 1, request()))
        contents = self.path.read_bytes()
        self.assertEqual(self.path.stat().st_mode & 0o777, 0o600)
        with self.assertRaises(RuntimeError):
            with manager:
                pass
        with self.assertRaises(FileExistsError):
            with RunBudget(make_policy(), self.path):
                pass
        self.assertEqual(self.path.read_bytes(), contents)


if __name__ == "__main__":
    unittest.main()
