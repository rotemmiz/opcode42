#!/usr/bin/env python3
"""Run the complete paired evaluation path with a private scripted provider."""

import argparse
from contextlib import ExitStack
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

ROOT = Path(__file__).resolve().parents[1]
sys.dont_write_bytecode = True
for module_path in ("conformance/rewrite", "android/e2e"):
    sys.path.insert(0, str(ROOT / module_path))

from capture import sha256
from model_pair_cases import CASE_NAMES, build_case
from model_pair_outcome import (
    digest_settings, grade_outcome, grade_workspace, read_jsonl, read_optional_json, read_provider_requests,
)
from model_pair_provider import FIXTURE_USAGE, MAX_BODY_BYTES, MAX_REQUESTS, MODEL_ID, scripted_provider
from model_pair_recorder import RECORDER_TIMEOUT, recording_provider
from model_pair_session import MODEL, SessionAPI, TurnTimeout, admit_turn, collect_history, open_session, require, wait_for_turn
from model_provider_usage import read_usage_journal, summarize_usage
from model_repair_runtime import IMAGE as REPAIR_IMAGE, runtime_platform
from model_tool_quality import replay_tool_quality
from report_v2_model_evaluation import generate_report
from restart_process_fixture import available_port, isolated_environment, restart_server
from v2_daemon import ORACLE, select_daemon


SNAPSHOT = "opcode42-paired-script-v1"
WORKSPACE = "workspace"
FIXTURE_ORIGIN = "http://127.0.0.1:<port>/v1"
FIXTURE_KEY = "loopback-fixture"
OUTPUT_LIMIT = 4096
PROVIDER_OPTIONS = {"model": MODEL_ID, "stream": True, "stream_options": {"include_usage": True},
                    "max_completion_tokens": OUTPUT_LIMIT}


def json_bytes(value):
    return (json.dumps(value, ensure_ascii=False, indent=2, allow_nan=False) + "\n").encode()


def save_json(path, value):
    path.write_bytes(json_bytes(value))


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


def daemon_config(case, provider_url, provider_key=FIXTURE_KEY):
    config = {
        "model": f"fixture/{MODEL_ID}",
        "providers": {"fixture": {
            "package": "@opencode/ai/providers/openai-compatible",
            "settings": {"baseURL": provider_url, "apiKey": provider_key},
            "models": {MODEL_ID: {"name": "Scripted", "capabilities": {
                "tools": True, "input": ["text"], "output": ["text"],
            }, "limit": {"context": 32768, "output": OUTPUT_LIMIT}}},
        }},
    }
    if case.mcp_config:
        config["mcp"] = case.mcp_config
    return config


def effective_settings(case, workspace, evidence, provider_url, record_upstream=False):
    settings = {
        "model_snapshot": SNAPSHOT,
        "admitted_model": MODEL,
        "permissions": case.permissions,
        "daemon_config": daemon_config(case, provider_url, "<per-attempt-key>" if record_upstream else FIXTURE_KEY),
        "history_seed": case.history,
        "tool_steps": [{"name": step.name, "arguments": step.arguments} for step in case.steps],
        "provider_request_options": PROVIDER_OPTIONS,
        "provider_request_limit": MAX_REQUESTS,
        "scripted_usage_per_response": FIXTURE_USAGE,
        "http_timeout_seconds": 8,
    }
    if record_upstream:
        settings["provider_transport"] = {"kind": "recording-loopback-relay", "timeout_seconds": RECORDER_TIMEOUT,
                                          "request_body_limit": MAX_BODY_BYTES, "response_body_limit": MAX_BODY_BYTES}
    if case.mcp_config:
        settings["mcp_script_sha256"] = sha256(ROOT / "bench/fixtures/full-install/mcp_echo.py")
    if case.name == "fix":
        settings["repair_runtime"] = {"image": REPAIR_IMAGE, "platform": runtime_platform()}
    return normalized(settings, ((provider_url, "<loopback-provider>"), (str(workspace), "<workspace>"),
                                 (str(evidence), "<evidence>")))


def freeze_plan(directory, names, variant, pairs, record_upstream=False):
    plan = []
    planning = directory / "planned-settings"
    planning.mkdir()
    for name in names:
        reference = planning / name
        case = build_case(name, variant, reference / WORKSPACE, reference)
        settings = effective_settings(case, reference / WORKSPACE, reference, FIXTURE_ORIGIN, record_upstream)
        save_json(planning / (name + ".json"), settings)
        for count in range(1, pairs + 1):
            order = ["stock", "candidate"] if len(plan) % 2 == 0 else ["candidate", "stock"]
            plan.append({
                "pair_id": f"{name}-{count:02d}", "task_id": name, "fixture_sha256": case.fixture_sha256,
                "settings_sha256": digest_settings(settings), "order": order,
            })
    return plan


