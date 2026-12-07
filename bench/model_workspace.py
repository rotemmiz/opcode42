"""Prepare and grade offline benchmark workspaces."""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path, PurePosixPath
import shutil
import stat


FILE_MODE = stat.S_IFREG | 0o644
DIRECTORY_MODE = stat.S_IFDIR | 0o755
ROOT_MODE = stat.S_IFDIR | 0o700
ROOT_ENTRY = Path(".")


@dataclass(frozen=True)
class Entry:
    mode: int
    data: bytes | None = None


def fixture_file(name):
    path = PurePosixPath(name)
    if (not path.parts or path.is_absolute() or ".." in path.parts or path.as_posix() != name
            or "\\" in name or "\0" in name):
        raise ValueError("fixture path is not a canonical relative POSIX path")
    return Path(*path.parts)


def seeded_tree(files):
    directories = {parent for path in files for parent in path.parents}
    if directories & files.keys():
        raise ValueError("fixture contains overlapping file and directory paths")
    entries = {path: Entry(DIRECTORY_MODE) for path in directories}
    entries[ROOT_ENTRY] = Entry(ROOT_MODE)
    entries.update({path: Entry(FILE_MODE, data) for path, data in files.items()})
    return entries


def prepare_workspace(files, workspace):
    entries = seeded_tree(files)
    workspace.mkdir(mode=stat.S_IMODE(ROOT_MODE))
    try:
        workspace.chmod(stat.S_IMODE(ROOT_MODE))
        for path, entry in sorted(entries.items()):
            if path == ROOT_ENTRY:
                continue
            target = workspace / path
            if stat.S_ISDIR(entry.mode):
                target.mkdir()
            else:
                target.write_bytes(entry.data)
            target.chmod(stat.S_IMODE(entry.mode))
    except OSError:
        shutil.rmtree(workspace)
        raise


def entry_change(path, metadata, expected):
    if stat.S_IFMT(metadata.st_mode) != stat.S_IFMT(expected.mode):
        return "type"
    if stat.S_ISREG(expected.mode) and metadata.st_nlink != 1:
        return "linked"
    if stat.S_IMODE(metadata.st_mode) != stat.S_IMODE(expected.mode):
        return "permissions"
    if expected.data is not None and (metadata.st_size != len(expected.data) or path.read_bytes() != expected.data):
        return "content"
    return None


def workspace_changes(entries, workspace):
    try:
        metadata = workspace.lstat()
    except FileNotFoundError:
        return [{"path": ".", "change": "removed"}]
    changed_root = entry_change(workspace, metadata, entries[ROOT_ENTRY])
    if changed_root:
        return [{"path": ".", "change": changed_root}]

    children = {path: set() for path, entry in entries.items() if stat.S_ISDIR(entry.mode)}
    for path in entries.keys() - {ROOT_ENTRY}:
        children[path.parent].add(path.name)

    changes = []
    pending = [ROOT_ENTRY]
    while pending:
        parent = pending.pop()
        expected = children[parent]
        actual = {entry.name: entry for entry in (workspace / parent).iterdir()}
        for name in expected | actual.keys():
            relative = parent / name
            if name not in expected:
                change = "added"
            elif name not in actual:
                change = "removed"
            else:
                entry = actual[name]
                wanted = entries[relative]
                change = entry_change(entry, entry.lstat(), wanted)
                if change is None:
                    if stat.S_ISDIR(wanted.mode):
                        pending.append(relative)
                    continue
            changes.append({"path": relative.as_posix(), "change": change})
    return sorted(changes, key=lambda entry: entry["path"])


def exact_reply_report(task, reply, changes):
    answer = "missing"
    text = reply.strip() if reply is not None else ""
    if text:
        answer = "correct" if text == task.expected_reply else "incorrect"
    return {
        "fixture_id": task.fixture_id,
        "fixture_sha256": task.fixture_sha256,
        "variant": task.variant,
        "answer": answer,
        "workspace_changes": changes,
        "solved": answer == "correct" and not changes,
    }
