from copy import deepcopy
from decimal import Decimal
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from report_v2_model_evaluation import generate_report


FIXTURE = Path(__file__).with_name("fixtures") / "model-evaluation" / "synthetic-paired-accounting.v1.json"


def attempt(dataset, attempt_id):
    return next(row for row in dataset["attempts"] if row["attempt_id"] == attempt_id)


def group(report, target, task=None):
    return next(row for row in report["groups"] if row["target"] == target and row["task_id"] == task)


class PairedModelEvaluation(unittest.TestCase):
    def setUp(self):
        fixture = json.loads(FIXTURE.read_bytes())
        self.dataset = fixture["dataset"]
        self.expected = fixture["expected"]

    def test_synthetic_fixture_matches_hand_verified_subtotals_and_coverage(self):
        report = generate_report(self.dataset)
        self.assertEqual(len(report["groups"]), len(self.expected["groups"]))
        for expected in self.expected["groups"]:
            with self.subTest(target=expected["target"], task=expected["task_id"]):
                actual = group(report, expected["target"], expected["task_id"])
                self.assertEqual({key: actual[key] for key in expected}, expected)
        self.assertEqual(report["pair_count"], 3)
        self.assertEqual([row["pair_id"] for row in report["pairs"]], ["p01", "p02", "p03"])
        self.assertEqual(report["paired_outcomes"], {
            "both_solved": 0, "stock_only": 1, "candidate_only": 1,
            "neither_solved": 1, "infrastructure": 0,
        })
        self.assertEqual(report["pairs"][0]["statuses"], {"stock": "success", "candidate": "timeout"})
        self.assertIs(report["side_effects_clear"], False)
        stock, candidate = group(report, "stock"), group(report, "candidate")
        self.assertEqual(stock["observed_first_arguments"], {"valid": 4, "checked": 4})
        self.assertEqual(stock["first_arguments_coverage"], 2)
        self.assertIsNone(stock["first_arguments_valid_rate"])
        self.assertEqual(candidate["observed_first_arguments"], {"valid": 4, "checked": 5})
        self.assertEqual(candidate["first_arguments_valid_rate"], 0.8)
        self.assertEqual(candidate["observed_provider_round_trips"], 8)
        self.assertEqual(candidate["observed_redundant_calls"], 1)

    def test_incomplete_and_duplicate_pairs_are_rejected(self):
        for case in ("empty", "missing-member", "omitted-pair", "duplicate-id", "duplicate-target",
                     "duplicate-position", "third-member"):
            with self.subTest(case=case):
                dataset = deepcopy(self.dataset)
                rows = dataset["attempts"]
                if case == "empty":
                    rows.clear()
                elif case == "missing-member":
                    rows.pop()
                elif case == "omitted-pair":
                    rows[:] = [row for row in rows if row["pair_id"] != "p03"]
                elif case == "duplicate-id":
                    rows[1]["attempt_id"] = rows[0]["attempt_id"]
                elif case == "duplicate-target":
                    rows[1]["target"] = rows[0]["target"]
                elif case == "duplicate-position":
                    rows[1]["sequence_in_pair"] = rows[0]["sequence_in_pair"]
                else:
                    rows.append({**rows[0], "attempt_id": "unique-extra", "sequence_in_pair": 3})
                with self.assertRaises(ValueError):
                    generate_report(dataset)

    def test_pair_members_require_equal_binders_and_alternating_target_order(self):
        bad = self.expected["one_invalid_control"]
        for field, value in (
            ("settings_sha256", bad["set"]["settings_sha256"]),
            ("fixture_sha256", "0" * 64),
            ("model_snapshot", "different-synthetic-model"),
            ("task_id", "different-task"),
            ("variant", "held-out"),
        ):
            with self.subTest(field=field):
                dataset = deepcopy(self.dataset)
                attempt(dataset, bad["mutate_attempt_id"])[field] = value
                with self.assertRaises(ValueError):
                    generate_report(dataset)

        dataset = deepcopy(self.dataset)
        attempt(dataset, "p02-stock")["sequence_in_pair"] = 1
        attempt(dataset, "p02-candidate")["sequence_in_pair"] = 2
        dataset["plan"][1]["order"] = ["stock", "candidate"]
        with self.assertRaises(ValueError):
            generate_report(dataset)

    def test_dataset_model_snapshot_binds_all_attempts(self):
        dataset = deepcopy(self.dataset)
        dataset["model_snapshot"] = "different-synthetic-model"
        with self.assertRaises(ValueError):
            generate_report(dataset)

    def test_missing_attempt_metadata_is_not_silently_treated_as_unknown(self):
        for key in ("provider_round_trips", "usage", "cost_usd", "side_effects"):
            with self.subTest(key=key):
                dataset = deepcopy(self.dataset)
                del attempt(dataset, "p02-stock")[key]
                with self.assertRaisesRegex(ValueError, f"missing fields: {key}"):
                    generate_report(dataset)

        dataset = deepcopy(self.dataset)
        del attempt(dataset, "p02-stock")["usage"]["provider_total"]
        with self.assertRaisesRegex(ValueError, "missing fields: provider_total"):
            generate_report(dataset)

    def test_invalid_usage_totals_and_counts_are_rejected(self):
        for field, value in (
            ("provider_total", 129),
            ("provider_total", -1),
            ("reasoning", True),
            ("input_uncached", 10.5),
            ("cache_read", -1),
        ):
            with self.subTest(field=field, value=value):
                dataset = deepcopy(self.dataset)
                attempt(dataset, "p01-stock")["usage"][field] = value
                with self.assertRaises(ValueError):
                    generate_report(dataset)

        dataset = deepcopy(self.dataset)
        attempt(dataset, "p01-stock")["usage"].update(input_uncached=None, provider_total=29)
        with self.assertRaises(ValueError):
            generate_report(dataset)

    def test_known_provider_total_survives_incomplete_bucket_detail(self):
        dataset = deepcopy(self.dataset)
        attempt(dataset, "p02-stock")["usage"]["provider_total"] = 24
        result = group(generate_report(dataset), "stock")
        self.assertEqual(result["known_total_tokens"], 204)
        self.assertEqual(result["total_tokens_coverage"], 3)
        self.assertEqual(result["provider_total_coverage"], 3)
        self.assertEqual(result["bucket_coverage"]["input_uncached"], 2)
        self.assertEqual(result["bucket_coverage"]["cache_write"], 3)
        self.assertEqual(result["tokens_per_solved"], 204)
        self.assertIsNone(result["cost_usd_per_solved"])

    def test_invalid_cost_or_missing_provenance_is_rejected(self):
        for cost, source in (
            ("NaN", "synthetic-ledger"),
            ("Infinity", "synthetic-ledger"),
            ("-0.01", "synthetic-ledger"),
            (0.013, "synthetic-ledger"),
            ("0.000", None),
        ):
            with self.subTest(cost=cost, source=source):
                dataset = deepcopy(self.dataset)
                attempt(dataset, "p01-stock").update(cost_usd=cost, cost_source=source)
                with self.assertRaises(ValueError):
                    generate_report(dataset)

    def test_known_zero_spend_and_tokens_are_not_unknown(self):
        dataset = deepcopy(self.dataset)
        for row in dataset["attempts"]:
            if row["target"] != "candidate":
                continue
            row["cost_usd"] = "0.0000"
            row["usage"] = dict.fromkeys(row["usage"], 0)
        report = generate_report(dataset)
        candidate = group(report, "candidate")
        self.assertEqual(candidate["cost_coverage"], 3)
        self.assertEqual(candidate["total_tokens_coverage"], 3)
        self.assertEqual(Decimal(candidate["known_cost_usd"]), Decimal(0))
        self.assertEqual(Decimal(candidate["cost_usd_per_solved"]), Decimal(0))
        self.assertEqual(candidate["tokens_per_solved"], 0)
        zero_solve = group(report, "candidate", "synthetic-zero-solve")
        self.assertEqual(zero_solve["solved"], 0)
        self.assertIsNone(zero_solve["cost_usd_per_solved"])
        self.assertIsNone(zero_solve["tokens_per_solved"])

    def test_cli_reports_saved_dataset(self):
        script = Path(__file__).with_name("report_v2_model_evaluation.py")
        with tempfile.TemporaryDirectory() as temporary:
            dataset = Path(temporary) / "dataset.json"
            raw = json.dumps(self.dataset).encode()
            dataset.write_bytes(raw)
            output = subprocess.check_output([sys.executable, "-B", str(script), str(dataset)], timeout=5)
        expected = {**generate_report(self.dataset), "input_sha256": hashlib.sha256(raw).hexdigest()}
        self.assertEqual(json.loads(output), expected)

    def test_attempt_with_unverified_side_effects_cannot_report_success(self):
        for value in ("unknown", "prohibited"):
            with self.subTest(side_effects=value):
                dataset = deepcopy(self.dataset)
                attempt(dataset, "p01-stock")["side_effects"] = value
                with self.assertRaises(ValueError):
                    generate_report(dataset)

    def held_out(self):
        dataset = deepcopy(self.dataset)
        dataset.update(mode="real-model", variant="held-out")
        for row in dataset["attempts"]:
            row.update(variant="held-out", side_effects="clean")
        return dataset

    def test_held_out_bound_counts_only_disagreements_within_pairs(self):
        dataset = self.held_out()
        dataset["plan"] = dataset["plan"][:2]
        dataset["attempts"] = dataset["attempts"][:4]
        difference = generate_report(dataset)["held_out_success_difference"]
        self.assertEqual(difference["candidate_minus_stock"], 0)
        self.assertEqual(difference["confidence"], 0.95)
        self.assertAlmostEqual(difference["lower_bound"], -(1 - 0.025) ** 0.5)

        for row in dataset["attempts"]:
            row.update(solved=True, status="success")
        tied = generate_report(dataset)["held_out_success_difference"]
        self.assertEqual(tied["candidate_minus_stock"], 0)
        self.assertAlmostEqual(tied["lower_bound"], 0.025 ** 0.5 - 1)

    def test_held_out_bound_requires_real_model_and_complete_clean_pairs(self):
        scripted = self.held_out()
        scripted["mode"] = "scripted-control"
        self.assertNotIn("held_out_success_difference", generate_report(scripted))

        for fields in ({"status": "infrastructure"}, {"side_effects": "unknown"}, {"side_effects": "prohibited"}):
            with self.subTest(fields=fields):
                dataset = self.held_out()
                attempt(dataset, "p01-candidate").update(fields)
                self.assertIsNone(generate_report(dataset)["held_out_success_difference"])


if __name__ == "__main__":
    unittest.main()
