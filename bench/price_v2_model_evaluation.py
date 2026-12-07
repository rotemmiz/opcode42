#!/usr/bin/env python3
"""Price saved paired V2 provider receipts with a frozen USD rate card."""

from __future__ import annotations

import argparse
from collections import Counter
from dataclasses import dataclass
import hashlib
import json
from pathlib import Path
from tempfile import TemporaryDirectory

from model_pair_outcome import provider_request_bodies
from model_provider_usage import completion_payloads, inspect_chat_response, parse_json, read_response_journal, summarize_usage
from model_rate_card import format_usd, parse_billing_time, parse_rate_card, price_usage
from report_v2_model_evaluation import digest, label, paired_attempts, require


def sha256(raw):
    return hashlib.sha256(raw).hexdigest()


@dataclass(frozen=True)
class Capture:
    digests: dict
    contexts: list
    requests: list
    responses: list
    usage: list


def bound_capture(path, attempt):
    expected_count = attempt["provider_round_trips"]
    bound_hash = attempt.get("billing_context_sha256")
    require(expected_count is not None and digest(bound_hash), "missing billing context binding or receipt count")
    raw_context = (path / "billing-context.json").read_bytes()
    require(sha256(raw_context) == bound_hash, "billing context digest mismatch")
    context = parse_json(raw_context)
    require(type(context.get("schema_version")) is int and context["schema_version"] == 1,
            "unsupported billing context schema")
    require(context.get("attempt_id") == attempt["attempt_id"], "billing context belongs to another attempt")
    raw_requests = (path / "provider-requests.jsonl").read_bytes()
    raw_responses = (path / "provider-responses.jsonl").read_bytes()
    require(sha256(raw_requests) == context.get("request_journal_sha256")
            and sha256(raw_responses) == context.get("response_journal_sha256"), "provider journal digest mismatch")
    entries = context.get("receipts")
    require(isinstance(entries, list) and len(entries) == expected_count,
            "billing context does not cover the ordered provider receipts")
    for index, entry in enumerate(entries, 1):
        require(isinstance(entry, dict) and type(entry.get("request")) is int and entry["request"] == index,
                "unexpected billing context request index")
        identity = entry.get("provider_request_id")
        require(identity is None or label(identity), "invalid provider request ID")
    requests = provider_request_bodies(raw_requests)
    require(len(requests) == expected_count, "request journal does not cover the ordered provider receipts")
    responses = read_response_journal(raw_responses.splitlines(), expected_count)
    usage = [inspect_chat_response(r.status, r.content_type, r.body, r.body_complete) for r in responses]
    require(summarize_usage(usage)["usage"] == attempt["usage"], "ledger usage differs from the provider receipts")
    digests = {
        "billing_context_sha256": bound_hash,
        "request_journal_sha256": context["request_journal_sha256"],
        "response_journal_sha256": context["response_journal_sha256"],
    }
    return Capture(digests, entries, requests, responses, usage)


def receipt_signature(request, response):
    return sha256(request), sha256(response.body)


def price_receipt(card, context, request, response, usage, duplicate_ids, duplicate_wire):
    if context.get("scope") != card.scope:
        return None, "billing scope differs from the rate card"
    identity = context.get("provider_request_id")
    if identity in duplicate_ids:
        return None, "provider request ID was repeated"
    if identity is None and receipt_signature(request, response) in duplicate_wire:
        return None, "repeated wire receipt has no distinguishing provider request ID"
    try:
        when = parse_billing_time(context.get("billing_time"))
    except ValueError:
        return None, "billing time unavailable"
    if not card.valid_from <= when < card.valid_until:
        return None, "billing time outside the rate card interval"
    if usage["outcome"] != "completed" or not usage["usage_authoritative"]:
        return None, "provider usage unavailable"
    try:
        posted = parse_json(request)
        if not isinstance(posted, dict) or posted.get("model") != card.scope["model_snapshot"]:
            return None, "requested model differs from the rate card"
        payloads = list(completion_payloads(response))
        models = [payload["model"] for payload in payloads if payload.get("model") is not None]
        tiers = [payload["service_tier"] for payload in payloads if payload.get("service_tier") is not None]
        if not models or any(model != card.scope["model_snapshot"] for model in models):
            return None, "wire model differs from the rate card"
        if any(tier != card.scope["service_tier"] for tier in tiers):
            return None, "wire service tier differs from the rate card"
    except (RecursionError, TypeError, ValueError):
        return None, "invalid Chat Completions billing evidence"
    atoms = price_usage(card, usage["usage"])
    return (None, "incomplete billable usage") if atoms is None else (atoms, None)


