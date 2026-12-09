from copy import deepcopy
from datetime import datetime, timezone
import unittest

from model_rate_card import format_usd, parse_billing_time, parse_rate_card, price_usage
from report_v2_model_evaluation import MAX_COUNT


def synthetic_card():
    return {
        "schema_version": 1,
        "currency": "USD",
        "unit_tokens": 1_000_000,
        "scope": {
            "provider": "synthetic-provider",
            "api_product": "chat-completions",
            "model_snapshot": "synthetic-model-v1",
            "service_tier": "fixture-tier",
            "billing_scope": "fixture-account",
        },
        "valid_from": "2030-01-01T00:00:00Z",
        "valid_until": "2030-02-01T00:00:00Z",
        "source_reference": "Synthetic arithmetic control",
        "rates_usd_per_million": {
            "input_uncached": "2.5",
            "cache_read": "0.5",
            "cache_write": None,
            "output_visible": "7",
            "reasoning": "8",
        },
        "non_billable": {"cache_write": "The synthetic product never writes a cache."},
    }


def usage(**updates):
    return {"input_uncached": 75, "cache_read": 45, "cache_write": None,
            "output_visible": 29, "reasoning": 11, **updates}


class RateCardTests(unittest.TestCase):
    def test_parse_copies_and_freezes_scope_rates_and_exemption(self):
        value = synthetic_card()
        card = parse_rate_card(value)
        self.assertEqual(card.scope, value["scope"])
        self.assertEqual(card.source_reference, value["source_reference"])
        self.assertEqual(card.valid_from, datetime(2030, 1, 1, tzinfo=timezone.utc))
        self.assertEqual(card.valid_until, datetime(2030, 2, 1, tzinfo=timezone.utc))
        self.assertEqual(card.rate_atoms["input_uncached"], 2_500_000_000_000)
        for field, key in ((card.scope, "provider"), (card.rate_atoms, "input_uncached"),
                           (card.non_billable, "cache_write")):
            with self.subTest(key=key), self.assertRaises(TypeError):
                field[key] = "not immutable"
        value["scope"]["provider"] = "edited input"
        value["rates_usd_per_million"]["input_uncached"] = "20"
        value["non_billable"]["cache_write"] = "edited reason"
        self.assertEqual(card.scope["provider"], "synthetic-provider")
        self.assertEqual(card.rate_atoms["input_uncached"], 2_500_000_000_000)
        self.assertEqual(card.non_billable["cache_write"], "The synthetic product never writes a cache.")

    def test_billing_time_exact_microseconds_and_utc_offset(self):
        expected = datetime(2030, 1, 2, 3, 4, 5, 123456, tzinfo=timezone.utc)
        self.assertEqual(parse_billing_time("2030-01-02T03:04:05.123456Z"), expected)
        self.assertEqual(parse_billing_time("2030-01-02T03:04:05.123456+00:00"), expected)
        self.assertEqual(parse_billing_time("2030-01-02T03:04:05.1Z").microsecond, 100000)
        self.assertEqual(parse_billing_time("2030-01-02T03:04:05Z").microsecond, 0)
        for bad in (None, "2030-01-02T03:04:05", "2030-01-02T03:04:05+01:00",
                    "2030-01-02T03:04:05-00:00", "2030-01-02T03:04:05.1234567Z",
                    "2030-02-30T03:04:05Z", "2030-01-02 03:04:05Z"):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                parse_billing_time(bad)

    def test_rejects_invalid_card_fields_and_validity(self):
        for field, value in (
            ("schema_version", True), ("schema_version", 2), ("currency", "EUR"),
            ("unit_tokens", 1_000_000.0), ("unit_tokens", 1000),
            ("source_reference", " "), ("valid_until", "2030-01-01T00:00:00Z"),
            ("valid_from", "2030-03-01T00:00:00Z"), ("unrecognized", None),
        ):
            with self.subTest(field=field, value=value), self.assertRaises(ValueError):
                parse_rate_card({**synthetic_card(), field: value})
        value = synthetic_card()
        del value["source_reference"]
        with self.assertRaises(ValueError):
            parse_rate_card(value)

    def test_rejects_invalid_scope(self):
        for change in ({"provider": ""}, {"provider": "*"}, {"provider": " provider "},
                       {"model_snapshot": 1}, {"wildcard": "scope"}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                value = synthetic_card()
                value["scope"].update(change)
                parse_rate_card(value)

    def test_rejects_malformed_rates_and_incomplete_exemptions(self):
        for bad_rate in (True, 0.0, "-0", "+1", "01", "NaN", "1e-3", "0.0000000000001"):
            with self.subTest(rate=bad_rate), self.assertRaises(ValueError):
                value = synthetic_card()
                value["rates_usd_per_million"]["output_visible"] = bad_rate
                parse_rate_card(value)

        for reasons in ({}, {"cache_write": ""}, {"cache_write": "N/A", "reasoning": "Unexpected"}):
            with self.subTest(reasons=reasons), self.assertRaises(ValueError):
                parse_rate_card({**synthetic_card(), "non_billable": reasons})

        value = synthetic_card()
        del value["rates_usd_per_million"]["reasoning"]
        with self.assertRaises(ValueError):
            parse_rate_card(value)

    def test_exact_synthetic_prices_use_disjoint_buckets_only(self):
        card = parse_rate_card(synthetic_card())
        atoms = price_usage(card, usage(provider_total=10**30))
        self.assertEqual(atoms, 501_000_000_000_000)
        self.assertEqual(format_usd(atoms), "0.000501")

        value = synthetic_card()
        for key in value["rates_usd_per_million"]:
            if key != "cache_write":
                value["rates_usd_per_million"][key] = "0"
        value["rates_usd_per_million"]["reasoning"] = "0.000000000001"
        card = parse_rate_card(value)
        self.assertEqual(price_usage(card, usage(reasoning=1)), 1)
        self.assertEqual(format_usd(price_usage(card, usage(reasoning=1))), "0.000000000000000001")

    def test_unknown_charges_and_explicit_zero_are_distinct(self):
        card = parse_rate_card(synthetic_card())
        for effect in ({"cache_write": 1}, {"reasoning": None}, {"cache_read": None}):
            with self.subTest(effect=effect):
                self.assertIsNone(price_usage(card, usage(**effect)))
        self.assertEqual(price_usage(card, usage(cache_write=0)), price_usage(card, usage(cache_write=None)))
        self.assertEqual(price_usage(card, usage(input_uncached=0, cache_read=0, output_visible=0, reasoning=0)), 0)

        value = synthetic_card()
        value["rates_usd_per_million"]["reasoning"] = "0"
        card = parse_rate_card(value)
        self.assertEqual(price_usage(card, usage(reasoning=None)), price_usage(card, usage(reasoning=0)))

    def test_validation_covers_all_usage_buckets_even_if_first_is_unknown(self):
        card = parse_rate_card(synthetic_card())
        for count in (False, -1, 1.0, MAX_COUNT + 1, "1"):
            with self.subTest(count=count), self.assertRaises(ValueError):
                price_usage(card, usage(input_uncached=None, reasoning=count))
        missing = deepcopy(usage())
        del missing["cache_write"]
        with self.assertRaises(ValueError):
            price_usage(card, missing)

    def test_reporter_decimal_boundaries(self):
        max_atoms = 10**36 - 1
        self.assertEqual(format_usd(max_atoms), "999999999999999999.999999999999999999")
        self.assertEqual(format_usd(10**18), "1")
        self.assertEqual(format_usd(0), "0")
        for invalid in (-1, True, 0.0, max_atoms + 1):
            with self.subTest(atoms=invalid), self.assertRaises(ValueError):
                format_usd(invalid)


if __name__ == "__main__":
    unittest.main()