def grade_attempt(case, variant, history, session, admission, trace, directory):
    events = read_jsonl(directory / "mcp-events.jsonl")
    workspace = grade_workspace(case.name, variant, directory)
    turn, outcome = grade_outcome(case, history, session, admission, trace.requests, events, workspace)
    save_json(directory / "task-outcome.json", outcome)
    if outcome["task_grade"] is not None:
        save_json(directory / "grade.json", outcome["task_grade"])
    if turn.reply is not None:
        (directory / "final-reply.txt").write_text(turn.reply, encoding="utf-8")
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


def execute_attempt(case, variant, daemon, directory, trace, config):
    workspace = directory / WORKSPACE
    case.prepare()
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
            route, session, seed = open_session(api, case, workspace)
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
                wait_for_turn(api, session["id"])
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
        save_json(directory / "shutdown.json", {"verified": True, "returncode": process.returncode})
    finally:
        save_json(directory / "http.json", api.probes)
    if timeout is not None:
        raise timeout
    request_options = [{key: value for key, value in request.items() if key not in ("messages", "tools")}
                       for request in trace.requests if isinstance(request, dict)]
    save_json(directory / "provider-options.json", request_options)
    require(not request_options or all(options == PROVIDER_OPTIONS for options in request_options),
            "daemon sent provider options that differ from the frozen settings")
    return grade_attempt(case, variant, history, session, receipt, trace, directory)


def run_attempt(daemon, target, plan, variant, position, output, binary_sha256, record_upstream=False):
    attempt_id = f"{plan['pair_id']}-{target}"
    directory = output / "attempts" / attempt_id
    directory.mkdir(parents=True)
    workspace = directory / WORKSPACE
    trace = None
    recorder = None
    case = None
    status, effects, redundant = "infrastructure", "unknown", None
    started = time.monotonic()
    try:
        case = build_case(plan["task_id"], variant, workspace, directory)
        require(case.fixture_sha256 == plan["fixture_sha256"], "fixture changed after the plan was saved")
        launch = daemon.evidence()
        require(launch["binary_sha256"] == binary_sha256, "daemon binary changed after the plan was saved")
        with ExitStack() as stack:
            fixture_evidence = directory / "scripted-upstream" if record_upstream else directory
            trace = stack.enter_context(scripted_provider(case.prompt, case.history, case.steps, case.reply,
                                                          fixture_evidence))
            provider_url, provider_key = trace.base_url, FIXTURE_KEY
            if record_upstream:
                provider_key = secrets.token_urlsafe(32)
                recorder = stack.enter_context(recording_provider(trace.base_url, directory, provider_key))
                provider_url = recorder.base_url
            settings = effective_settings(case, workspace, directory, provider_url, record_upstream)
            require(digest_settings(settings) == plan["settings_sha256"], "effective settings differ from the frozen pair")
            save_json(directory / "settings.json", settings)
            save_json(directory / "launch.json", {**launch, "target": target})
            status, effects, redundant = execute_attempt(
                case, variant, daemon, directory, trace, daemon_config(case, provider_url, provider_key),
            )
    except TurnTimeout as error:
        status = "timeout"
        save_json(directory / "error.json", {"type": type(error).__name__, "message": str(error)})
    except (OSError, RuntimeError, ValueError, TypeError, KeyError, AttributeError, IndexError,
            http.client.HTTPException, subprocess.SubprocessError) as error:
        status, effects, redundant = "infrastructure", "unknown", None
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
    if trace is not None:
        provider_round_trips = recorder.round_trips if recorder is not None else trace.round_trips
        try:
            with (directory / "provider-responses.jsonl").open(encoding="utf-8") as journal:
                replay = read_usage_journal(journal, provider_round_trips)
            accounting = replay
            if status == "success":
                require(replay["coverage"]["provider_total"] == trace.replies,
                        "provider usage coverage differs from the number of dispatched scripted replies")
                if recorder is not None:
                    require(not recorder.errors and not recorder.local_rejections,
                            "the provider recorder observed a transport failure or rejected request")
        except (OSError, RuntimeError, ValueError, TypeError, KeyError) as error:
            if status != "timeout":
                status, redundant = "infrastructure", None
            save_json(directory / "provider-replay-error.json", {"type": type(error).__name__, "message": str(error)})
        save_json(directory / "provider-summary.json", {
            **accounting, "completed": trace.completed, "round_trips": provider_round_trips,
            "replies": trace.replies, "retries": trace.retries, "errors": trace.errors,
            **({"recorder_errors": recorder.errors, "local_rejections": recorder.local_rejections}
               if recorder is not None else {}),
        })
        try:
            requests = read_provider_requests(directory / "provider-requests.jsonl")
            with (directory / "provider-responses.jsonl").open(encoding="utf-8") as journal:
                quality = replay_tool_quality(requests, journal, provider_round_trips)
            arguments, retries = quality["first_arguments"], quality["provider_retries"]
            save_json(directory / "tool-quality.json", quality)
            if status == "success":
                require(arguments == {"checked": len(case.steps), "valid": len(case.steps)},
                        "raw tool argument proof differs from the completed scripted tool plan")
        except (OSError, RuntimeError, ValueError, TypeError, KeyError) as error:
            if status == "success":
                status = "infrastructure"
            save_json(directory / "tool-quality-error.json", {"type": type(error).__name__, "message": str(error)})
    record = {
        "attempt_id": attempt_id, "pair_id": plan["pair_id"], "sequence_in_pair": position, "target": target,
        "task_id": plan["task_id"], "variant": variant, "fixture_sha256": plan["fixture_sha256"],
        "model_snapshot": SNAPSHOT, "settings_sha256": plan["settings_sha256"],
        "status": status, "solved": status == "success", "side_effects": effects,
        "usage": accounting["usage"],
        "cost_usd": "0", "cost_source": "local-scripted-provider",
        "retries": retries,
        "provider_round_trips": provider_round_trips,
        "redundant_calls": redundant, "first_arguments": arguments,
        "elapsed_seconds": time.monotonic() - started,
    }
    save_json(directory / "attempt.json", record)
    print(f"{attempt_id}: {status}", flush=True)
    return record


