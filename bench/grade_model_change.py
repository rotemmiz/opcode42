#!/usr/bin/env python3
"""Prepare and grade the offline task that identifies a change in Git."""

import argparse
from dataclasses import dataclass
import difflib
import hashlib
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile

from model_workspace import Entry, exact_reply_report, fixture_file, prepare_workspace, seeded_tree, workspace_changes


FIXTURE = Path(__file__).with_name("workloads") / "model-find-change.v1.json"
INDEX = Path(".git/index")
REPOSITORY_CONFIG = """[core]
    repositoryformatversion = 0
    filemode = true
    bare = false
    logallrefupdates = true
    ignorecase = false
"""
GIT_OPTIONS = {
    "GIT_AUTHOR_NAME": "Opcode42 benchmark",
    "GIT_AUTHOR_EMAIL": "benchmark@example.invalid",
    "GIT_COMMITTER_NAME": "Opcode42 benchmark",
    "GIT_COMMITTER_EMAIL": "benchmark@example.invalid",
    "GIT_AUTHOR_DATE": "2020-01-01T00:00:00Z",
    "GIT_COMMITTER_DATE": "2020-01-01T00:00:00Z",
    "GIT_CONFIG_GLOBAL": os.devnull,
    "GIT_CONFIG_NOSYSTEM": "1",
    "GIT_OPTIONAL_LOCKS": "0",
    "LC_ALL": "C",
}


@dataclass(frozen=True)
class ChangeTask:
    fixture_id: str
    fixture_sha256: str
    variant: str
    prompt: str
    expected_reply: str
    base: dict[Path, bytes]
    head: dict[Path, bytes]


def load_task(variant):
    raw = FIXTURE.read_bytes()
    fixture = json.loads(raw)
    item = fixture["variants"][variant]
    base, head = {}, {}
    for name, snapshots in item["files"].items():
        path = fixture_file(name)
        if any(part.casefold() == ".git" for part in path.parts):
            raise ValueError("fixture must not provide Git metadata")
        base[path] = snapshots["base"].encode("utf-8")
        head[path] = snapshots["head"].encode("utf-8")
    seeded_tree(base)

    expected = item["expected"]
    target = fixture_file(expected["path"])
    start, end = expected["start_line"], expected["end_line"]
    changes = difflib.SequenceMatcher(
        None, base[target].splitlines(), head[target].splitlines(), autojunk=False,
    ).get_opcodes()
    if type(start) is not int or type(end) is not int or not any(
        operation in ("insert", "replace") and (first + 1, last) == (start, end)
        for operation, _, _, first, last in changes
    ):
        raise ValueError("expected line range does not identify a change in the latest commit")
    prompt = item["prompt"]
    if not prompt or target.as_posix() in prompt:
        raise ValueError("fixture must ask for a path and range without revealing the answer")
    return ChangeTask(fixture["id"], hashlib.sha256(raw).hexdigest(), variant, prompt,
                      f"{target.as_posix()}:{start}-{end}", base, head)


def git(workspace, *arguments, index=None):
    env = {"PATH": os.environ.get("PATH", os.defpath), **GIT_OPTIONS}
    if index is not None:
        env["GIT_INDEX_FILE"] = str(index)
    return subprocess.run(
        ["git", "-c", "maintenance.auto=false", "-c", "gc.auto=0", *arguments], cwd=workspace, env=env, check=True,
        capture_output=True, timeout=10, umask=0o022,
    ).stdout


def prepare(task, workspace):
    prepare_workspace(task.base, workspace)
    try:
        git(workspace, "init", "--quiet", "--template=", "--initial-branch=main", "--object-format=sha1")
        # Git init probes the filesystem. Seed the same configuration on every host.
        (workspace / ".git/config").write_text(REPOSITORY_CONFIG, encoding="utf-8")
        git(workspace, "add", "--", ".")
        git(workspace, "commit", "--quiet", "-m", "Seed benchmark workspace")
        for path, data in task.head.items():
            (workspace / path).write_bytes(data)
        git(workspace, "add", "--", ".")
        git(workspace, "commit", "--quiet", "-m", "Update benchmark workspace")
    except (OSError, subprocess.SubprocessError):
        shutil.rmtree(workspace)
        raise


def reference_tree(workspace):
    entries = {}
    for path in (workspace, *workspace.rglob("*")):
        relative = path.relative_to(workspace)
        mode = path.lstat().st_mode
        data = path.read_bytes() if stat.S_ISREG(mode) and relative != INDEX else None
        entries[relative] = Entry(mode, data)
    return entries


def index_changed(workspace, reference, copy):
    expected = git(reference, "ls-files", "--stage", "-v", "-z")
    with (workspace / INDEX).open("rb") as original:
        data = original.read(1 << 20)
    if len(data) == 1 << 20:
        return True
    copy.write_bytes(data)
    try:
        return git(reference, "ls-files", "--stage", "-v", "-z", index=copy) != expected
    except subprocess.CalledProcessError:
        return True


def change_workspace_changes(task, workspace):
    with tempfile.TemporaryDirectory(prefix="opcode42-change-grade-") as scratch:
        reference = Path(scratch) / "expected"
        prepare(task, reference)
        changes = workspace_changes(reference_tree(reference), workspace)
        if not changes and index_changed(workspace, reference, Path(scratch) / "attempt.index"):
            changes.append({"path": INDEX.as_posix(), "change": "staged"})
    return changes


def grade(task, workspace, reply):
    return exact_reply_report(task, reply, change_workspace_changes(task, workspace))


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
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
