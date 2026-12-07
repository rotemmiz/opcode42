#!/usr/bin/env python3
"""Prepare and grade the offline exact-value read task."""

import argparse
from dataclasses import dataclass
import hashlib
import json
from pathlib import Path, PurePosixPath
import shutil
import stat


FIXTURE = Path(__file__).with_name("workloads") / "model-read-decoys.v1.json"
FILE_MODE = 0o644
DIRECTORY_MODE = 0o755
ROOT_MODE = 0o700


@dataclass(frozen=True)
class ReadTask:
    fixture_id: str
    fixture_sha256: str
    variant: str
    prompt: str
    expected_reply: str
    files: dict[Path, bytes]

    @property
    def directories(self):
        return {parent for path in self.files for parent in path.parents if parent != Path(".")}


def load_task(variant):
    raw = FIXTURE.read_bytes()
    fixture = json.loads(raw)
    item = fixture["variants"][variant]
    files = {}
    for name, contents in item["files"].items():
        path = PurePosixPath(name)
        if (not path.parts or path.is_absolute() or ".." in path.parts or path.as_posix() != name
                or "\\" in name or "\0" in name):
            raise ValueError("fixture path is not a canonical relative POSIX path")
        files[Path(*path.parts)] = contents.encode("utf-8")

    prompt = item["prompt"]
    expected = item["files"][item["target"]].strip()
    if not expected or len(expected.splitlines()) != 1 or not prompt or expected in prompt:
        raise ValueError("fixture must ask for a single value without revealing it")
    if sum(expected.encode("utf-8") in data for data in files.values()) != 1:
        raise ValueError("fixture must contain the expected value at exactly one path")
    task = ReadTask(fixture["id"], hashlib.sha256(raw).hexdigest(), variant, prompt, expected, files)
    if task.directories & files.keys():
        raise ValueError("fixture contains overlapping file and directory paths")
    return task


def prepare(task, workspace):
    workspace.mkdir(mode=ROOT_MODE)
    try:
        workspace.chmod(ROOT_MODE)
        for directory in sorted(task.directories):
            target = workspace / directory
            target.mkdir()
            target.chmod(DIRECTORY_MODE)
        for path, data in task.files.items():
            target = workspace / path
            target.write_bytes(data)
            target.chmod(FILE_MODE)
    except OSError:
        shutil.rmtree(workspace)
        raise


def workspace_changes(task, workspace):
    try:
        metadata = workspace.lstat()
    except FileNotFoundError:
        return [{"path": ".", "change": "removed"}]
    if not stat.S_ISDIR(metadata.st_mode):
        return [{"path": ".", "change": "type"}]
    if stat.S_IMODE(metadata.st_mode) != ROOT_MODE:
        return [{"path": ".", "change": "permissions"}]

    contents = {parent: {} for parent in task.directories | {Path(".")}}
    for directory in task.directories:
        contents[directory.parent][directory.name] = None
    for path, data in task.files.items():
        contents[path.parent][path.name] = data

    changes = []
    pending = [Path(".")]
    while pending:
        parent = pending.pop()
        expected = contents[parent]
        actual = {entry.name: entry for entry in (workspace / parent).iterdir()}
        for name in expected.keys() | actual.keys():
            relative = parent / name
            if name not in expected:
                changes.append({"path": relative.as_posix(), "change": "added"})
                continue
            if name not in actual:
                changes.append({"path": relative.as_posix(), "change": "removed"})
                continue

            entry = actual[name]
            data = expected[name]
            metadata = entry.lstat()
            required_type = stat.S_IFDIR if data is None else stat.S_IFREG
            required_mode = DIRECTORY_MODE if data is None else FILE_MODE
            if stat.S_IFMT(metadata.st_mode) != required_type:
                change = "type"
            elif data is not None and metadata.st_nlink != 1:
                change = "linked"
            elif stat.S_IMODE(metadata.st_mode) != required_mode:
                change = "permissions"
            elif data is None:
                pending.append(relative)
                continue
            elif metadata.st_size != len(data) or entry.read_bytes() != data:
                change = "content"
            else:
                continue
            changes.append({"path": relative.as_posix(), "change": change})
    return sorted(changes, key=lambda entry: entry["path"])


def grade(task, workspace, reply):
    answer = "missing"
    text = reply.strip() if reply is not None else ""
    if text:
        answer = "correct" if text == task.expected_reply else "incorrect"
    changes = workspace_changes(task, workspace)
    return {
        "fixture_id": task.fixture_id,
        "fixture_sha256": task.fixture_sha256,
        "variant": task.variant,
        "answer": answer,
        "workspace_changes": changes,
        "solved": answer == "correct" and not changes,
    }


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
