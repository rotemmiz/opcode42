"""Read durable V2 message evidence used by the offline model graders."""

from __future__ import annotations

from dataclasses import dataclass
import os
from pathlib import Path


@dataclass(frozen=True)
class Turn:
    reply: str | None
    tools: list[dict]
    before_reply: list[dict]
    complete: bool


def same_path(value, expected, workspace):
    if not isinstance(value, str) or not value:
        return False
    path = Path(os.path.normpath(value))
    if not path.is_absolute():
        return path == expected
    return path == workspace.absolute() / expected or path == Path(os.path.realpath(workspace)) / expected


def read_rows(history):
    if history is None:
        return []
    rows = history["data"]
    if not isinstance(rows, list):
        raise ValueError("history must contain the V2 data array")
    return rows


def text_content(parts):
    return "".join(part["text"] for part in parts if part["type"] == "text")


def observe_turn(rows, prompt):
    assistants = [row for row in rows if row["type"] == "assistant"]
    if not assistants:
        return Turn(None, [], [], False)

    final = assistants[-1]
    final_parts = final["content"]
    tools = [part for row in assistants for part in row["content"] if part["type"] == "tool"]
    before_reply = [part for row in assistants[:-1] for part in row["content"] if part["type"] == "tool"]
    for part in final_parts:
        if part["type"] == "text" and part["text"].strip():
            break
        if part["type"] == "tool":
            before_reply.append(part)

    user_rows = [row for row in rows if row["type"] == "user"]
    idle = [row for row in rows if row["type"] == "idle"]
    tool_ids = {tool["id"] for tool in tools}
    complete = (
        len(user_rows) == len(idle) == 1 and rows[0] is user_rows[0] and user_rows[0].get("text") == prompt
        and rows[-2] is final and rows[-1] is idle[0] and idle[0].get("outcome") == "succeeded"
        and not final.get("error")
        and all(tool_ids) and len(tool_ids) == len(tools)
        and all(tool["state"]["status"] in ("completed", "error") for tool in tools)
    )
    return Turn(text_content(final_parts), tools, before_reply, complete)
