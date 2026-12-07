import base64
from copy import deepcopy
from decimal import Decimal
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from model_provider_usage import read_usage_journal, response_record
from price_v2_model_evaluation import cost_evaluation
from report_v2_model_evaluation import generate_report


FIXTURE = Path(__file__).with_name("fixtures") / "model-evaluation" / "synthetic-paired-accounting.v1.json"
BILLING_TIME = "2026-01-15T12:00:00Z"
MODEL = "synthetic-model-snapshot"


def json_bytes(value):
    return (json.dumps(value, sort_keys=True) + "\n").encode()


def jsonl_bytes(values):
    return b"".join(json_bytes(value) for value in values)


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def stream_receipt(index, *, prompt, cached, completion, reasoning, complete=True, model=MODEL):
    usage = {
        "prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion,
        "prompt_tokens_details": {"cached_tokens": cached},
        "completion_tokens_details": {"reasoning_tokens": reasoning, "rejected_prediction_tokens": 0},
    }
    payload = {"id": "fixture-response", "model": model, "object": "chat.completion.chunk", "choices": [], "usage": usage}
    body = b"data: " + json_bytes(payload) + b"\n"
    if complete:
        body += b"data: [DONE]\n\n"
    return {**response_record(index, 200, "text/event-stream", body, complete), "downstream_complete": complete}


def stock_receipt(index=1):
    return stream_receipt(index, prompt=100, cached=20, completion=40, reasoning=10)


def candidate_receipt(index=1):
    return stream_receipt(index, prompt=50, cached=10, completion=20, reasoning=5)


class PriceEvaluationTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.evidence_root = Path(scratch.name)
        self.dataset = json.loads(FIXTURE.read_bytes())["dataset"]
        self.dataset["plan"] = self.dataset["plan"][:1]
        self.dataset["attempts"] = self.dataset["attempts"][:2]
        self.stock, self.candidate = self.dataset["attempts"]
        self.candidate["status"] = "failure"
        for attempt in self.dataset["attempts"]:
            attempt.update(cost_usd=None, cost_source=None, billing_context_sha256=None)

        self.scope = {"provider": "fixture-provider", "api_product": "chat-completions",
                      "model_snapshot": self.dataset["model_snapshot"], "service_tier": "standard",
                      "billing_scope": "fixture-account"}
        self.card = {
            "schema_version": 1, "currency": "USD", "unit_tokens": 1_000_000, "scope": self.scope,
            "valid_from": "2026-01-01T00:00:00Z", "valid_until": "2026-02-01T00:00:00Z",
            "source_reference": "approved-synthetic-rate-card",
            "rates_usd_per_million": {"input_uncached": "2", "cache_read": "1", "cache_write": None,
                                     "output_visible": "4", "reasoning": "3"},
            "non_billable": {"cache_write": "This synthetic provider has no cache write charge."},
        }
        self.card_bytes = json_bytes(self.card)
        self.dataset["rate_card_sha256"] = sha256(self.card_bytes)

    def bind(self, attempt, responses, *, scope=None, billing_time=BILLING_TIME, model=None, provider_request_id=None):
        directory = self.evidence_root / "attempts" / attempt["attempt_id"]
        directory.mkdir(parents=True, exist_ok=True)
        payload = json_bytes({"model": model or self.dataset["model_snapshot"], "stream": True,
                              "messages": [{"role": "user", "content": "Synthetic pricing fixture"}]})
        requests = jsonl_bytes({"request": index, "body_base64": base64.b64encode(payload).decode("ascii")}
                              for index in range(1, len(responses) + 1))
        journal = jsonl_bytes(responses)
        contexts = [{"request": index, "scope": self.scope if scope is None else scope, "billing_time": billing_time}
                    for index in range(1, len(responses) + 1)]
        if provider_request_id is not None:
            context, = contexts
            context["provider_request_id"] = provider_request_id
        body = json_bytes({"schema_version": 1, "attempt_id": attempt["attempt_id"],
                           "request_journal_sha256": sha256(requests),
                           "response_journal_sha256": sha256(journal), "receipts": contexts})
        (directory / "provider-requests.jsonl").write_bytes(requests)
        (directory / "provider-responses.jsonl").write_bytes(journal)
        (directory / "billing-context.json").write_bytes(body)
        attempt.update(provider_round_trips=len(responses), billing_context_sha256=sha256(body),
                       usage=read_usage_journal(journal.splitlines(), len(responses))["usage"])
        return directory

    def cost(self):
        return cost_evaluation(self.dataset, self.card_bytes, self.evidence_root)

    def test_prices_successful_and_failed_tasks_and_preserves_reporter_denominator(self):
        self.bind(self.stock, [stock_receipt()])
        self.bind(self.candidate, [candidate_receipt()])
        original = deepcopy(self.dataset)
        priced, evidence = self.cost()
        self.assertEqual(self.dataset, original)
        self.assertEqual([row["attempt_id"] for row in evidence["attempts"]],
                         [row["attempt_id"] for row in self.dataset["attempts"]])
        # USD per million: 80*2 + 20*1 + 30*4 + 10*3 = 330, and half for the failed task.
        expected = [Decimal("0.00033"), Decimal("0.000165")]
        for row, proof, cost in zip(priced["attempts"], evidence["attempts"], expected):
            self.assertEqual(Decimal(row["cost_usd"]), cost)
            self.assertTrue(row["cost_source"])
            self.assertEqual((proof["receipt_count"], proof["priced_receipts"]), (1, 1))
            self.assertEqual(Decimal(proof["known_cost_usd"]), cost)
            self.assertEqual(Decimal(proof["cost_usd"]), cost)
        report = generate_report(priced)
        groups = {row["target"]: row for row in report["groups"] if row["task_id"] is None}
        self.assertEqual(Decimal(groups["stock"]["cost_usd_per_solved"]), expected[0])
        self.assertEqual(Decimal(groups["candidate"]["known_cost_usd"]), expected[1])
        self.assertIsNone(groups["candidate"]["cost_usd_per_solved"])

    def test_unpriced_retry_preserves_first_receipt_subtotal_and_marks_total_unknown(self):
        failures = (
            {**response_record(2, 429, "application/json", b'{"error":{"type":"rate_limit"}}', True),
             "downstream_complete": True},
            stream_receipt(2, prompt=40, cached=5, completion=20, reasoning=2, complete=False),
        )
        for failure in failures:
            with self.subTest(status=failure["status"]):
                self.bind(self.stock, [stock_receipt(), failure])
                self.stock["retries"] = 1
                priced, evidence = self.cost()
                proof = evidence["attempts"][0]
                self.assertEqual((proof["receipt_count"], proof["priced_receipts"]), (2, 1))
                self.assertEqual(Decimal(proof["known_cost_usd"]), Decimal("0.00033"))
                self.assertIsNone(proof["cost_usd"])
                self.assertIsNone(priced["attempts"][0]["cost_usd"])
                self.assertEqual(len(proof["receipts"]), 2)

    def test_scope_model_expiration_and_missing_usage_leave_receipts_unpriced(self):
        content = {"object": "chat.completion.chunk", "model": MODEL, "choices": []}
        body = b"data: " + json_bytes(content) + b"\ndata: [DONE]\n\n"
        no_usage = {**response_record(1, 200, "text/event-stream", body, True), "downstream_complete": True}
        wrong_model = stream_receipt(1, prompt=100, cached=20, completion=40, reasoning=10, model="another-snapshot")
        for label, reply, options in (
            ("different-scope", stock_receipt(), {"scope": {**self.scope, "service_tier": "priority"}}),
            ("different-request-model", stock_receipt(), {"model": "another-snapshot"}),
            ("different-response-model", wrong_model, {}),
            ("expired-at-exclusive-end", stock_receipt(), {"billing_time": self.card["valid_until"]}),
            ("no-authoritative-usage", no_usage, {}),
        ):
            with self.subTest(label=label):
                self.bind(self.stock, [reply], **options)
                priced, evidence = self.cost()
                proof = evidence["attempts"][0]
                self.assertEqual((proof["receipt_count"], proof["priced_receipts"]), (1, 0))
                self.assertIsNone(proof["known_cost_usd"])
                self.assertIsNone(proof["cost_usd"])
                self.assertIsNone(priced["attempts"][0]["cost_source"])

    def test_zero_round_trips_needs_explicit_empty_bound_journals(self):
        self.bind(self.stock, [])
        self.candidate["provider_round_trips"] = 0
        priced, evidence = self.cost()
        self.assertEqual(Decimal(priced["attempts"][0]["cost_usd"]), Decimal(0))
        self.assertEqual(evidence["attempts"][0]["receipts"], [])
        self.assertIsNone(priced["attempts"][1]["cost_usd"])
        self.assertIsNone(evidence["attempts"][1]["known_cost_usd"])

    def test_journal_hash_and_ledger_usage_must_match_the_same_attempt(self):
        self.bind(self.candidate, [candidate_receipt()])
        for mismatch in ("altered-journal", "altered-context", "altered-ledger-usage"):
            with self.subTest(mismatch=mismatch):
                directory = self.bind(self.stock, [stock_receipt()])
                if mismatch in ("altered-journal", "altered-context"):
                    filename = "provider-requests.jsonl" if mismatch == "altered-journal" else "billing-context.json"
                    path = directory / filename
                    path.write_bytes(path.read_bytes() + b"\n")
                else:
                    self.stock["usage"]["input_uncached"] -= 1
                priced, evidence = self.cost()
                stock, candidate = priced["attempts"]
                self.assertIsNone(stock["cost_usd"])
                self.assertIsNone(evidence["attempts"][0]["known_cost_usd"])
                self.assertEqual(Decimal(candidate["cost_usd"]), Decimal("0.000165"))
                self.assertEqual(evidence["attempts"][1]["priced_receipts"], 1)

    def test_substituted_card_and_preexisting_costs_are_rejected(self):
        with self.assertRaises(ValueError):
            cost_evaluation(self.dataset, self.card_bytes + b" ", self.evidence_root)
        self.bind(self.stock, [stock_receipt()])
        self.stock.update(cost_usd="0.01", cost_source="previously-accounted")
        with self.assertRaises(ValueError):
            self.cost()
        self.assertEqual(self.stock["cost_usd"], "0.01")

    def test_duplicate_provider_request_id_across_attempts_leaves_both_unpriced(self):
        request_id = "shared-provider-request"
        self.bind(self.stock, [stock_receipt()], provider_request_id=request_id)
        self.bind(self.candidate, [candidate_receipt()], provider_request_id=request_id)
        priced, evidence = self.cost()
        for attempt, proof in zip(priced["attempts"], evidence["attempts"]):
            with self.subTest(attempt=attempt["attempt_id"]):
                self.assertIsNone(attempt["cost_usd"])
                self.assertIsNone(proof["known_cost_usd"])
                self.assertEqual((proof["receipt_count"], proof["priced_receipts"]), (1, 0))
                detail, = proof["receipts"]
                self.assertEqual(detail["provider_request_id"], request_id)
                self.assertIsNone(detail["cost_usd"])

    def test_copied_billing_context_cannot_credit_a_different_attempt(self):
        source = self.bind(self.stock, [stock_receipt()])
        original, _ = self.cost()
        self.assertEqual(Decimal(original["attempts"][0]["cost_usd"]), Decimal("0.00033"))
        copied = self.bind(self.candidate, [stock_receipt()])
        for filename in ("provider-requests.jsonl", "provider-responses.jsonl"):
            self.assertEqual((source / filename).read_bytes(), (copied / filename).read_bytes())
        context = (source / "billing-context.json").read_bytes()
        (copied / "billing-context.json").write_bytes(context)
        self.candidate["billing_context_sha256"] = sha256(context)

        priced, evidence = self.cost()
        self.assertEqual(Decimal(priced["attempts"][0]["cost_usd"]), Decimal("0.00033"))
        self.assertIsNone(priced["attempts"][1]["cost_usd"])
        self.assertEqual(evidence["attempts"][0]["priced_receipts"], 1)
        self.assertEqual(evidence["attempts"][1]["priced_receipts"], 0)
        self.assertIsNone(evidence["attempts"][1]["known_cost_usd"])

    def test_identical_anonymous_wire_receipts_stay_unpriced_with_rebound_context(self):
        source = self.bind(self.stock, [stock_receipt()])
        rebound = self.bind(self.candidate, [stock_receipt()])
        for filename in ("provider-requests.jsonl", "provider-responses.jsonl"):
            self.assertEqual((source / filename).read_bytes(), (rebound / filename).read_bytes())
        contexts = [json.loads((directory / "billing-context.json").read_bytes()) for directory in (source, rebound)]
        self.assertEqual([context["attempt_id"] for context in contexts],
                         [self.stock["attempt_id"], self.candidate["attempt_id"]])
        self.assertTrue(all("provider_request_id" not in context["receipts"][0] for context in contexts))

        priced, evidence = self.cost()
        for attempt, proof in zip(priced["attempts"], evidence["attempts"]):
            with self.subTest(attempt=attempt["attempt_id"]):
                self.assertIsNone(attempt["cost_usd"])
                self.assertEqual((proof["receipt_count"], proof["priced_receipts"]), (1, 0))
                self.assertIsNone(proof["known_cost_usd"])
                detail, = proof["receipts"]
                self.assertIsNone(detail["cost_usd"])

    def test_cli_creates_separate_output_and_refuses_to_overwrite_it(self):
        self.bind(self.stock, [stock_receipt()])
        self.bind(self.candidate, [candidate_receipt()])
        ledger, card = (self.evidence_root / name for name in ("evaluation.json", "rate-card.json"))
        ledger.write_bytes(json_bytes(self.dataset))
        card.write_bytes(self.card_bytes)
        inputs = {path: path.read_bytes() for path in self.evidence_root.rglob("*") if path.is_file()}
        output = self.evidence_root / "priced"
        script = Path(__file__).with_name("price_v2_model_evaluation.py")
        command = [sys.executable, "-B", str(script), str(ledger), str(card), str(output)]
        subprocess.run(command, check=True, capture_output=True)

        self.assertEqual({path.name for path in output.iterdir()}, {"evaluation.json", "cost-evidence.json"})
        priced = json.loads((output / "evaluation.json").read_bytes())
        evidence = json.loads((output / "cost-evidence.json").read_bytes())
        self.assertEqual([Decimal(attempt["cost_usd"]) for attempt in priced["attempts"]],
                         [Decimal("0.00033"), Decimal("0.000165")])
        self.assertEqual(evidence["input_evaluation_sha256"], sha256(inputs[ledger]))
        self.assertEqual({path: path.read_bytes() for path in inputs}, inputs)

        (output / "sentinel.txt").write_text("existing output\n", encoding="utf-8")
        original_output = {path: path.read_bytes() for path in output.iterdir()}
        repeated = subprocess.run(command, capture_output=True)
        self.assertNotEqual(repeated.returncode, 0)
        self.assertEqual({path: path.read_bytes() for path in output.iterdir()}, original_output)
        self.assertEqual({path: path.read_bytes() for path in inputs}, inputs)


if __name__ == "__main__":
    unittest.main()
