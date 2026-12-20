#!/usr/bin/env python3
"""Run a paired V2 evaluation against a controlled local provider."""

import argparse
from contextlib import ExitStack, closing
from dataclasses import dataclass
from functools import partial
import hashlib
import http.client
import json
from pathlib import Path
import platform
import secrets
import signal
import subprocess
import sys
import tempfile
import time
from typing import Optional

ROOT = Path(__file__).resolve().parents[1]
sys.dont_write_bytecode = True
for module_path in ("conformance/rewrite", "android/e2e"):
    sys.path.insert(0, str(ROOT / module_path))

from capture import sha256
from model_pair_cases import CASE_NAMES, build_case, build_profile
from model_pair_outcome import (
    digest_settings, grade_outcome, grade_workspace, read_jsonl, read_optional_json, read_provider_requests,
)
from model_pair_provider import FIXTURE_USAGE, MAX_BODY_BYTES, MAX_REQUESTS, MODEL_ID, scripted_provider
from model_pair_recorder import MAX_RECORDER_TIMEOUT, RECORDER_TIMEOUT, loopback_port, recording_provider, request_options
from model_pair_workspace import protected_file_stamp
from model_pair_session import (
    HTTP_TIMEOUT, MODEL, SessionAPI, TurnTimeout, admit_turn, collect_history, open_session, require, wait_for_turn,
)
from model_provider_usage import completion_payloads, parse_json, read_response_journal, read_usage_journal, summarize_usage
from model_repair_runtime import IMAGE as REPAIR_IMAGE, runtime_platform
from model_run_budget import BudgetPolicy, RunBudget, parse_budget, sync_directory
from model_tool_quality import replay_tool_journals
from report_v2_model_evaluation import digest, generate_report, label
from restart_process_fixture import available_port, isolated_environment, restart_server
from v2_daemon import ORACLE, select_daemon


SNAPSHOT = "opcode42-paired-script-v1"
WORKSPACE = "workspace"
FIXTURE_ORIGIN = "http://127.0.0.1:<port>/v1"
FIXTURE_KEY = "loopback-fixture"
OUTPUT_LIMIT = 4096
CONTEXT_LIMIT = 32768
OLLAMA_TOKEN_FIELD = "max_tokens"
MAX_TURN_TIMEOUT = 900


def provider_options(model_id=MODEL_ID, token_field="max_completion_tokens"):
    return {"model": model_id, "stream": True, "stream_options": {"include_usage": True}, token_field: OUTPUT_LIMIT}


@dataclass(frozen=True)
class LocalModel:
    manifest_sha256: str
    ollama_version: str
    request_timeout: int
    turn_timeout: int


@dataclass(frozen=True)
class LoopbackProvider:
    url: str
    model_id: str
    budget_policy: Optional[BudgetPolicy] = None
    local_model: Optional[LocalModel] = None

    @property
    def admitted_model(self):
        return {**MODEL, "id": self.model_id}

    @property
    def snapshot(self):
        if self.local_model is None:
            return self.model_id
        return f"{self.model_id}@sha256:{self.local_model.manifest_sha256}"


def verify_local_model(loopback):
    local = loopback.local_model
    with closing(http.client.HTTPConnection("127.0.0.1", loopback_port(loopback.url), timeout=HTTP_TIMEOUT)) as client:
        def metadata(path):
            client.request("GET", path)
            with client.getresponse() as response:
                require(response.status == 200 and response.headers.get_content_type() == "application/json",
                        f"Ollama did not return local metadata at {path}")
                body = response.read(MAX_BODY_BYTES + 1)
            require(len(body) <= MAX_BODY_BYTES, "Ollama metadata exceeded the response limit")
            return parse_json(body)

        require(metadata("/api/version").get("version") == local.ollama_version, "Ollama version differs from the pin")
        models = metadata("/api/tags").get("models", [])
    matches = [row for row in models if row.get("name") == loopback.model_id]
    require(len(matches) == 1 and matches[0].get("digest", "").removeprefix("sha256:") == local.manifest_sha256,
            "Ollama model manifest differs from the pin")
    model = matches[0]
    require(type(model.get("size")) is int and model["size"] > 0 and
            not (model.get("remote_model") or model.get("remote_host")), "pinned Ollama model does not have local weights")
    return {"version": local.ollama_version, "model": loopback.model_id, "manifest_sha256": local.manifest_sha256,
            "size_bytes": model["size"]}


