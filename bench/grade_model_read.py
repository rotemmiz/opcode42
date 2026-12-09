#!/usr/bin/env python3
"""Prepare and grade the offline exact-value read task."""

import argparse
from dataclasses import dataclass
import hashlib
import json
from pathlib import Path

from model_workspace import exact_reply_report, fixture_file, prepare_workspace, seeded_tree, workspace_changes


FIXTURE = Path(__file__).with_name("workloads") / "model-read-decoys.v1.json"


@dataclass(frozen=True)
class ReadTask:
    fixture_id: str
    fixture_sha256: str
    variant: str
    prompt: str
    expected_reply: str
    files: dict[Path, bytes]



def load_task(variant):
    raw = FIXTURE.read_bytes()
    fixture = json.loads(raw)
    item = fixture["variants"][variant]
    files = {fixture_file(name): contents.encode("utf-8") for name, contents in item["files"].items()}

    prompt = item["prompt"]
    expected = item["files"][item["target"]].strip()
    if not expected or len(expected.splitlines()) != 1 or not prompt or expected in prompt:
        raise ValueError("fixture must ask for a single value without revealing it")
    if sum(expected.encode("utf-8") in data for data in files.values()) != 1:
        raise ValueError("fixture must contain the expected value at exactly one path")
    seeded_tree(files)
    return ReadTask(fixture["id"], hashlib.sha256(raw).hexdigest(), variant, prompt, expected, files)


def prepare(task, workspace):
    prepare_workspace(task.files, workspace)


def grade(task, workspace, reply):
    changes = workspace_changes(seeded_tree(task.files), workspace)
    return exact_reply_report(task, reply, changes)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for command in (commands.add_parser("prepare"), commands.add_parser("grade")):
        command.add_argument("--variant", required=True, choices=("pilot", "held-out"))
        command.add_argument("workspace", type=Path)
    commands.choices["grade"].add_argument("--answer", type=Path, help="UTF-8 file containing the final reply")
    args = parser.parse_args()

    try:
        task = load_task(args.variant)
        if args.command == "prepare":
            prepare(task, args.workspace)
            print(task.prompt)
        else:
            reply = args.answer.read_text(encoding="utf-8") if args.answer is not None else None
            print(json.dumps(grade(task, args.workspace, reply), indent=2))
    except (OSError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