def run_pairs(stock, candidate, provenance, args, output):
    names = args.task or CASE_NAMES
    require(len(set(names)) == len(names), "a task may only be selected once")
    daemons = {"stock": stock, "candidate": candidate}
    targets = {role: {"version": daemon.settings["version"], "binary_sha256": sha256(daemon.binary)}
               for role, daemon in daemons.items()}
    plan = freeze_plan(output, names, args.variant, args.pairs, args.record_scripted_upstream)
    dataset = {
        "schema_version": 1, "mode": "scripted-control", "variant": args.variant, "targets": targets,
        "model_snapshot": SNAPSHOT, "plan": plan, "attempts": [],
    }
    save_json(output / "plan.json", dataset)
    save_json(output / "oracle.json", provenance)
    with (output / "attempts.jsonl").open("w", encoding="utf-8") as journal:
        for item in plan:
            for position, target in enumerate(item["order"], 1):
                attempt = run_attempt(daemons[target], target, item, args.variant, position, output,
                                      targets[target]["binary_sha256"], args.record_scripted_upstream)
                dataset["attempts"].append(attempt)
                journal.write(json.dumps(attempt, ensure_ascii=False, allow_nan=False) + "\n")
                journal.flush()
    for target, daemon in daemons.items():
        require(sha256(daemon.binary) == targets[target]["binary_sha256"], f"{target} daemon binary changed during the run")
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
    parser.add_argument("--require-all-solved", action="store_true", help="fail after writing results if any attempt failed")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    if args.pairs < 1:
        parser.error("--pairs must be positive")

    signal.signal(signal.SIGTERM, stop)
    try:
        oracle = json.loads((ROOT / "conformance/rewrite/oracles.json").read_bytes())[ORACLE]
        machine = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
        host = f"{platform.system().lower()}-{machine}"
        archive_digest = sha256(args.archive)
        require(archive_digest == oracle["archives"].get(host, {}).get("sha256"),
                "reference requires a checksum-pinned OpenCode 2.4.5 archive for this host")
        provenance = {"tag": oracle["tag"], "commit": oracle["commit"], "platform": host,
                      "schema_sha256": oracle["openapi"]["sha256"], "archive_sha256": archive_digest}
        args.output.mkdir(parents=True, exist_ok=True)
        output = Path(tempfile.mkdtemp(prefix="v2-model-pairs-", dir=args.output.resolve()))
        print(output, flush=True)
        with tempfile.TemporaryDirectory(prefix="opcode42-model-binaries-") as state:
            stock = select_daemon(args.archive, None, Path(state))
            candidate = select_daemon(args.candidate, args.candidate_config, Path(state)) if args.candidate else stock
            report = run_pairs(stock, candidate, provenance, args, output)
    except (OSError, RuntimeError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error))

    print(output / "report.json")
    if args.require_all_solved and report["paired_outcomes"]["both_solved"] != report["pair_count"]:
        raise SystemExit("one or more scripted attempts failed; see the saved report")


if __name__ == "__main__":
    main()
