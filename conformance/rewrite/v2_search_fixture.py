#!/usr/bin/env python3
"""Pair standalone V2 search and directory reads with the pinned release and a loopback model."""

import base64
import json
from threading import Event

from capture import probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, initialize_repository, pair_checks, server
from v2_instruction_fixture import message_text, provider


SCOPE = "scoped λ"
PROBES = {
    "literal": {"pattern": "mark.one", "path": SCOPE, "include": "*.txt", "literal": True},
    "regex": {"pattern": "^mark.one (alpha|gamma)$", "path": SCOPE, "include": "*.txt"},
    "alias": {"pattern": "mark.one", "path": "alias.txt", "literal": True},
    "file": {"pattern": r"^mark\.one (alpha|beta|delta)$", "path": SCOPE + "/lines.txt", "caseSensitive": False},
    "limit": {"pattern": "mark.one", "path": SCOPE + "/lines.txt", "literal": True, "limit": 1},
    "empty": {"pattern": "not present"},
    "invalid-input": {"pattern": ""},
    "invalid-regex": {"pattern": "["},
    "invalid-glob": {"pattern": "mark", "include": "["},
    "missing": {"pattern": "mark", "path": "missing file"},
    "external": {"pattern": "private fixture line", "path": "../external.txt"},
    "glob-scoped": {"pattern": "*.txt", "path": SCOPE},
    "glob-hidden": {"pattern": "*.txt", "path": SCOPE, "hidden": True},
    "glob-all": {"pattern": "", "path": SCOPE},
    "glob-root-hidden": {"pattern": "**/*", "hidden": True},
    "glob-limit": {"pattern": "*.txt", "path": SCOPE, "hidden": True, "limit": 1},
    "glob-unset": {"pattern": "outside.txt", "path": "undefined"},
    "glob-empty": {"pattern": "*.does-not-exist"},
    "glob-invalid": {"pattern": "["},
    "glob-zero": {"pattern": "*.txt", "limit": 0},
    "glob-missing": {"pattern": "*.txt", "path": "missing directory"},
    "glob-file": {"pattern": "*.txt", "path": "outside.txt"},
    "glob-external": {"pattern": "external.txt", "path": ".."},
    "read-page": {"path": SCOPE, "limit": 2},
    "read-next": {"path": SCOPE, "offset": 3},
    "read-empty": {"path": SCOPE + "/empty"},
    "read-past-end": {"path": SCOPE, "offset": 20},
    "read-scoped-denied": {"path": SCOPE},
    "read-external-denied": {"path": "../external"},
}
MATCH_COUNTS = {"literal": 2, "regex": 2, "alias": 2, "file": 3, "limit": 1, "empty": 0}
GLOB_PATHS = {
    "glob-scoped": [f"<workspace>/{SCOPE}/lines.txt"],
    "glob-hidden": [f"<workspace>/{SCOPE}/.hidden.txt", f"<workspace>/{SCOPE}/lines.txt"],
    "glob-all": [f"<workspace>/{SCOPE}/excluded.md", f"<workspace>/{SCOPE}/lines.txt"],
    "glob-root-hidden": ["<workspace>/outside.txt", *(f"<workspace>/{SCOPE}/{name}"
                                                    for name in (".hidden.txt", "excluded.md", "lines.txt"))],
    "glob-unset": ["<workspace>/outside.txt"],
    "glob-empty": ["No files found"],
}
DIRECTORY_PAGES = {
    "read-page": (f"Read directory {SCOPE}, entries 1-2\nempty/\n.hidden.txt\n"
                  "[Output truncated. Continue reading with offset: 3]", True),
    "read-next": (f"Read directory {SCOPE}, entries 3-4\nexcluded.md\nlines.txt", False),
    "read-empty": (f"Read directory {SCOPE}/empty, 0 entries", False),
    "read-past-end": (f"Read directory {SCOPE}, 0 entries", False),
}
MEDIA_FILES = {
    "image": ("media/input.png", "image/png", "Image read successfully",
              "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNQMAgAAAEUAKFHFW4+AAAAAElFTkSuQmCC"),
    "pdf": ("media/input.pdf", "application/pdf", "PDF read successfully", "JVBERi0xLjQKJSVFT0YK"),
    "corrupt": ("media/corrupt.png", "image/png", "Image read successfully",
                "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aW4cAAAAASUVORK5CYII="),
}


def search_tool(label):
    prefix = label.split("-", 1)[0]
    return prefix if prefix in ("glob", "read") else "grep"