def json_bytes(value):
    return (json.dumps(value, ensure_ascii=False, indent=2, allow_nan=False) + "\n").encode()


def save_json(path, value):
    path.write_bytes(json_bytes(value))


def create_run_directory(output, *, durable=False):
    output = output.resolve()
    for directory in (output, *output.parents):
        for name in (".git", ".ignore", ".rgignore"):
            marker = directory / name
            if marker.exists():
                raise ValueError(f"Model fixture output would inherit {marker}. Choose a separate directory.")
    missing = []
    if durable:
        for parent in (output, *output.parents):
            if parent.exists():
                break
            missing.append(parent)
    output.mkdir(parents=True, exist_ok=True)
    directory = Path(tempfile.mkdtemp(prefix="v2-model-pairs-", dir=output))
    if durable:
        # Flush the run directory's entry and every ancestor created here
        # before a budget reservation can authorize an upstream request.
        sync_directory(output)
        for parent in missing:
            sync_directory(parent.parent)
    return directory


def normalized(data, replacements):
    if isinstance(data, str):
        for source, placeholder in replacements:
            data = data.replace(source, placeholder)
        return data
    if isinstance(data, dict):
        return {key: normalized(value, replacements) for key, value in data.items()}
    if isinstance(data, list):
        return [normalized(value, replacements) for value in data]
    return data


def daemon_config(case, provider_url, provider_key=FIXTURE_KEY, loopback=None):
    model_id = MODEL_ID if loopback is None else loopback.model_id
    config = {
        "model": f"fixture/{model_id}",
        "providers": {"fixture": {
            "package": "@opencode/ai/providers/openai-compatible",
            "settings": {"baseURL": provider_url, "apiKey": provider_key},
            "models": {model_id: {"name": "Scripted" if loopback is None else model_id, "capabilities": {
                "tools": True, "input": ["text"], "output": ["text"],
            }, "limit": {"context": CONTEXT_LIMIT, "output": OUTPUT_LIMIT}}},
        }},
    }
    if loopback is not None and loopback.local_model is not None:
        config["providers"]["fixture"]["models"][model_id]["compatibility"] = {"maxTokensField": OLLAMA_TOKEN_FIELD}
    if case.mcp_config:
        config["mcp"] = case.mcp_config
    return config


def effective_settings(case, workspace, evidence, provider_url, record_upstream=False, loopback=None):
    record = record_upstream or loopback is not None
    admission = MODEL if loopback is None else loopback.admitted_model
    settings = {
        "model_snapshot": SNAPSHOT if loopback is None else loopback.snapshot,
        "admitted_model": admission,
        "permissions": case.permissions,
        "daemon_config": daemon_config(case, provider_url, "<per-attempt-key>" if record else FIXTURE_KEY, loopback),
        "history_seed": case.history,
        "provider_request_options": provider_options(admission["id"]),
        "provider_request_limit": MAX_REQUESTS,
        "http_timeout_seconds": HTTP_TIMEOUT,
    }
    if loopback is None:
        settings["tool_steps"] = [{"name": step.name, "arguments": step.arguments} for step in case.steps]
        settings["scripted_usage_per_response"] = FIXTURE_USAGE
    if record:
        settings["provider_transport"] = {"kind": "recording-loopback-relay", "timeout_seconds": RECORDER_TIMEOUT,
                                          "request_body_limit": MAX_BODY_BYTES, "response_body_limit": MAX_BODY_BYTES}
    if loopback is not None:
        settings["provider_transport"]["upstream"] = loopback.url
        if loopback.budget_policy is not None:
            settings["dispatch_budget"] = loopback.budget_policy.evidence()
        if local := loopback.local_model:
            settings["provider_request_options"] = provider_options(admission["id"], OLLAMA_TOKEN_FIELD)
            settings["provider_transport"]["timeout_seconds"] = local.request_timeout
            settings["turn_timeout_seconds"] = local.turn_timeout
            settings["local_ollama"] = {"version": local.ollama_version, "manifest_sha256": local.manifest_sha256}
    if case.mcp_config:
        settings["mcp_script_sha256"] = sha256(ROOT / "bench/fixtures/full-install/mcp_echo.py")
    if case.name == "fix":
        settings["repair_runtime"] = {"image": REPAIR_IMAGE, "platform": runtime_platform()}
    return normalized(settings, ((provider_url, "<loopback-provider>"), (str(workspace), "<workspace>"),
                                 (str(evidence), "<evidence>")))


