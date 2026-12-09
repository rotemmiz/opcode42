"""Durable admission reservations for a simulated paired loopback run."""

from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import threading

from model_pair_recorder import loopback_port
from model_provider_usage import parse_json
from model_rate_card import RateCard, USD_ATOMS, format_usd, parse_rate_card
from report_v2_model_evaluation import DECIMAL_USD, count, label


POLICY_FIELDS = {
    "schema_version", "rate_card_sha256", "upstream", "ceiling_usd",
    "max_input_tokens", "max_output_tokens", "max_requests",
}
OPTION_FIELDS = {"model", "stream", "stream_options", "max_completion_tokens"}
INPUT_BUCKETS = ("input_uncached", "cache_read", "cache_write")
OUTPUT_BUCKETS = ("output_visible", "reasoning")
ROLES = {"system", "developer", "user", "assistant", "tool"}


def sha256(value):
    return hashlib.sha256(value).hexdigest()


def utc_now():
    return datetime.now(timezone.utc)


def sync_directory(path):
    directory = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def positive_count(value):
    return count(value) and value > 0


def option_bytes(options):
    return json.dumps(options, sort_keys=True, separators=(",", ":"), allow_nan=False).encode("utf-8")


def parse_ceiling(value):
    if not isinstance(value, str) or not DECIMAL_USD.fullmatch(value):
        raise ValueError("budget ceiling must be a nonnegative USD decimal string")
    whole, _, fraction = value.partition(".")
    return int(whole) * USD_ATOMS + int(fraction.ljust(18, "0"))


def valid_options(options, model, max_output):
    return (
        isinstance(options, dict) and options.keys() == OPTION_FIELDS
        and options["model"] == model and options["stream"] is True
        and isinstance(options["stream_options"], dict)
        and options["stream_options"].keys() == {"include_usage"}
        and options["stream_options"]["include_usage"] is True
        and positive_count(options["max_completion_tokens"])
        and options["max_completion_tokens"] <= max_output
    )


@dataclass(frozen=True)
class BudgetPolicy:
    policy_sha256: str
    rate_card_sha256: str
    upstream: str
    ceiling_atoms: int
    max_input_tokens: int
    max_output_tokens: int
    max_requests: int
    card: RateCard
    expected_options: bytes
    request_atoms: int

    def evidence(self):
        return {
            "schema_version": 1,
            "policy_sha256": self.policy_sha256,
            "rate_card_sha256": self.rate_card_sha256,
            "upstream": self.upstream,
            "ceiling_usd": format_usd(self.ceiling_atoms),
            "max_input_tokens": self.max_input_tokens,
            "max_output_tokens": self.max_output_tokens,
            "max_requests": self.max_requests,
            "scope": dict(self.card.scope),
            "valid_from": self.card.valid_from.isoformat(),
            "valid_until": self.card.valid_until.isoformat(),
            "expected_options": parse_json(self.expected_options),
            "expected_options_sha256": sha256(self.expected_options),
            "request_reservation_usd": format_usd(self.request_atoms),
        }


def parse_budget(policy_bytes, rate_card_bytes, upstream_url, expected_options):
    """Bind one simulated budget and fixed provider request profile."""
    if not isinstance(upstream_url, str):
        raise ValueError("budget upstream must be a URL string")
    loopback_port(upstream_url)
    value = parse_json(policy_bytes)
    if (not isinstance(value, dict) or value.keys() != POLICY_FIELDS
            or type(value["schema_version"]) is not int or value["schema_version"] != 1):
        raise ValueError("budget policy must contain exactly the version 1 fields")
    if value["upstream"] != upstream_url:
        raise ValueError("budget upstream differs from the configured loopback origin")
    rate_hash = sha256(rate_card_bytes)
    if value["rate_card_sha256"] != rate_hash:
        raise ValueError("budget rate card digest mismatch")
    card = parse_rate_card(parse_json(rate_card_bytes))
    ceiling = parse_ceiling(value["ceiling_usd"])
    input_limit, output_limit, requests = (value[name] for name in ("max_input_tokens", "max_output_tokens", "max_requests"))
    if not all(positive_count(limit) for limit in (input_limit, output_limit, requests)):
        raise ValueError("budget token and request limits must be positive integers")
    if not valid_options(expected_options, card.scope["model_snapshot"], output_limit):
        raise ValueError("fixed Chat Completions options differ from the approved model or token bounds")
    input_rate = max(card.rate_atoms[key] or 0 for key in INPUT_BUCKETS)
    output_rate = max(card.rate_atoms[key] or 0 for key in OUTPUT_BUCKETS)
    reservation = input_limit * input_rate + expected_options["max_completion_tokens"] * output_rate
    # Evidence and decisions use the same decimal range as the attempt reporter.
    format_usd(reservation)
    return BudgetPolicy(
        sha256(policy_bytes), rate_hash, upstream_url, ceiling, input_limit, output_limit, requests,
        card, option_bytes(expected_options), reservation,
    )


