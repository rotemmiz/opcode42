"""Project the screenshot fixture into the OpenCode 2.4.5 import shape."""

import base64
import json
import pathlib
import sys


def assistant_part(part):
    kind = part["type"]
    if kind in {"text", "reasoning"}:
        return {"type": kind, "text": part["text"]}
    if kind != "tool":
        raise ValueError(f"unexpected assistant fixture part: {kind}")

    state = part["state"]
    status = state["status"]
    result = {"status": status, "input": state["input"]}
    if "metadata" in state:
        result["metadata"] = state["metadata"]
    if status == "completed":
        result["content"] = [{"type": "text", "text": state["output"]}]
    elif status == "error":
        result["error"] = {"type": "tool", "message": state["error"]}
    else:
        raise ValueError(f"unsettled fixture tool: {part['tool']}")
    return {
        "type": "tool", "id": part["callID"], "name": part["tool"], "state": result,
        "time": {"created": state["time"]["start"], "completed": state["time"]["end"]},
    }


def project_message(message, workspace):
    info, parts = message["info"], message["parts"]
    kind = info["role"]
    result = {"id": info["id"], "type": kind, "time": info["time"]}
    if kind == "user":
        result["text"] = "\n".join(part["text"] for part in parts if part["type"] == "text")
        result["files"] = []
        for part in parts:
            if part["type"] == "file":
                file = workspace / part["source"]["path"]
                result["files"].append({
                    "data": base64.b64encode(file.read_bytes()).decode(),
                    "mime": part["mime"], "source": {"type": "inline"},
                    "name": part["filename"],
                })
    elif kind == "assistant":
        result.update(
            agent=info["agent"], model={"id": info["modelID"], "providerID": info["providerID"]},
            content=[assistant_part(part) for part in parts], finish="stop",
            cost=info["cost"], tokens=info["tokens"],
        )
    else:
        raise ValueError(f"unexpected fixture message: {kind}")
    return result


def main():
    source, workspace = map(pathlib.Path, sys.argv[1:])
    fixture = json.loads(source.read_bytes())
    messages = [project_message(message, workspace) for message in fixture["messages"]]
    assistant = next(message for message in reversed(messages) if message["type"] == "assistant")
    info = {key: fixture["info"][key] for key in ("id", "projectID", "title", "time")}
    info.update(location={"directory": str(workspace.resolve())},
                cost=assistant["cost"], tokens=assistant["tokens"])
    print(json.dumps({"info": info, "messages": messages}))


if __name__ == "__main__":
    main()
