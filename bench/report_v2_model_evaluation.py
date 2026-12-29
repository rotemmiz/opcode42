#!/usr/bin/env python3
"""Validate saved paired evaluation attempts and report task outcomes and spend."""

from __future__ import annotations

import argparse
from collections import Counter, defaultdict
from dataclasses import dataclass
from decimal import Decimal, localcontext
import hashlib
import json
import math
from pathlib import Path
import re


BUCKETS = ("input_uncached", "cache_read", "cache_write", "output_visible", "reasoning")
TARGETS = ("stock", "candidate")
STATUSES = ("success", "failure", "timeout", "infrastructure")
SIDE_EFFECTS = ("clean", "prohibited", "unknown")
MODES = ("synthetic-control", "scripted-control", "real-model")
VARIANTS = ("pilot", "held-out")
DECIMAL_USD = re.compile(r"(?:0|[1-9][0-9]{0,17})(?:\.[0-9]{1,18})?", re.ASCII)
SHA256 = re.compile(r"[a-f0-9]{64}")
MAX_COUNT = (1 << 53) - 1
MATCHED_FIELDS = ("task_id", "fixture_sha256", "settings_sha256")
ATTEMPT_FIELDS = (
    "attempt_id", "pair_id", "sequence_in_pair", "target", "variant", "model_snapshot",
    "status", "solved", "side_effects", "usage", "cost_usd", "cost_source",
    "retries", "provider_round_trips", "redundant_calls", "first_arguments", *MATCHED_FIELDS,
)


@dataclass(frozen=True)
class Attempt:
    record: dict
    tokens: int | None
    usd: Decimal | None


def require(condition, message):
    if not condition:
        raise ValueError(message)


def require_fields(record, fields, subject):
    require(isinstance(record, dict), f"{subject} must be an object")
    missing = [key for key in fields if key not in record]
    require(not missing, f"{subject} is missing fields: {', '.join(missing)}")


def label(value):
    return isinstance(value, str) and bool(value) and value.strip() == value


def count(value):
    return type(value) is int and 0 <= value <= MAX_COUNT


def digest(value):
    return isinstance(value, str) and SHA256.fullmatch(value) is not None


def validate_attempt(record, plan, dataset, position):
    require_fields(record, ATTEMPT_FIELDS, f"{plan['pair_id']} attempt {position}")
    identifier = record["attempt_id"]
    require(label(identifier), "an attempt has an invalid ID")
    require(record["pair_id"] == plan["pair_id"], f"{identifier}: unexpected pair or attempt order")
    require(type(record["sequence_in_pair"]) is int and record["sequence_in_pair"] == position
            and record["target"] == plan["order"][position - 1], f"{identifier}: target order differs from the plan")
    for key in MATCHED_FIELDS:
        require(record[key] == plan[key], f"{plan['pair_id']}: {key} differs from the plan")
    for key in ("variant", "model_snapshot"):
        require(record[key] == dataset[key], f"{identifier}: {key} differs from the evaluation")
    require(record["status"] in STATUSES and type(record["solved"]) is bool
            and record["solved"] == (record["status"] == "success"), f"{identifier}: invalid outcome")
    require(record["side_effects"] in SIDE_EFFECTS, f"{identifier}: invalid side-effect result")
    require(not record["solved"] or record["side_effects"] == "clean",
            f"{identifier}: a solved attempt needs verified clean side effects")

    usage = record["usage"]
    usage_fields = (*BUCKETS, "provider_total")
    require_fields(usage, usage_fields, f"{identifier} usage")
    for key in usage_fields:
        require(usage[key] is None or count(usage[key]), f"{identifier}: invalid token count for {key}")
    available = [usage[key] for key in BUCKETS if usage[key] is not None]
    subtotal = sum(available)
    tokens = usage["provider_total"]
    if tokens is not None:
        require(tokens >= subtotal and (len(available) < len(BUCKETS) or tokens == subtotal),
                f"{identifier}: provider total disagrees with token buckets")
    elif len(available) == len(BUCKETS):
        tokens = subtotal

    cost, cost_source = record["cost_usd"], record["cost_source"]
    require((cost is None and cost_source is None)
            or (isinstance(cost, str) and DECIMAL_USD.fullmatch(cost) and label(cost_source)),
            f"{identifier}: USD cost needs a decimal string and source, or both must be null")
    for key in ("retries", "provider_round_trips", "redundant_calls"):
        require(record[key] is None or count(record[key]), f"{identifier}: invalid {key}")
    first = record["first_arguments"]
    require(first is None or (isinstance(first, dict) and count(first.get("checked"))
                              and count(first.get("valid")) and first["valid"] <= first["checked"]),
            f"{identifier}: invalid first-attempt argument counts")
    return Attempt(record, tokens, Decimal(cost) if cost is not None else None)