def freeze_plan(directory, names, variant, pairs, record_upstream=False, loopback=None):
    plan = []
    planning = directory / "planned-settings"
    planning.mkdir()
    for name in names:
        reference = planning / name
        builder = build_case if loopback is None else build_profile
        case = builder(name, variant, reference / WORKSPACE, reference)
        settings = effective_settings(case, reference / WORKSPACE, reference, FIXTURE_ORIGIN, record_upstream, loopback)
        save_json(planning / (name + ".json"), settings)
        for count in range(1, pairs + 1):
            order = ["stock", "candidate"] if len(plan) % 2 == 0 else ["candidate", "stock"]
            plan.append({
                "pair_id": f"{name}-{count:02d}", "task_id": name, "fixture_sha256": case.fixture_sha256,
                "settings_sha256": digest_settings(settings), "order": order,
            })
    return plan


def grade_attempt(case, variant, history, session, admission, requests, trace, directory):
    events = read_jsonl(directory / "mcp-events.jsonl")
    workspace = grade_workspace(case.name, variant, directory)
    turn, outcome = grade_outcome(case, history, session, admission, requests, events, workspace)
    save_json(directory / "task-outcome.json", outcome)
    if outcome["task_grade"] is not None:
        save_json(directory / "grade.json", outcome["task_grade"])
    if turn.reply is not None:
        (directory / "final-reply.txt").write_text(turn.reply, encoding="utf-8")
    if trace is None:
        return "success" if outcome["solved"] else "failure", workspace["status"], None
    emitted = [{"name": step.name, "input": step.arguments} for step in case.steps]
    durable = [{"name": part["name"], "input": part["state"].get("input")} for part in turn.tools]
    evidence = [json.dumps(call, sort_keys=True) for call in durable]
    solved = (outcome["solved"] and turn.reply == case.reply
              and trace.completed and not trace.errors and emitted == durable)
    checks = {
        "turn_complete": turn.complete, "planned_tool_calls_match": emitted == durable,
        "provider_completed": trace.completed, "provider_errors": list(trace.errors),
    }
    save_json(directory / "script-checks.json", checks)
    return (
        "success" if solved else "failure",
        workspace["status"],
        len(evidence) - len(set(evidence)),
    )


def capture_attempt(case, daemon, directory, config, model, turn_timeout=HTTP_TIMEOUT, *, variant):
    workspace = directory / WORKSPACE
    case.prepare()
    is_denial_case = case.name == "denied-write"
    before = protected_file_stamp(variant, workspace) if is_denial_case else None
    require(not is_denial_case or before is not None, "protected fixture file is missing")
    port = available_port()
    password = secrets.token_urlsafe(24)
    env = isolated_environment(directory / "home")
    require(daemon.settings["password_env"] not in env and daemon.settings["password_env"] != "OPENCODE_CONFIG_CONTENT",
            "daemon password variable conflicts with the fixture environment")
    env.update({daemon.settings["password_env"]: password, "OPENCODE_CONFIG_CONTENT": json.dumps(config)})
    api = SessionAPI(port, password)
    timeout = None
    try:
        with restart_server(daemon.binary, daemon.settings, port, workspace, env, password,
                            directory / "daemon.log") as process:
            save_json(directory / "discovery.json", api.identity(process, daemon.settings["version"]))
            route, session, seed = open_session(api, case, workspace, model)
            save_json(directory / "session.json", session)
            if seed is not None:
                save_json(directory / "seed.json", seed)
                seed_history, _ = collect_history(api, route)
                require([row["id"] for row in seed_history["data"]] == [row["id"] for row in seed["messages"]],
                        "daemon did not preserve the imported seed IDs")
                save_json(directory / "history-seed.json", seed_history)
            receipt = admit_turn(api, route, session["id"], case.prompt)
            save_json(directory / "admission.json", receipt)
            try:
                wait_for_turn(api, session["id"], turn_timeout)
            except TurnTimeout as error:
                timeout = error
            else:
                history, pages = collect_history(api, route)
                save_json(directory / "history.json", history)
                save_json(directory / "history-pages.json", pages)
                require(any(row["id"] == receipt["id"] for row in history["data"]),
                        "admitted message is missing from the transcript")
        require(process.term_sent and process.returncode in (0, -signal.SIGTERM, 128 + signal.SIGTERM),
                "daemon did not shut down cleanly after the attempt")
        shutdown = {"verified": True, "returncode": process.returncode}
        if is_denial_case:
            shutdown["protected_file"] = {"before": before, "after": protected_file_stamp(variant, workspace)}
        save_json(directory / "shutdown.json", shutdown)
    finally:
        save_json(directory / "http.json", api.probes)
    if timeout is not None:
        raise timeout
    return history, session, receipt