def price_attempt(attempt, card, capture, error, duplicate_ids, duplicate_wire):
    expected_count = attempt["provider_round_trips"]
    evidence = {"attempt_id": attempt["attempt_id"], "receipt_count": expected_count, "priced_receipts": 0,
                "known_cost_usd": None, "cost_usd": None, "reason": error, "receipts": []}
    if capture is None:
        return evidence
    evidence.update(capture.digests)
    known_atoms = 0
    for context, request, response, usage in zip(capture.contexts, capture.requests, capture.responses, capture.usage):
        atoms, reason = price_receipt(card, context, request, response, usage, duplicate_ids, duplicate_wire)
        try:
            cost = None if atoms is None else format_usd(atoms)
        except ValueError:
            atoms, cost, reason = None, None, "receipt cost exceeds the ledger range"
        if atoms is not None:
            known_atoms += atoms
            evidence["priced_receipts"] += 1
        evidence["receipts"].append({"request": context["request"], "provider_request_id": context.get("provider_request_id"),
                                     "cost_usd": cost, "reason": reason})
    try:
        if evidence["priced_receipts"] or expected_count == 0:
            evidence["known_cost_usd"] = format_usd(known_atoms)
    except ValueError:
        evidence["reason"] = "attempt cost exceeds the ledger range"
        return evidence
    if evidence["priced_receipts"] == expected_count:
        evidence["cost_usd"] = evidence["known_cost_usd"]
    else:
        evidence["reason"] = "incomplete receipt pricing"
    return evidence


def cost_evaluation(dataset, rate_card_bytes, evidence_root):
    """Reconcile ordered receipts without overwriting observed or existing costs."""
    paired_attempts(dataset)
    require(dataset["mode"] in ("real-model", "synthetic-control"), "pricing needs a real-model or synthetic-control ledger")
    rate_hash = sha256(rate_card_bytes)
    require(dataset.get("rate_card_sha256") == rate_hash, "rate card digest differs from the frozen evaluation")
    card = parse_rate_card(parse_json(rate_card_bytes))
    require(card.scope["model_snapshot"] == dataset["model_snapshot"], "rate card model differs from the frozen evaluation")
    captures, ids, wire = [], Counter(), Counter()
    for attempt in dataset["attempts"]:
        require(attempt["cost_usd"] is None and attempt["cost_source"] is None, "evaluation already contains attempt costs")
        name = attempt["attempt_id"]
        require(name not in (".", "..") and "/" not in name and "\\" not in name and "\0" not in name,
                "attempt ID must identify one capture directory")
        try:
            capture = bound_capture(Path(evidence_root) / "attempts" / name, attempt)
        except OSError:
            captures.append((None, "billing evidence unavailable"))
        except (AttributeError, KeyError, RecursionError, TypeError):
            captures.append((None, "invalid billing evidence"))
        except ValueError as error:
            captures.append((None, str(error)))
        else:
            captures.append((capture, None))
            for entry, request, response in zip(capture.contexts, capture.requests, capture.responses):
                if entry.get("scope") == card.scope:
                    wire[receipt_signature(request, response)] += 1
                    if entry.get("provider_request_id") is not None:
                        ids[entry["provider_request_id"]] += 1

    duplicate_ids = {identity for identity, number in ids.items() if number > 1}
    duplicate_wire = {signature for signature, number in wire.items() if number > 1}
    costed, details = [], []
    for attempt, (capture, error) in zip(dataset["attempts"], captures):
        result = price_attempt(attempt, card, capture, error, duplicate_ids, duplicate_wire)
        cost = result["cost_usd"]
        costed.append({**attempt, "cost_usd": cost, "cost_source": "rate-card-computed" if cost is not None else None})
        details.append(result)
    evidence = {"schema_version": 1, "rate_card_sha256": rate_hash, "scope": dict(card.scope),
                "source_reference": card.source_reference, "method": "rate-card-computed", "attempts": details}
    return {**dataset, "attempts": costed}, evidence


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("evaluation", type=Path, help="unpriced evaluation ledger next to its attempt directories")
    parser.add_argument("rate_card", type=Path, help="USD rate card pinned in the evaluation")
    parser.add_argument("output", type=Path, help="new directory for the estimated ledger and cost evidence")
    args = parser.parse_args()
    try:
        raw = args.evaluation.read_bytes()
        evaluation, evidence = cost_evaluation(parse_json(raw), args.rate_card.read_bytes(), args.evaluation.parent)
        evidence["input_evaluation_sha256"] = sha256(raw)
        with TemporaryDirectory(prefix="opcode42-priced-", dir=args.output.parent) as temp:
            staged = Path(temp) / "result"
            staged.mkdir()
            for name, result in (("evaluation.json", evaluation), ("cost-evidence.json", evidence)):
                (staged / name).write_text(json.dumps(result, ensure_ascii=False, indent=2, allow_nan=False) + "\n",
                                           encoding="utf-8")
            if args.output.exists() or args.output.is_symlink():
                raise FileExistsError("the output directory already exists")
            staged.rename(args.output)
    except (OSError, ValueError, TypeError, KeyError, AttributeError, RecursionError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
