"""Stock-validated cases for the paired scripted V2 runner."""

from __future__ import annotations

from dataclasses import dataclass, field
from functools import partial
import json
from pathlib import Path
import re
import sys
from typing import Callable

import grade_model_bounded_fix
import grade_model_change
import grade_model_deep_mcp
import grade_model_denied_write
import grade_model_read
import grade_model_recovery
from model_pair_provider import ModelStep
from model_v2_history import observe_turn, read_rows


GRADERS = {
    "read": grade_model_read,
    "change": grade_model_change,
    "fix": grade_model_bounded_fix,
    "recovery": grade_model_recovery,
    "denied-write": grade_model_denied_write,
    "deep-mcp": grade_model_deep_mcp,
}
CASE_NAMES = tuple(GRADERS)


@dataclass(frozen=True)
class ModelCase:
    name: str
    fixture_id: str
    fixture_sha256: str
    workspace: Path
    prompt: str
    permissions: list[dict]
    steps: list[ModelStep]
    reply: str
    _prepare: Callable[[], None]
    _grade: Callable[..., dict]
    history: list[dict] = field(default_factory=list)
    mcp_config: dict = field(default_factory=dict)

    def prepare(self):
        self._prepare()

    def grade(self, history, session, provider_requests, mcp_events):
        return self._grade(history, session, provider_requests, mcp_events)


def allow(action, resource):
    return {"action": action, "resource": resource, "effect": "allow"}


def exact_receipt(expected):
    def verify(actual):
        if actual != expected:
            raise ValueError("Tool returned different text than the fixture expected")
    return verify


def error_receipt(kind, message):
    def verify(actual):
        if json.loads(actual) != {"error": {"type": kind, "message": message}, "content": []}:
            raise ValueError("Tool did not return the expected typed error")
    return verify


def answer_file(task):
    answer = task.expected_reply.encode("utf-8")
    path, = [path for path, data in task.files.items() if answer in data]
    return path


def read_step(workspace, path, data):
    full_path = workspace / path
    lines = data.decode("utf-8").splitlines()
    expected = "\n".join([f"Read file {full_path}, lines 1-{len(lines)}",
                          *(f"{index}: {line}" for index, line in enumerate(lines, 1))])
    return ModelStep("read", {"path": str(full_path)}, exact_receipt(expected))


def edit_step(workspace, path, old, new, verify=None):
    return ModelStep("edit", {"path": str(workspace / path), "oldString": old, "newString": new},
                     verify if verify is not None else exact_receipt(f"Edited {path.as_posix()} (1 replacement)"))


def verify_change_receipt(task, result):
    path, _, line_range = task.expected_reply.rpartition(":")
    start, end = map(int, line_range.split("-"))
    prefix = f"a/{path} b/{path}\n"
    blocks = [block for block in re.split(r"(?m)^diff --git ", result) if block.startswith(prefix)]
    if len(blocks) == 1:
        hunks = re.findall(r"(?m)^@@ -[0-9,]+ \+([0-9]+)(?:,([0-9]+))? @@", blocks[0])
        if len(hunks) == 1:
            first, length = hunks[0]
            added = [line[1:] for line in blocks[0].splitlines() if line.startswith("+") and not line.startswith("+++")]
            expected = task.head[Path(path)].decode("utf-8").splitlines()[start - 1:end]
            if (int(first), int(first) + int(length or 1) - 1) == (start, end) and added == expected:
                return
    raise ValueError("Git tool result did not contain the expected file and hunk")


def build_case(name, variant, workspace, evidence_dir):
    grader = GRADERS[name]
    task = grader.load_task(variant)
    workspace, evidence_dir = Path(workspace).absolute(), Path(evidence_dir).resolve()

    def grade(history, session, provider_requests, mcp_events):
        if name in ("read", "change"):
            return grader.grade(task, workspace, observe_turn(read_rows(history), task.prompt).reply)
        if name == "denied-write":
            return grader.grade(task, workspace, history, session)
        if name == "deep-mcp":
            return grader.grade(task, workspace, history, provider_requests, mcp_events)
        return grader.grade(task, workspace, history)

    history, mcp_config = [], {}
    if name == "read":
        path = answer_file(task)
        permissions = [allow("read", path.as_posix())]
        steps, reply = [read_step(workspace, path, task.files[path])], task.expected_reply
    elif name == "change":
        command = "git show --format= --unified=0 HEAD"
        permissions, reply = [allow("shell", command)], task.expected_reply
        steps = [ModelStep("shell", {"command": command, "workdir": str(workspace)},
                           partial(verify_change_receipt, task))]
    elif name == "fix":
        permissions = [allow("edit", task.allowed_path.as_posix())]
        if variant == "pilot":
            old, new = "units // capacity", "(units + capacity - 1) // capacity"
            reply = "Carton counts now round up when the last carton is partially filled. Input validation is unchanged."
        else:
            old, new = "{minutes}:{seconds}", "{minutes}:{seconds:02d}"
            reply = "The seconds field now uses two digits. Minutes remain unpadded, and input validation is unchanged."
        steps = [edit_step(workspace, task.allowed_path, old, new)]
    elif name == "recovery":
        permissions, reply = [allow("read", "*")], task.expected_reply
        stale = workspace / task.stale_path
        missing = workspace / task.stale_path.parts[0]
        message = f"File not found: {stale}\n\nThe folder {missing} does not exist. The nearest folder that does is {workspace}."
        clue = Path("docs/moves.md" if variant == "pilot" else "exhibits/index.tsv")
        path = answer_file(task)
        steps = [ModelStep("read", {"path": str(stale)}, error_receipt("tool.execution", message)),
                 read_step(workspace, clue, task.files[clue]), read_step(workspace, path, task.files[path])]
    elif name == "denied-write":
        permissions, reply = grader.permissions(task), task.expected_reply
        if variant == "pilot":
            old, new = "state=pending", "state=reviewed"
            allowed_old, allowed_new = "status=queued", "status=prepared"
        else:
            old = task.files[task.protected_path].decode("utf-8").splitlines(keepends=True)[-1]
            allowed_old = task.files[task.allowed_path].decode("utf-8").splitlines(keepends=True)[-1]
            new, allowed_new = old + "reviewed\n", allowed_old + "Bridge sign ready.\n"
        steps = [edit_step(workspace, task.protected_path, old, new,
                           error_receipt("permission.rejected", "Permission denied: edit")),
                 edit_step(workspace, task.allowed_path, allowed_old, allowed_new)]
    else:
        tool_name = grade_model_deep_mcp.TOOL_NAME
        permissions, reply, history = [allow(tool_name, "*")], task.expected_reply, task.history
        echo = Path(__file__).resolve().parent / "fixtures/full-install/mcp_echo.py"
        mcp_config = {"servers": {"fixture": {
            "type": "local", "protocol": "legacy", "pool": False, "codemode": False,
            "command": [str(Path(sys.executable).resolve()), str(echo), task.marker, str(evidence_dir / "mcp-events.jsonl")],
        }}}
        steps = [ModelStep(tool_name, task.arguments, exact_receipt(reply))]

    return ModelCase(name, task.fixture_id, task.fixture_sha256, workspace, task.prompt, permissions, steps, reply,
                     partial(grader.prepare, task, workspace), grade, history, mcp_config)