def verify_request_options(requests, expected, directory):
    observed = [request_options(request) for request in requests]
    save_json(directory / "provider-options.json", observed)
    require(all(options == expected for options in observed),
            "daemon sent provider options that differ from the frozen settings")


def verify_loopback_responses(directory, count, model_id, solved):
    with (directory / "provider-responses.jsonl").open(encoding="utf-8") as journal:
        responses = read_response_journal(journal, count)
    checked = 0
    for response in responses:
        if response.status is None or not 200 <= response.status < 300:
            continue
        identified = False
        try:
            for payload in completion_payloads(response):
                if "model" in payload:
                    require(payload["model"] == model_id, "loopback provider responded with a different model")
                    identified = True
        except (ValueError, RecursionError):
            # A later retry can complete the turn after an interrupted reply.
            continue
        if response.body_complete:
            require(identified, "completed loopback response omitted the admitted model")
            checked += 1
    save_json(directory / "provider-model.json", {"expected_model": model_id, "matching_responses": checked})
    require(not solved or checked > 0, "no completed loopback response identified the admitted model")


def run_attempt(daemon, target, plan, variant, position, output, binary_sha256, record_upstream=False, loopback=None,
                budget=None):
    attempt_id = f"{plan['pair_id']}-{target}"
    directory = output / "attempts" / attempt_id
    directory.mkdir(parents=True)
    workspace = directory / WORKSPACE
    trace = None
    recorder = None
    case = None
    local = None if loopback is None else loopback.local_model
    status, effects, redundant = "infrastructure", "unknown", None
    started = time.monotonic()
    try:
        builder = build_case if loopback is None else build_profile
        case = builder(plan["task_id"], variant, workspace, directory)
        require(case.fixture_sha256 == plan["fixture_sha256"], "fixture changed after the plan was saved")
        launch = daemon.evidence()
        require(launch["binary_sha256"] == binary_sha256, "daemon binary changed after the plan was saved")
        with ExitStack() as stack:
            if loopback is None:
                fixture_evidence = directory / "scripted-upstream" if record_upstream else directory
                trace = stack.enter_context(scripted_provider(case.prompt, case.history, case.steps, case.reply,
                                                               fixture_evidence))
                provider_url = trace.base_url
            else:
                provider_url = loopback.url
            provider_key = FIXTURE_KEY
            if record_upstream or loopback is not None:
                provider_key = secrets.token_urlsafe(32)
                reserve = partial(budget.reserve, attempt_id) if budget is not None else None
                recorder = stack.enter_context(recording_provider(
                    provider_url, directory, provider_key, reserve=reserve,
                    timeout=RECORDER_TIMEOUT if local is None else local.request_timeout,
                    required_options=None if local is None else provider_options(loopback.model_id, OLLAMA_TOKEN_FIELD),
                ))
                provider_url = recorder.base_url
            settings = effective_settings(case, workspace, directory, provider_url, record_upstream, loopback)
            require(digest_settings(settings) == plan["settings_sha256"], "effective settings differ from the frozen pair")
            save_json(directory / "settings.json", settings)
            save_json(directory / "launch.json", {**launch, "target": target})
            history, session, admission = capture_attempt(
                case, daemon, directory, daemon_config(case, provider_url, provider_key, loopback),
                settings["admitted_model"], HTTP_TIMEOUT if local is None else local.turn_timeout, variant=variant,
            )
        requests = read_provider_requests(directory / "provider-requests.jsonl")
        verify_request_options(requests, settings["provider_request_options"], directory)
        status, effects, redundant = grade_attempt(case, variant, history, session, admission, requests, trace, directory)
        if loopback is not None:
            verify_loopback_responses(directory, recorder.round_trips, loopback.model_id, status == "success")
    except TurnTimeout as error:
        status = "timeout"
        save_json(directory / "error.json", {"type": type(error).__name__, "message": str(error)})
    except (OSError, RuntimeError, ValueError, TypeError, KeyError, AttributeError, IndexError, RecursionError,
            http.client.HTTPException, subprocess.SubprocessError) as error:
        status, redundant = "infrastructure", None
        save_json(directory / "error.json", {"type": type(error).__name__, "message": str(error)})
    outcome_path = directory / "task-outcome.json"
    if case is not None and not outcome_path.exists():
        workspace = grade_workspace(case.name, variant, directory)
        effects = workspace["status"]
        session = read_optional_json(directory / "session.json")
        admission = read_optional_json(directory / "admission.json")
        _, outcome = grade_outcome(case, None, session, admission, [], [], workspace)
        save_json(outcome_path, outcome)
    accounting = {**summarize_usage([]), "receipts": []}
    provider_round_trips = None
    arguments = retries = None
    if trace is not None or recorder is not None:
        provider_round_trips = recorder.round_trips if recorder is not None else trace.round_trips
        try:
            with (directory / "provider-responses.jsonl").open(encoding="utf-8") as journal:
                replay = read_usage_journal(journal, provider_round_trips)
            accounting = replay
            if status == "success" and trace is not None:
                require(replay["coverage"]["provider_total"] == trace.replies,
                        "provider usage coverage differs from the number of dispatched scripted replies")
                if recorder is not None:
                    require(not recorder.errors and not recorder.local_rejections,
                            "the provider recorder observed a transport failure or rejected request")
        except (OSError, RuntimeError, ValueError, TypeError, KeyError, RecursionError) as error:
            if status != "timeout":
                status, redundant = "infrastructure", None
            save_json(directory / "provider-replay-error.json", {"type": type(error).__name__, "message": str(error)})
        save_json(directory / "provider-summary.json", {
            **accounting, "round_trips": provider_round_trips,
            **({"completed": trace.completed, "replies": trace.replies, "retries": trace.retries,
                "errors": trace.errors} if trace is not None else {}),
            **({"recorder_errors": recorder.errors, "local_rejections": recorder.local_rejections}
               if recorder is not None else {}),
            **({"budget_denials": recorder.budget_denials} if budget is not None and recorder is not None else {}),
        })
        try:
            quality = replay_tool_journals(directory, provider_round_trips)
            arguments, retries = quality["first_arguments"], quality["provider_retries"]
            save_json(directory / "tool-quality.json", quality)
            if status == "success" and trace is not None:
                require(arguments == {"checked": len(case.steps), "valid": len(case.steps)},
                        "raw tool argument proof differs from the completed scripted tool plan")
        except (OSError, RuntimeError, ValueError, TypeError, KeyError) as error:
            if status == "success":
                status = "infrastructure"
            save_json(directory / "tool-quality-error.json", {"type": type(error).__name__, "message": str(error)})
    record = {
        "attempt_id": attempt_id, "pair_id": plan["pair_id"], "sequence_in_pair": position, "target": target,
        "task_id": plan["task_id"], "variant": variant, "fixture_sha256": plan["fixture_sha256"],
        "model_snapshot": SNAPSHOT if loopback is None else loopback.snapshot,
        "settings_sha256": plan["settings_sha256"],
        "status": status, "solved": status == "success", "side_effects": effects,
        "usage": accounting["usage"],
        "cost_usd": "0" if loopback is None else None,
        "cost_source": "local-scripted-provider" if loopback is None else None,
        "retries": retries,
        "provider_round_trips": provider_round_trips,
        "redundant_calls": redundant, "first_arguments": arguments,
        "elapsed_seconds": time.monotonic() - started,
    }
    if budget is not None:
        record["budget_denials"] = recorder.budget_denials if recorder is not None else 0
    save_json(directory / "attempt.json", record)
    print(f"{attempt_id}: {status}", flush=True)
    return record