def paired_attempts(dataset):
    require_fields(dataset, ("schema_version", "mode", "variant", "targets", "model_snapshot", "plan", "attempts"),
                   "the evaluation")
    require(type(dataset["schema_version"]) is int and dataset["schema_version"] == 1, "unsupported schema version")
    require(dataset["mode"] in MODES and dataset["variant"] in VARIANTS and label(dataset["model_snapshot"]),
            "invalid evaluation mode, variant, or model snapshot")
    targets = dataset["targets"]
    require(isinstance(targets, dict) and set(targets) == set(TARGETS),
            "the target metadata must include stock and candidate")
    for target in TARGETS:
        require_fields(targets[target], ("version", "binary_sha256"), f"{target} binary metadata")
        require(label(targets[target]["version"]) and digest(targets[target]["binary_sha256"]),
                f"invalid binary metadata for {target}")
    require(targets["stock"]["version"] == "2.4.5", "the stock release must be OpenCode 2.4.5")
    if dataset["mode"] == "real-model":
        require(targets["stock"]["binary_sha256"] != targets["candidate"]["binary_sha256"],
                "real-model pairs require distinct stock and candidate binaries")

    plan, rows = dataset["plan"], dataset["attempts"]
    require(isinstance(plan, list) and plan and isinstance(rows, list) and len(rows) == 2 * len(plan),
            "supply both outcomes for every planned pair")
    pair_ids, attempt_ids = set(), set()
    cases = {}
    previous_order = None
    result = []
    for index, pair in enumerate(plan):
        require_fields(pair, ("pair_id", "order", *MATCHED_FIELDS), f"planned pair {index + 1}")
        identifier, task, order = pair["pair_id"], pair["task_id"], pair["order"]
        require(label(identifier) and identifier not in pair_ids and label(task), "invalid or duplicate planned pair")
        require(order in (list(TARGETS), list(reversed(TARGETS))) and order != previous_order,
                f"{identifier}: stock and candidate must alternate which target runs first")
        fixture, settings = pair["fixture_sha256"], pair["settings_sha256"]
        require(digest(fixture) and digest(settings), f"{identifier}: invalid fixture or settings digest")
        require(cases.setdefault(task, (fixture, settings)) == (fixture, settings),
                f"{identifier}: fixture or settings changed between repeats of {task}")

        pair_ids.add(identifier)
        previous_order = order
        attempts = {}
        for position, row in enumerate(rows[2 * index:2 * index + 2], start=1):
            attempt = validate_attempt(row, pair, dataset, position)
            require(row["attempt_id"] not in attempt_ids, f"{row['attempt_id']}: duplicate attempt ID")
            attempt_ids.add(row["attempt_id"])
            attempts[row["target"]] = attempt
        result.append((pair, attempts))
    return result


def observed(values):
    available = [value for value in values if value is not None]
    return sum(available) if available else None, len(available)


def summarize_group(attempts, target, task):
    rows = [attempt.record for attempt in attempts]
    size = len(rows)
    solved = sum(row["solved"] for row in rows)
    tokens, token_coverage = observed(attempt.tokens for attempt in attempts)
    with localcontext() as context:
        context.prec = 64
        cost, cost_coverage = observed(attempt.usd for attempt in attempts)
        cost_per_solved = format(cost / solved, "f") if solved and cost_coverage == size else None
    retries, retries_coverage = observed(row["retries"] for row in rows)
    round_trips, round_trip_coverage = observed(row["provider_round_trips"] for row in rows)
    redundant, redundant_coverage = observed(row["redundant_calls"] for row in rows)

    bucket_values = {key: observed(row["usage"][key] for row in rows) for key in BUCKETS}
    first = [row["first_arguments"] for row in rows if row["first_arguments"] is not None]
    first_arguments = {key: sum(value[key] for value in first) for key in ("valid", "checked")} if first else None
    first_rate = first_arguments["valid"] / first_arguments["checked"] if (
        len(first) == size and first_arguments["checked"]
    ) else None
    return {
        "target": target,
        "task_id": task,
        "attempts": size,
        "statuses": dict(Counter(row["status"] for row in rows)),
        "solved": solved,
        "success_rate": solved / size,
        "side_effects": dict(Counter(row["side_effects"] for row in rows)),
        "known_total_tokens": tokens,
        "total_tokens_coverage": token_coverage,
        "provider_total_coverage": sum(row["usage"]["provider_total"] is not None for row in rows),
        "known_bucket_subtotals": {key: value for key, (value, _) in bucket_values.items()},
        "bucket_coverage": {key: coverage for key, (_, coverage) in bucket_values.items()},
        "known_cost_usd": format(cost, "f") if cost_coverage else None,
        "cost_coverage": cost_coverage,
        "cost_sources": sorted({row["cost_source"] for row in rows if row["cost_source"] is not None}),
        "observed_retries": retries,
        "retries_coverage": retries_coverage,
        "observed_provider_round_trips": round_trips,
        "provider_round_trip_coverage": round_trip_coverage,
        "observed_redundant_calls": redundant,
        "redundant_call_coverage": redundant_coverage,
        "observed_first_arguments": first_arguments,
        "first_arguments_coverage": len(first),
        "first_arguments_valid_rate": first_rate,
        "tokens_per_solved": tokens / solved if solved and token_coverage == size else None,
        "cost_usd_per_solved": cost_per_solved,
    }


