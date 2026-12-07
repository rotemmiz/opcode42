"""Parse an approved linear USD rate card and price disjoint receipt usage."""

from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime, timezone
import re
from types import MappingProxyType
from typing import Mapping

from report_v2_model_evaluation import BUCKETS, count


UNIT_TOKENS = 1_000_000
USD_ATOMS = 10**18
RATE_SCALE = 12
MAX_USD_ATOMS = 10**18 * USD_ATOMS - 1
CARD_FIELDS = {
    "schema_version", "currency", "unit_tokens", "scope", "valid_from", "valid_until",
    "source_reference", "rates_usd_per_million", "non_billable",
}
SCOPE_FIELDS = {"provider", "api_product", "model_snapshot", "service_tier", "billing_scope"}
TIMESTAMP = re.compile(r"([0-9]{4}-[0-9]{2}-[0-9]{2}[Tt][0-9]{2}:[0-9]{2}:[0-9]{2})"
                       r"(?:\.([0-9]{1,6}))?(?:[Zz]|\+00:00)", re.ASCII)
RATE = re.compile(r"(?:0|[1-9][0-9]*)(?:\.[0-9]{1,12})?", re.ASCII)


@dataclass(frozen=True)
class RateCard:
    scope: Mapping[str, str]
    valid_from: datetime
    valid_until: datetime
    source_reference: str
    rate_atoms: Mapping[str, int | None]
    non_billable: Mapping[str, str]


def parse_billing_time(value):
    """Parse an explicit UTC RFC3339 timestamp without truncating precision."""
    match = TIMESTAMP.fullmatch(value) if isinstance(value, str) else None
    if match is None:
        raise ValueError("billing timestamp must be UTC RFC3339 with at most six fractional digits")
    whole, fractional = match.groups()
    microseconds = int((fractional or "").ljust(6, "0"))
    try:
        return datetime.fromisoformat(whole).replace(microsecond=microseconds, tzinfo=timezone.utc)
    except ValueError as error:
        raise ValueError("invalid billing timestamp") from error


def nonempty_text(value):
    return isinstance(value, str) and bool(value) and value == value.strip() and value.isprintable()


def rate_atoms(value):
    if not isinstance(value, str) or not RATE.fullmatch(value):
        raise ValueError("rate must be a nonnegative decimal string with at most 12 fractional digits")
    whole, _, fraction = value.partition(".")
    # Scaling USD per million by 10^12 yields exactly 10^-18 USD per token.
    return int(whole + fraction.ljust(RATE_SCALE, "0"))


def parse_rate_card(value):
    if not isinstance(value, dict) or value.keys() != CARD_FIELDS:
        raise ValueError("rate card must contain exactly the version 1 fields")
    if (type(value["schema_version"]) is not int or value["schema_version"] != 1
            or value["currency"] != "USD"
            or type(value["unit_tokens"]) is not int or value["unit_tokens"] != UNIT_TOKENS):
        raise ValueError("rate card must use schema version 1 and USD per million tokens")

    scope = value["scope"]
    if (not isinstance(scope, dict) or scope.keys() != SCOPE_FIELDS
            or not all(nonempty_text(field) and "*" not in field for field in scope.values())):
        raise ValueError("rate card must identify one concrete billing scope")
    valid_from = parse_billing_time(value["valid_from"])
    valid_until = parse_billing_time(value["valid_until"])
    if valid_from >= valid_until:
        raise ValueError("rate card validity interval must be nonempty")
    source = value["source_reference"]
    if not nonempty_text(source):
        raise ValueError("rate card must provide its approved source reference")

    rates = value["rates_usd_per_million"]
    if not isinstance(rates, dict) or rates.keys() != set(BUCKETS):
        raise ValueError("rate card must price or explicitly exempt each disjoint token bucket")
    non_billable = value["non_billable"]
    exempt = {key for key, rate in rates.items() if rate is None}
    if (not isinstance(non_billable, dict) or non_billable.keys() != exempt
            or not all(nonempty_text(reason) for reason in non_billable.values())):
        raise ValueError("rate card must document exactly the buckets with null rates")

    atoms = {key: rate_atoms(rate) if rate is not None else None for key, rate in rates.items()}
    return RateCard(
        MappingProxyType(dict(scope)), valid_from, valid_until, source,
        MappingProxyType(atoms), MappingProxyType(dict(non_billable)),
    )


def price_usage(card, usage):
    """Price authoritative disjoint usage or return None for an unknown charge."""
    if (not isinstance(usage, dict) or any(key not in usage for key in BUCKETS)
            or not all(usage[key] is None or count(usage[key]) for key in BUCKETS)):
        raise ValueError("usage must provide a nonnegative count or null for each disjoint token bucket")

    total = 0
    for key in BUCKETS:
        tokens, rate = usage[key], card.rate_atoms[key]
        if rate is None:
            if tokens is not None and tokens > 0:
                return None
        elif rate > 0:
            if tokens is None:
                return None
            total += tokens * rate
    return total


def format_usd(atoms):
    if type(atoms) is not int or not 0 <= atoms <= MAX_USD_ATOMS:
        raise ValueError("USD amount exceeds the reporter's supported decimal range")
    whole, fraction = divmod(atoms, USD_ATOMS)
    if fraction:
        return f"{whole}.{fraction:018d}".rstrip("0")
    return str(whole)