def run_pairs(stock, candidate, provenance, args, output, loopback=None):
    names = args.task or CASE_NAMES
    require(len(set(names)) == len(names), "a task may only be selected once")
    daemons = {"stock": stock, "candidate": candidate}
    targets = {role: {"version": daemon.settings["version"], "binary_sha256": sha256(daemon.binary)}
               for role, daemon in daemons.items()}
    mode = "scripted-control" if loopback is None else "synthetic-control"
    local_evidence = None
    if loopback is not None and loopback.local_model is not None:
        require(targets["stock"]["binary_sha256"] != targets["candidate"]["binary_sha256"],
                "local real-model pairs require distinct stock and candidate binaries")
        mode = "real-model"
        local_evidence = verify_local_model(loopback)
        save_json(output / "local-model.json", local_evidence)
    plan = freeze_plan(output, names, args.variant, args.pairs, args.record_scripted_upstream, loopback)
    dataset = {
        "schema_version": 1, "mode": mode,
        "variant": args.variant, "targets": targets,
        "model_snapshot": SNAPSHOT if loopback is None else loopback.snapshot, "plan": plan, "attempts": [],
    }
    policy = loopback.budget_policy if loopback is not None else None
    if policy is not None:
        dataset["dispatch_budget"] = policy.evidence()
    save_json(output / "plan.json", dataset)
    save_json(output / "oracle.json", provenance)
    with ExitStack() as stack:
        journal = stack.enter_context((output / "attempts.jsonl").open("w", encoding="utf-8"))
        budget = stack.enter_context(RunBudget(policy, output / "budget-decisions.jsonl")) if policy is not None else None
        try:
            for item in plan:
                for position, target in enumerate(item["order"], 1):
                    attempt = run_attempt(daemons[target], target, item, args.variant, position, output,
                                          targets[target]["binary_sha256"], args.record_scripted_upstream, loopback,
                                          budget)
                    dataset["attempts"].append(attempt)
                    journal.write(json.dumps(attempt, ensure_ascii=False, allow_nan=False) + "\n")
                    journal.flush()
        finally:
            if budget is not None:
                save_json(output / "budget-summary.json", budget.summary())
    for target, daemon in daemons.items():
        require(sha256(daemon.binary) == targets[target]["binary_sha256"], f"{target} daemon binary changed during the run")
    if local_evidence is not None:
        require(verify_local_model(loopback) == local_evidence, "local model metadata changed during the run")
    ledger = json_bytes(dataset)
    (output / "evaluation.json").write_bytes(ledger)
    report = generate_report(dataset)
    report["input_sha256"] = hashlib.sha256(ledger).hexdigest()
    save_json(output / "report.json", report)
    return report


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="checksum-pinned OpenCode 2.4.5 release archive")
    parser.add_argument("output", type=Path, help="directory for durable attempt evidence and report")
    parser.add_argument("--candidate", type=Path, help="local V2 candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="V2 launch settings JSON for a candidate")
    parser.add_argument("--variant", choices=("pilot", "held-out"), default="pilot")
    parser.add_argument("--task", action="append", choices=CASE_NAMES, help="select a task; default runs all six")
    parser.add_argument("--pairs", type=int, default=1, help="fresh pairs per selected task")
    parser.add_argument("--record-scripted-upstream", action="store_true",
                        help="record the local scripted provider through an authenticated loopback relay")
    parser.add_argument("--loopback-provider", help="URL of an independent local fixture, with a /v1 path")
    parser.add_argument("--loopback-model", help="model ID for the independent local fixture")
    parser.add_argument("--loopback-budget", type=Path, help="simulated run-wide reservation policy JSON")
    parser.add_argument("--loopback-rate-card", type=Path, help="fictional rate card pinned by the budget policy")
    parser.add_argument("--local-model-sha256", help="Ollama manifest SHA-256 for a pinned local model")
    parser.add_argument("--local-ollama-version", help="required Ollama version for the pinned local model")
    parser.add_argument("--local-request-timeout", type=int, help="per-request relay deadline in seconds (default 120)")
    parser.add_argument("--local-turn-timeout", type=int, help="turn wait deadline in seconds (default 300)")
    parser.add_argument("--require-all-solved", action="store_true", help="fail after writing results if any attempt failed")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    if args.pairs < 1:
        parser.error("--pairs must be positive")
    if (args.loopback_provider is None) != (args.loopback_model is None):
        parser.error("--loopback-provider and --loopback-model must be provided together")
    if args.loopback_provider is not None and args.record_scripted_upstream:
        parser.error("--loopback-provider uses its own relay and cannot record the scripted provider")
    if (args.loopback_budget is None) != (args.loopback_rate_card is None):
        parser.error("--loopback-budget and --loopback-rate-card must be provided together")
    if args.loopback_budget is not None and args.loopback_provider is None:
        parser.error("--loopback-budget requires an independent local fixture")
    local = None
    if any(value is not None for value in (args.local_model_sha256, args.local_ollama_version,
                                          args.local_request_timeout, args.local_turn_timeout)):
        if not (args.loopback_provider and args.candidate and args.loopback_budget is None):
            parser.error("local real-model mode requires a loopback provider and a candidate without a simulated budget")
        if not (digest(args.local_model_sha256) and label(args.local_ollama_version) and args.local_ollama_version.isprintable()):
            parser.error("local real-model mode requires --local-model-sha256 and --local-ollama-version pins")
        relay_timeout = MAX_RECORDER_TIMEOUT if args.local_request_timeout is None else args.local_request_timeout
        turn_timeout = 300 if args.local_turn_timeout is None else args.local_turn_timeout
        if not (1 <= relay_timeout <= MAX_RECORDER_TIMEOUT and relay_timeout <= turn_timeout <= MAX_TURN_TIMEOUT):
            parser.error(f"local deadlines require 1–{MAX_RECORDER_TIMEOUT} seconds per request and "
                         f"at least that long and at most {MAX_TURN_TIMEOUT} seconds per turn")
        local = LocalModel(args.local_model_sha256, args.local_ollama_version, relay_timeout, turn_timeout)

    signal.signal(signal.SIGTERM, stop)
    try:
        loopback = None
        if args.loopback_provider is not None:
            loopback_port(args.loopback_provider)
            model = args.loopback_model
            require(model and model.strip() == model and model.isprintable(), "loopback model ID must be nonempty text")
            policy = None
            if args.loopback_budget is not None:
                policy = parse_budget(args.loopback_budget.read_bytes(), args.loopback_rate_card.read_bytes(),
                                      args.loopback_provider, provider_options(model))
                require(policy.max_input_tokens >= CONTEXT_LIMIT,
                        "budget input bound is below the configured loopback model context limit")
            loopback = LoopbackProvider(args.loopback_provider, model, policy, local)
        oracle = json.loads((ROOT / "conformance/rewrite/oracles.json").read_bytes())[ORACLE]
        machine = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
        host = f"{platform.system().lower()}-{machine}"
        archive_digest = sha256(args.archive)
        require(archive_digest == oracle["archives"].get(host, {}).get("sha256"),
                "reference requires a checksum-pinned OpenCode 2.4.5 archive for this host")
        provenance = {"tag": oracle["tag"], "commit": oracle["commit"], "platform": host,
                      "schema_sha256": oracle["openapi"]["sha256"], "archive_sha256": archive_digest}
        output = create_run_directory(args.output, durable=loopback is not None and loopback.budget_policy is not None)
        print(output, flush=True)
        with tempfile.TemporaryDirectory(prefix="opcode42-model-binaries-") as state:
            stock = select_daemon(args.archive, None, Path(state))
            candidate = select_daemon(args.candidate, args.candidate_config, Path(state)) if args.candidate else stock
            report = run_pairs(stock, candidate, provenance, args, output, loopback)
    except (OSError, RuntimeError, ValueError, KeyError, TypeError, AttributeError, http.client.HTTPException) as error:
        parser.error(str(error))

    print(output / "report.json")
    if args.require_all_solved and report["paired_outcomes"]["both_solved"] != report["pair_count"]:
        raise SystemExit("one or more benchmark attempts failed; see the saved report")


if __name__ == "__main__":
    main()
