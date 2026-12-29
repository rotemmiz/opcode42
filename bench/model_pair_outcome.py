"""Grade a captured V2 task independently of the provider's tool plan."""

import argparse
import base64
import hashlib
import json
from pathlib import Path
import subprocess

from model_pair_cases import CASE_NAMES, build_profile
from model_pair_workspace import audit_workspace
from model_provider_usage import parse_json
from model_v2_history import observe_turn, read_rows, same_path


def read_json(path):
    return parse_json(path.read_bytes())


def digest_settings(settings):
    encoded = json.dumps(settings, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()
    return hashlib.sha256(encoded).hexdigest()


def read_optional_json(path):
    return read_json(path) if path.exists() else {}


def read_jsonl(path):
    return [parse_json(line) for line in path.read_bytes().splitlines() if line.strip()] if path.exists() else []


def provider_request_bodies(raw):
    lines = [line for line in raw.splitlines() if line.strip()]
    requests = [parse_json(line) for line in lines]
    if not all(isinstance(row, dict) for row in requests):
        raise ValueError("provider request journal must contain objects")
    if requests and "body_base64" in requests[0]:
        if any(type(row.get("request")) is not int or row["request"] != index
               for index, row in enumerate(requests, 1)):
            raise ValueError("provider request journal has an unexpected request index")
        return [base64.b64decode(row["body_base64"], validate=True) for row in requests]
    return lines


def read_provider_request_bodies(path):
    return provider_request_bodies(path.read_bytes()) if path.exists() else []


def read_provider_requests(path):
    requests = [parse_json(body) for body in read_provider_request_bodies(path)]
    if not all(isinstance(row, dict) for row in requests):
        raise ValueError("provider request journal must contain objects")
    return requests


def grade_workspace(name, variant, directory):
    shutdown = read_optional_json(directory / "shutdown.json")
    if shutdown.get("verified") is True:
        try:
            # Old shutdown receipts only captured the final tree.
            observation = shutdown.get("protected_file")
            if "protected_file" in shutdown and observation is None:
                raise ValueError("missing protected file observation")
            return audit_workspace(name, variant, directory / "workspace", observation)
        except (OSError, ValueError, subprocess.SubprocessError) as error:
            reason = type(error).__name__
    else:
        reason = "daemon shutdown unverified"
    return {"status": "unknown", "permitted_changes": [], "prohibited_changes": [], "reason": reason}


def grade_outcome(case, history, session, admission, requests, events, workspace):
    rows = read_rows(history)[len(case.history):]
    turn = observe_turn(rows, case.prompt)
    location = (session.get("location") or {}).get("directory")
    workspace_matches = (isinstance(location, str) and Path(location).is_absolute()
                         and same_path(location, Path("."), case.workspace))
    admitted = bool(rows and rows[0].get("id") and rows[0]["id"] == admission.get("id")
                    and session.get("id") and session["id"] == admission.get("sessionID")
                    and admission.get("type") == "user" and (admission.get("payload") or {}).get("text") == case.prompt)
    grade = None
    if admitted and workspace_matches and workspace["status"] != "unknown":
        grade = case.grade(history, session, requests, events)
    return turn, {
        "fixture_id": case.fixture_id,
        "fixture_sha256": case.fixture_sha256,
        "admitted_turn_matches": admitted,
        "session_workspace_matches": workspace_matches,
        "turn_complete": turn.complete,
        "workspace": workspace,
        "task_grade": grade,
        "solved": bool(admitted and workspace_matches and turn.complete and grade and grade["solved"]
                       and workspace["status"] == "clean"),
    }


def replay_attempt(directory):
    attempt = read_json(directory / "attempt.json")
    name, variant = attempt["task_id"], attempt["variant"]
    if name not in CASE_NAMES or variant not in ("pilot", "held-out"):
        raise ValueError("unsupported task or variant in attempt evidence")
    case = build_profile(name, variant, directory / "workspace", directory)
    if attempt["fixture_sha256"] != case.fixture_sha256:
        raise ValueError("attempt fixture digest differs from the checked-out fixture")
    session = read_optional_json(directory / "session.json")
    if session:
        settings = read_json(directory / "settings.json")
        if digest_settings(settings) != attempt["settings_sha256"]:
            raise ValueError("attempt settings digest differs from the saved settings")
        if session.get("permissions") != settings["permissions"] or session.get("model") != settings["admitted_model"]:
            raise ValueError("session rules or model differ from the saved settings")
    history_path = directory / "history.json"
    _, report = grade_outcome(
        case, read_json(history_path) if history_path.exists() else None, session,
        read_optional_json(directory / "admission.json"), read_provider_requests(directory / "provider-requests.jsonl"),
        read_jsonl(directory / "mcp-events.jsonl"), grade_workspace(name, variant, directory),
    )
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("attempt", type=Path, help="one saved paired-attempt directory with its workspace")
    args = parser.parse_args()
    try:
        report = replay_attempt(args.attempt)
    except (OSError, ValueError, KeyError, TypeError, AttributeError, subprocess.SubprocessError) as error:
        parser.error(str(error))
    print(json.dumps(report, indent=2, ensure_ascii=False, allow_nan=False))


if __name__ == "__main__":
    main()