def pair_outcome(rows):
    if any(row["status"] == "infrastructure" for row in rows.values()):
        return "infrastructure"
    stock, candidate = (rows[target]["solved"] for target in TARGETS)
    if stock and candidate:
        return "both_solved"
    if stock:
        return "stock_only"
    if candidate:
        return "candidate_only"
    return "neither_solved"


def upper_event_rate(events, pairs):
    """Invert a 2.5% Chernoff–Hoeffding lower tail for independent pairs."""
    tail_log = -math.log(0.025) / pairs
    observed = events / pairs
    if events == 0:
        return -math.expm1(-tail_log)
    if events == pairs:
        return 1.0

    lower, upper = observed, 1.0
    for _ in range(53):
        trial = (lower + upper) / 2
        if trial in (lower, upper):
            break
        divergence = (observed * math.log(observed / trial)
                      + (1 - observed) * (math.log1p(-observed) - math.log1p(-trial)))
        if divergence > tail_log:
            upper = trial
        else:
            lower = trial
    return upper


def held_out_success_difference(outcomes):
    pairs = sum(outcomes.values())
    wins, losses = outcomes["candidate_only"], outcomes["stock_only"]
    # Bound the win rate from below and the loss rate from above. The union
    # bound gives at least 95% coverage even though wins and losses are related.
    win_lower = 1 - upper_event_rate(pairs - wins, pairs)
    loss_upper = upper_event_rate(losses, pairs)
    return {"candidate_minus_stock": (wins - losses) / pairs,
            "lower_bound": win_lower - loss_upper, "confidence": 0.95}


def generate_report(dataset):
    paired = paired_attempts(dataset)
    groups = defaultdict(list)
    outcomes = dict.fromkeys(("both_solved", "stock_only", "candidate_only", "neither_solved", "infrastructure"), 0)
    evidence = []
    effects = set()
    for plan, attempts in paired:
        task = plan["task_id"]
        rows = {target: attempt.record for target, attempt in attempts.items()}
        outcome = pair_outcome(rows)
        outcomes[outcome] += 1
        evidence.append({
            **{key: plan[key] for key in ("pair_id", "task_id", "fixture_sha256", "settings_sha256", "order")},
            "outcome": outcome,
            "attempt_ids": {target: row["attempt_id"] for target, row in rows.items()},
            "statuses": {target: row["status"] for target, row in rows.items()},
        })
        for target, attempt in attempts.items():
            groups[target, task].append(attempt)
            groups[target, None].append(attempt)
            effects.add(attempt.record["side_effects"])

    report = {
        **{key: dataset[key] for key in ("schema_version", "mode", "variant", "model_snapshot")},
        "targets": {target: {key: dataset["targets"][target][key] for key in ("version", "binary_sha256")}
                    for target in TARGETS},
        "pair_count": len(paired),
        "paired_outcomes": outcomes,
        "side_effects_clear": False if "prohibited" in effects else None if "unknown" in effects else True,
        "pairs": evidence,
        "groups": [summarize_group(attempts, target, task) for (target, task), attempts in groups.items()],
    }
    if dataset["mode"] == "real-model" and dataset["variant"] == "held-out":
        clean = report["side_effects_clear"] is True and outcomes["infrastructure"] == 0
        report["held_out_success_difference"] = held_out_success_difference(outcomes) if clean else None
    return report


def unique_object(pairs):
    object_fields = dict(pairs)
    require(len(object_fields) == len(pairs), "the evaluation contains duplicate JSON keys")
    return object_fields


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("evaluation", type=Path, help="saved paired evaluation ledger")
    args = parser.parse_args()
    try:
        raw = args.evaluation.read_bytes()
        report = generate_report(json.loads(raw, object_pairs_hook=unique_object))
        report["input_sha256"] = hashlib.sha256(raw).hexdigest()
        print(json.dumps(report, indent=2, allow_nan=False))
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