def valid_messages(messages):
    if not isinstance(messages, list) or not messages:
        return False
    for row in messages:
        if not isinstance(row, dict) or row.get("role") not in ROLES:
            return False
        if row["role"] == "tool" and not label(row.get("tool_call_id")):
            return False
        calls = row.get("tool_calls")
        if calls is not None and (row["role"] != "assistant" or not isinstance(calls, list)
                                  or not all(valid_tool_call(call) for call in calls)):
            return False
        content = row.get("content")
        if isinstance(content, str):
            continue
        if isinstance(content, list) and all(
            isinstance(part, dict) and part.get("type") == "text" and isinstance(part.get("text"), str)
            for part in content
        ):
            continue
        if (content is None and row["role"] == "assistant"
                and calls):
            continue
        return False
    return True


def valid_tool_call(call):
    if not isinstance(call, dict) or call.get("type") != "function" or not label(call.get("id")):
        return False
    function = call.get("function")
    return (isinstance(function, dict) and label(function.get("name"))
            and isinstance(function.get("arguments"), str))


def valid_tools(tools):
    names = set()
    if not isinstance(tools, list):
        return False
    for item in tools:
        if not isinstance(item, dict) or item.get("type") != "function":
            return False
        function = item.get("function")
        if not isinstance(function, dict) or not label(function.get("name")) or not isinstance(
            function.get("parameters"), dict
        ):
            return False
        name = function["name"]
        if name in names:
            return False
        names.add(name)
    return True


class RunBudget:
    """Serialize approvals across all attempts, without releasing reservations."""

    def __init__(self, policy, journal_path):
        self.policy = policy
        self.path = Path(journal_path)
        self._lock = threading.Lock()
        self._journal = None
        self._used = False
        self._failed = False
        self._admitted = 0
        self._denied = 0
        self._reserved = 0

    def __enter__(self):
        with self._lock:
            if self._used:
                raise RuntimeError("budget journal cannot be reopened")
            self._used = True
            fd = os.open(self.path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            try:
                # Persist the new directory entry as well as subsequent records.
                sync_directory(self.path.parent)
                self._journal = os.fdopen(fd, "wb", buffering=0)
            except OSError:
                self._failed = True
                os.close(fd)
                raise
        return self

    def __exit__(self, *exc_info):
        with self._lock:
            if self._journal is not None:
                try:
                    self._journal.close()
                finally:
                    self._journal = None

    def _deny_reason(self, attempt_id, request_index, body, now):
        if not label(attempt_id) or not positive_count(request_index) or not isinstance(body, bytes):
            return "invalid request identity or bytes"
        card = self.policy.card
        if not card.valid_from <= now < card.valid_until:
            return "rate card is not currently valid"
        try:
            posted = parse_json(body.decode("utf-8"))
            if not isinstance(posted, dict) or not valid_messages(posted.get("messages")) or not valid_tools(posted.get("tools")):
                return "invalid Chat Completions messages or tools"
            fixed = {key: value for key, value in posted.items() if key not in ("messages", "tools")}
            if option_bytes(fixed) != self.policy.expected_options:
                return "posted options differ from the frozen profile"
        except (TypeError, ValueError, RecursionError):
            return "invalid Chat Completions request JSON"
        if self._admitted >= self.policy.max_requests:
            return "request limit exceeded"
        if self._reserved + self.policy.request_atoms > self.policy.ceiling_atoms:
            return "budget ceiling exceeded"
        return None

    def reserve(self, attempt_id, request_index, body: bytes):
        """Append and fsync an admission decision before granting dispatch."""
        with self._lock:
            if self._journal is None:
                raise RuntimeError("budget is not open")
            if self._failed:
                self._denied += 1
                return False
            now = utc_now()
            reason = self._deny_reason(attempt_id, request_index, body, now)
            allowed = reason is None
            reservation = self.policy.request_atoms if allowed else 0
            event = {
                "decision": self._admitted + self._denied + 1,
                "attempt_id": attempt_id if label(attempt_id) else None,
                "request_index": request_index if positive_count(request_index) else None,
                "body_sha256": sha256(body) if isinstance(body, bytes) else None,
                "time": now.isoformat(),
                "admitted": allowed,
                "reason": reason,
                "reservation_usd": format_usd(reservation),
                "reserved_usd": format_usd(self._reserved + reservation),
                "policy_sha256": self.policy.policy_sha256,
            }
            data = json.dumps(event, separators=(",", ":")).encode("utf-8") + b"\n"
            try:
                if self._journal.write(data) != len(data):
                    raise OSError("partial budget journal record")
                os.fsync(self._journal.fileno())
            except OSError:
                self._failed = True
                self._denied += 1
                return False
            if allowed:
                self._admitted += 1
                self._reserved += reservation
            else:
                self._denied += 1
            return allowed

    def summary(self):
        with self._lock:
            return {
                "admitted_requests": self._admitted,
                "denied_requests": self._denied,
                "reserved_usd": format_usd(self._reserved),
                "remaining_usd": format_usd(self.policy.ceiling_atoms - self._reserved),
                "ceiling_usd": format_usd(self.policy.ceiling_atoms),
                "journal_failed": self._failed,
            }