def rule(action, effect, resource="*"):
    return {"action": action, "resource": resource, "effect": effect}


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace = state / "grep workspace"
    initialize_repository(workspace, env)
    scope = workspace / SCOPE
    scope.mkdir()
    (scope / "lines.txt").write_text("mark.one alpha\nMARK.ONE beta\nmarkXone gamma\nmark.one delta\n")
    (scope / "excluded.md").write_text("mark.one excluded\n")
    (scope / ".hidden.txt").write_text("hidden file\n")
    (scope / "empty").mkdir()
    (workspace / "alias.txt").symlink_to(scope / "lines.txt")
    (workspace / "outside.txt").write_text("mark.one outside\n")
    (state / "external.txt").write_text("private fixture line\n")
    (state / "external").mkdir()
    (state / "external" / "hidden-from-model.txt").touch()
    checks, catalogs = {}, {}

    media_cases = {f"read-{kind}-{model}": (kind, model) for kind in MEDIA_FILES for model in ("scripted", "multimodal")}

    def script(prompt, request):
        if not prompt.startswith("Search fixture "):
            return {"role": "assistant", "content": "Fixture finished"}, "stop"
        label = prompt.removeprefix("Search fixture ")
        catalogs[label] = {entry["function"]["name"]: entry["function"] for entry in request.get("tools", [])}
        if label not in PROBES and label not in media_cases:
            return {"role": "assistant", "content": "Fixture finished"}, "stop"
        tool = search_tool(label)
        require(tool in catalogs[label], f"{daemon.source} does not advertise {tool} for {label}")
        arguments = ({"path": MEDIA_FILES[media_cases[label][0]][0]} if label in media_cases else PROBES[label])
        call = {"index": 0, "id": "call_search_fixture", "type": "function",
                "function": {"name": tool, "arguments": json.dumps(arguments)}}
        return {"role": "assistant", "tool_calls": [call]}, "tool_calls"

    def call(method, route, body=None, status=200):
        reply = probe(port, method, route, USER, body, password=PASSWORD)
        require(reply["status"] == status, f"{daemon.source} {method} {route}: {reply!r}")
        return (reply.get("body") or {}).get("data")

    def normalize(text):
        return text.replace(str(workspace), "<workspace>").replace(str(state), "<state>")

    def turn(label, permissions=()):
        tool = search_tool(label)
        model = media_cases[label][1] if label in media_cases else "scripted"
        first_request = len(requests)
        session = "ses_grep_fixture_" + label.replace("-", "_")
        route = "/api/session/" + session
        call("POST", "/api/session", {"id": session, "agent": "build", "permissions": list(permissions),
             "model": {"providerID": "fixture", "id": model}, "location": {"directory": str(workspace)}})
        call("POST", route + "/prompt", {"text": "Search fixture " + label})
        if label in ("literal", "glob-scoped"):
            pending = until(lambda: call("GET", route + "/permission"), f"{daemon.source} asks to {tool}")
            require(len(pending) == 1, f"{daemon.source} asked for unexpected permissions: {pending!r}")
            request = pending[0]
            permission = {key: request[key] for key in ("action", "resources", "save", "metadata")}
            permission["source"] = {key: request["source"][key] for key in ("type", "id")}
            checks[tool + "-permission"] = permission
            call("POST", route + "/permission/" + request["id"] + "/reply", {"decision": "once"}, status=204)
        call("POST", f"/api/experimental/session/{session}/wait", status=204)
        if label not in PROBES and label not in media_cases:
            return
        history = call("GET", route + "/message")
        parts = [part for row in history for part in row.get("content", []) if part.get("id") == "call_search_fixture"]
        require(len(parts) == 1 and parts[0].get("name") == tool, f"{daemon.source} missing {label} result: {parts!r}")
        result = parts[0]["state"]
        if label in media_cases:
            kind, model = media_cases[label]
            path, mime, text, data = MEDIA_FILES[kind]
            uri = f"data:{mime};base64,{data}"
            file_part = {"type": "file", "uri": uri, "mime": mime, "name": path}
            if kind == "corrupt":
                omission = "[1 image omitted: could not be decoded.]"
                file_part = {"type": "text", "text": omission}
            expected = {"status": "completed", "input": {"path": path}, "metadata": {"truncated": False},
                        "content": [{"type": "text", "text": text}, file_part]}
            require(result == expected, f"{daemon.source} unexpected {label} attachment: {result!r}")
            following = requests[-1]["messages"]
            tool = {"role": "tool", "tool_call_id": "call_search_fixture", "content": text}
            if kind == "corrupt":
                tool["content"] += "\n" + omission
                expected_messages = [tool]
            elif model == "multimodal":
                media_part = ({"type": "image_url", "image_url": {"url": uri}} if kind == "image" else
                              {"type": "file", "file": {"filename": path, "file_data": uri}})
                expected_messages = [tool, {"role": "user", "content": [media_part]}]
            else:
                tool["content"] += f'\nERROR: Cannot read "{path}" (this model does not support {kind} input). Inform the user.'
                expected_messages = [tool]
            require(following[-len(expected_messages):] == expected_messages,
                    f"{daemon.source} unexpected {label} provider continuation: {following[-2:]!r}")
            checks[label] = {"history": result, "provider": expected_messages}
            return
        status = "completed" if label in MATCH_COUNTS or label in GLOB_PATHS or label in DIRECTORY_PAGES or label == "glob-limit" else "error"
        require(result["status"] == status and result["input"] == PROBES[label],
                f"{daemon.source} unexpected {label} result: {result!r}")
        wire_results = [message_text(message) for request in requests[first_request:] for message in request["messages"]
                        if message.get("tool_call_id") == "call_search_fixture"]
        require(wire_results, f"{daemon.source} did not deliver {label} result to the model")
        if status == "completed":
            text = wire_results[0]
            if tool == "grep":
                metadata = {"matches": MATCH_COUNTS[label], "truncated": label == "limit"}
                normalized = normalize(text)
            elif tool == "read":
                normalized, truncated = DIRECTORY_PAGES[label]
                require(text == normalized, f"{daemon.source} unexpected {label} page: {text!r}")
                metadata = {"truncated": truncated}
            elif label == "glob-limit":
                path, blank, notice = normalize(text).splitlines()
                require(path in GLOB_PATHS["glob-hidden"] and not blank and "showing first 1 results" in notice,
                        f"{daemon.source} invalid truncated output: {text!r}")
                metadata, normalized = {"count": 1, "truncated": True}, notice
            else:
                paths = sorted(normalize(text).splitlines())
                require(paths == GLOB_PATHS[label], f"{daemon.source} unexpected {label} paths: {paths!r}")
                metadata, normalized = {"count": 0 if label == "glob-empty" else len(paths), "truncated": False}, paths
            require(result["content"] == [{"type": "text", "text": text}] and result["metadata"] == metadata,
                    f"{daemon.source} unexpected {label} content or metadata: {result!r}")
            checks[label] = {"status": status, "content": normalized, "metadata": metadata}
            return
        error = result["error"]
        require(json.loads(wire_results[0]) == {"error": error, "content": []},
                f"{daemon.source} unexpected {label} model error: {wire_results[0]!r}")
        message = normalize(error["message"])
        if label in ("invalid-input", "glob-zero"):
            summary, separator, details = message.partition("\n\nArguments provided:\n")
            arguments, advice, remainder = details.partition("\n\nUpdate the arguments and call the tool again.")
            require(separator and advice and not remainder and json.loads(arguments) == PROBES[label],
                    f"{daemon.source} unexpected argument diagnostic: {message!r}")
            message = summary
        if label in ("invalid-regex", "invalid-glob", "glob-invalid"):
            # The system and bundled rg versions can format parser diagnostics differently.
            expected = {"invalid-regex": "Invalid regex pattern", "invalid-glob": "Invalid glob in include",
                        "glob-invalid": "Invalid glob in pattern"}[label]
            require(message.startswith(expected) and "unclosed character class" in message,
                    f"{daemon.source} unexpected {label} diagnostic: {message!r}")
            message = expected
        checks[label] = {"status": status, "error": {"type": error["type"], "message": message}}

    with provider(*(Event() for _ in range(4)), chat_override=script) as (config, requests, _):
        models = config["providers"]["fixture"]["models"]
        models["multimodal"] = {**models["scripted"], "capabilities": {"tools": True, "input": ["text", "image", "pdf"], "output": ["text"]}}
        with server(daemon, state, workspace, {**env, "OPENCODE_CONFIG_CONTENT": json.dumps(config)}) as (port, _, _):
            turn("default")
            turn("grep-denied", [rule("grep", "deny")])
            turn("glob-denied", [rule("glob", "deny")])
            for label in PROBES:
                tool = search_tool(label)
                permissions = [rule(tool, "allow")]
                if label in ("literal", "glob-scoped"):
                    permissions.append(rule(tool, "ask", PROBES[label]["pattern"]))
                if label in ("external", "glob-external", "read-external-denied"):
                    permissions.append(rule("external_directory", "deny"))
                if label == "read-scoped-denied":
                    permissions.append(rule("read", "deny", SCOPE))
                turn(label, permissions)
            (workspace / "media").mkdir()
            for path, _, _, data in MEDIA_FILES.values():
                (workspace / path).write_bytes(base64.b64decode(data))
            for label in media_cases:
                turn(label, [rule("read", "allow")])
        config["experimental"] = {"full_codemode": True}
        with server(daemon, state, workspace, {**env, "OPENCODE_CONFIG_CONTENT": json.dumps(config),
                                              "OPENCODE_FLAGS": "full_codemode"}) as (port, _, _):
            turn("full", [rule("execute", "allow")])
            turn("execute-denied", [rule("execute", "deny")])

    require("execute" in catalogs["full"] and "execute" not in catalogs["execute-denied"],
            f"{daemon.source} did not apply Code Mode permissions")
    for tool in ("grep", "glob"):
        catalog = {label: tool in catalogs[label] for label in ("default", tool + "-denied", "full", "execute-denied")}
        require(catalog == {"default": True, tool + "-denied": False, "full": False, "execute-denied": True},
                f"{daemon.source} unexpected Code Mode {tool} policy: {catalog!r}")
        checks[tool + "-catalog"] = catalog
        schema = catalogs["default"][tool]["parameters"]
        checks[tool + "-schema"] = {"required": schema.get("required", []), "additionalProperties": schema.get("additionalProperties"),
                                    "properties": {name: {key: field[key] for key in ("type", "minimum", "maximum", "minLength") if key in field}
                                                   for name, field in schema["properties"].items()}}
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 search tools", __doc__)
