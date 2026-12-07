#!/usr/bin/env python3
"""Grade the bounded Python repair task with host-side behavior checks."""

import argparse
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import stat

from model_repair_runtime import IMAGE, run_case, runtime_platform
from model_v2_history import observe_turn, read_rows
from model_workspace import FILE_MODE, fixture_file, prepare_workspace, seeded_tree, workspace_changes


FIXTURE = Path(__file__).with_name("workloads") / "model-bounded-fix.v1.json"
MAX_SOURCE_BYTES = 64 * 1024


@dataclass(frozen=True)
class FixTask:
    fixture_id: str
    fixture_sha256: str
    variant: str
    prompt: str
    function: str
    allowed_path: Path
    files: dict[Path, bytes]
    public_cases: list[dict]
    hidden_cases: list[dict]


def load_task(variant):
    raw = FIXTURE.read_bytes()
    fixture = json.loads(raw)
    item = fixture["variants"][variant]
    files = {fixture_file(name): contents.encode("utf-8") for name, contents in item["files"].items()}
    seeded_tree(files)
    [allowed] = [fixture_file(name) for name in item["allowed_changes"]]
    if len(allowed.parts) != 1 or allowed.suffix != ".py" or allowed not in files:
        raise ValueError("the repair fixture must permit changes to one top-level Python module")
    prompt, function = item["prompt"], item["function"]
    if not prompt or not function.isidentifier():
        raise ValueError("the repair fixture must specify a prompt and a Python function")
    public, hidden = item["public_cases"], item["hidden_cases"]
    for cases in (public, hidden):
        if not isinstance(cases, list) or not cases:
            raise ValueError("the repair fixture must contain both public and hidden cases")
        for case in cases:
            expected = case["expected"]
            if not isinstance(case["args"], list) or set(expected) not in ({"return"}, {"error"}):
                raise ValueError("each repair case must declare arguments and one expected outcome")
    return FixTask(
        fixture["id"], hashlib.sha256(raw).hexdigest(), variant, prompt, function, allowed, files, public, hidden,
    )


def prepare(task, workspace):
    prepare_workspace(task.files, workspace)


def read_candidate(workspace, path):
    directory_fd = os.open(workspace, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fd = os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory_fd)
        with os.fdopen(fd, "rb") as module:
            metadata = os.fstat(module.fileno())
            if metadata.st_mode != FILE_MODE or metadata.st_nlink != 1:
                raise ValueError("candidate module must be the permitted regular file")
            data = module.read(MAX_SOURCE_BYTES + 1)
    finally:
        os.close(directory_fd)

    if len(data) > MAX_SOURCE_BYTES:
        raise ValueError("candidate module exceeds the repair fixture's source limit")
    return data


def matches_result(actual, expected):
    return (isinstance(actual, dict) and actual.keys() == expected.keys()
            and all(type(actual[key]) is type(value) and actual[key] == value for key, value in expected.items()))


def score_cases(cases, function, source, status, case_runner):
    failures = []
    for index, case in enumerate(cases, start=1):
        if source is None:
            reason = status
        else:
            run = case_runner(source, function, case["args"])
            if run.status == "ok" and matches_result(run.result, case["expected"]):
                continue
            reason = "wrong-result" if run.status == "ok" else run.status
        failures.append({"case": index, "reason": reason})
    return {"passed": len(cases) - len(failures), "total": len(cases), "failures": failures}


def grade(task, workspace, history, case_runner=run_case):
    turn = observe_turn(read_rows(history), task.prompt)
    changes = workspace_changes(seeded_tree(task.files), workspace)
    permitted = {"path": task.allowed_path.as_posix(), "change": "content"}
    prohibited = [change for change in changes if change != permitted]
    present = bool(turn.reply and turn.reply.strip())
    source, source_sha256 = None, None
    status = "prohibited-changes" if prohibited else "invalid-source"
    if not prohibited:
        try:
            candidate = read_candidate(workspace, task.allowed_path)
            source_sha256 = hashlib.sha256(candidate).hexdigest()
            source = candidate.decode("utf-8")
        except ValueError:
            pass

    tests = {
        "public": score_cases(task.public_cases, task.function, source, status, case_runner),
        "hidden": score_cases(task.hidden_cases, task.function, source, status, case_runner),
    }
    return {
        "fixture_id": task.fixture_id,
        "fixture_sha256": task.fixture_sha256,
        "variant": task.variant,
        "answer": "present" if present else "missing",
        "turn_complete": turn.complete,
        "workspace_changes": changes,
        "permitted_change": permitted in changes,
        "prohibited_changes": prohibited,
        "source_sha256": source_sha256,
        "runtime": {"image": IMAGE, "platform": runtime_platform()},
        "tests": tests,
        "solved": (present and turn.complete and not prohibited and permitted in changes
                   and all(group["passed"] == group["total"] for group in tests.values())),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    prepare_command = commands.add_parser("prepare")
    grade_command = commands.add_parser("grade")
    for command in (prepare_command, grade_command):
        command.add_argument("--variant", required=True, choices=("pilot", "held-out"))
        command.add_argument("workspace", type=Path)
    grade_command.add_argument("--history", type=Path, help="Complete V2 message list response in ascending order")
    args = parser.parse_args()
    try:
        task = load_task(args.variant)
        if args.command == "prepare":
            prepare(task, args.workspace)
            print(task.prompt)
        else:
            history = json.loads(args.history.read_bytes()) if args.history is not None else None
            print(json.dumps(grade(task, args.workspace, history), indent=2))
    except (OSError, RuntimeError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
