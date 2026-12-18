#!/usr/bin/env python3
"""Compare native V2 session creation, import, and fork with pinned OpenCode."""

import argparse
from contextlib import closing
from copy import deepcopy
import hashlib
import http.client
import json
from pathlib import Path
import re
import sys
import tempfile
import time

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import (
    HOST, LOCATION, credential, git, initialize_repository, location_body, prepare, query, request, server,
)
from v2_daemon import select_daemon
from v2_session_reads_fixture import (
    AUTH_REQUIRED, BASIC, IMPORT, SESSION, UNKNOWN_ERROR, difference, missing, normalize_paths, response,
)
from v2_transcript_history_fixture import MODEL, history, message, page_body


CREATE_ID = "ses_write_parent"
IMPORT_ID = "ses_write_import"
MISSING_ID = "ses_write_missing"
ZERO_TOKENS = {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}}
PERMISSIONS = [
    {"action": "read", "resource": "*", "effect": "ask"},
    {"action": "edit", "resource": "protected/*", "effect": "deny"},
]
METADATA = {"fixture": {"enabled": True, "labels": ["nested", "π"], "unset": None}}
GENERATED = "<generated-session-id>"
CLOCK = "<write-clock>"
MAX_DATE_MS = 8_640_000_000_000_000


def post(port, path, payload, authorization=BASIC):
    headers = {"Accept": "application/json", "Content-Type": "application/json"}
    if authorization is not None:
        headers["Authorization"] = authorization
    if payload is not None and not isinstance(payload, bytes):
        payload = json.dumps(payload, ensure_ascii=False).encode()
    with closing(http.client.HTTPConnection(HOST, port, timeout=5)) as conn:
        try:
            conn.request("POST", path, payload, headers)
            reply = conn.getresponse()
            raw = reply.read()
        except (OSError, http.client.HTTPException) as error:
            return {"transport_error": str(error)}
        media = reply.headers.get_content_type() if reply.getheader("Content-Type") else None
        result = {"status": reply.status, "media_type": media}
        if challenge := reply.getheader("WWW-Authenticate"):
            result["www_authenticate"] = challenge
        if reply.status == 401 and raw:
            result["wire_body"] = raw.decode(errors="replace")
        if raw:
            body = raw.decode(errors="replace")
            if media == "application/json":
                try:
                    result["body"] = json.loads(body)
                except ValueError:
                    result["invalid_json"] = body
            else:
                result["body"] = body
        return result


def invalid(message, *path):
    if path:
        message += "\n  at " + "".join(f"[{json.dumps(part)}]" for part in path)
    return response({"_tag": "InvalidRequestError", "message": message, "kind": "Payload"}, 400)


def conflict(session_id, *, messages=False):
    reason = "Session messages already exist" if messages else "Session already exists"
    return response({
        "_tag": "ConflictError", "resource": session_id, "message": f"{reason}: {session_id}",
    }, 409)


def data(info):
    return response({"data": info})


def payload_data(result):
    body = result.get("body")
    return body.get("data") if isinstance(body, dict) else None


def created(project, workspace, *, session_id=GENERATED, **fields):
    return {
        "id": session_id, "projectID": project, "location": {"directory": str(workspace)},
        "cost": 0, "tokens": ZERO_TOKENS, "time": {"created": CLOCK, "updated": CLOCK}, **fields,
    }


def source_info(source_dir):
    return {
        "id": IMPORT_ID, "projectID": "source-project", "subpath": "source-subpath",
        "location": {"directory": str(source_dir)}, "title": "Imported session — π",
        "agent": "fixture-agent", "model": MODEL, "outcome": "succeeded", "metadata": METADATA,
        "permissions": PERMISSIONS, "cost": 1.25,
        "tokens": {"input": 2, "output": 3, "reasoning": 4, "cache": {"read": 5, "write": 6}},
        "time": {
            "created": 1_730_000_000_000, "updated": 1_730_000_000_002, "archived": 1_730_000_000_003,
            "busy": 1_730_000_000_004, "idle": 1_730_000_000_005, "viewed": 1_730_000_000_006,
        },
    }


def imported(info, project, directory, *, subpath=None):
    result = {**info, "projectID": project, "location": {"directory": str(directory)}}
    result["time"] = {**info["time"], "updated": CLOCK}
    times = result["time"]
    for event in ("busy", "viewed"):
        if "idle" not in times:
            times.pop(event, None)
        elif event in times:
            times[event] = min(times[event], times["idle"])
    if subpath is None:
        del result["subpath"]
    else:
        result["subpath"] = subpath
    return result


def legacy_messages(rows):
    """Build a pre-v2.1 export and the wire messages OpenCode restores from it."""
    assistant = deepcopy(next(row for row in rows if row["type"] == "assistant"))
    assistant["id"] = "msg_write_legacy_assistant"
    old_assistant = deepcopy(assistant)
    old_assistant["providerState"] = old_assistant.pop("native")
    reasoning, text, tool = old_assistant["content"]
    reasoning["state"] = reasoning.pop("native")
    text["state"] = {"fixture": "the current native field takes precedence"}
    tool["providerState"] = {"fixture": {"stage": "call"}, "baseline": True}
    del tool["native"]
    tool["providerResultState"] = {"fixture": {"stage": "result"}, "additional": ["kept"]}
    assistant["content"][2]["native"] = {"fixture": {"stage": "result"}, "baseline": True, "additional": ["kept"]}

    compaction = deepcopy(next(row for row in rows if row["type"] == "compaction"))
    compaction["id"] = "msg_write_legacy_compaction"
    old_compaction = {**compaction, "providerState": {"fixture": True}, "recent": "The first message was kept."}
    compaction.update({"native": {"fixture": True}, "metadata": {"recent": old_compaction["recent"]}})
    window = {"role": "user", "content": [{"type": "media", "data": "eA==", "mediaType": "text/plain"}]}
    replacement = {**compaction, "id": "msg_write_legacy_window", "metadata": {"recent": "Durable text"}}
    old_replacement = {**replacement, "providerContext": {"messages": [window]}, "recent": "Stale text"}
    replacement["native"] = {"messages": [{
        **window,
        "content": [{"type": "media", "media": {"source": {
            "type": "base64", "data": "eA==", "mediaType": "text/plain",
        }}}],
    }]}
    return [old_assistant, old_compaction, old_replacement], [assistant, compaction, replacement]


def fractional_history(rows):
    assistant = deepcopy(next(row for row in rows if row["type"] == "assistant"))
    assistant["id"] = "msg_write_fractional_assistant"
    assistant["time"] = {"created": -2.875, "firstToken": -2.25, "streamed": 2.5, "completed": 3.875}
    reasoning, _, tool = assistant["content"]
    reasoning["time"] = {"created": 1.25, "completed": -1.875}
    tool["time"] = {"created": 1.25, "ran": 1.5, "completed": -1.875}
    tool["state"]["input"]["time"] = {"created": 8.75}
    assistant["retry"] = {"attempt": 1, "at": -2.875, "error": {"type": "fixture", "message": "Retry"}}
    assistant["cost"] = 0.75
    assistant["tokens"]["input"] = 1.5

    clipped = deepcopy(assistant)
    clipped["time"] = {"created": -2, "firstToken": -2, "streamed": 2, "completed": 3}
    clipped["content"][0]["time"] = {"created": 1, "completed": -1}
    clipped["content"][2]["time"] = {"created": 1, "ran": 1, "completed": -1}
    clipped["retry"]["at"] = -2
    users = [
        {**message("write_time_min", "user", 0, text="Earliest DateTime"), "time": {"created": -MAX_DATE_MS}},
        {**message("write_time_max", "user", 0, text="Latest DateTime"), "time": {"created": MAX_DATE_MS}},
    ]
    unfinished = {**assistant, "id": "msg_write_unfinished", "time": {"created": 1.5}}
    compaction = deepcopy(next(row for row in rows if row["type"] == "compaction"))
    compaction["id"] = "msg_write_ignored_time"
    compaction["time"] = {"created": 1}
    # Completed compaction time has only a created field. The extra date is stripped.
    with_extra_time = {**compaction, "time": {"created": 1.25, "completed": MAX_DATE_MS + 1}}
    return [assistant, *users, unfinished, with_extra_time], [clipped, *users, compaction]


def collect(daemon, state):
    env = isolated_environment(state)
    workspace, _, _, _, _, _, project = prepare(state, env)
    alternate = state / "alternate workspace"
    initialize_repository(alternate, env)
    git(alternate, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", "V2 Session Write Alternate")
    alternate_project = git(alternate, env, "rev-parse", "HEAD")
    parent_dir = alternate / "nested + λ"
    parent_dir.mkdir()
    destination = workspace / "missing import destination"
    existing_file = workspace / "existing file.txt"
    existing_file.write_text("fixture\n")
    file_project = hashlib.sha1(f"directory:{existing_file}".encode()).hexdigest()
    unopened = state / "undiscovered workspace"
    initialize_repository(unopened, env)
    git(unopened, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", "V2 Session Write Undiscovered")
    rows = history(workspace, project)
    source = source_info(alternate)
    primary_import = imported(source, project, workspace)
    observations, failures = {}, []
    expected_projects = sorted([
        {"id": project, "canonical": str(workspace), "vcs": "git"},
        {"id": alternate_project, "canonical": str(alternate), "vcs": "git"},
    ], key=lambda row: row["id"])

    def record(label, actual, expected):
        observations[label] = normalize_paths(actual, state)
        if (problem := difference(observations[label], normalize_paths(expected, state))) is not None:
            failures.append(f"{label}: {problem}")
        row = payload_data(observations[label])
        if isinstance(row, dict) and row.get("projectID") == file_project:
            row["projectID"] = "<file-project>"

    def unexpected(label, actual):
        body = actual.get("body")
        if isinstance(body, dict) and re.fullmatch(r"err_[0-9a-f]{8}", str(body.get("ref"))):
            actual = {**actual, "body": {**body, "ref": "<error-ref>"}}
        record(label, actual, UNKNOWN_ERROR)

    def check(condition, label, message):
        if not condition:
            failures.append(f"{label}: {message}")

    def ready(label, pid, result):
        if result.get("status") != 200 or result.get("body", {}).get("pid") != pid:
            raise ValueError(f"{label}: discovery did not confirm the launched daemon: {result!r}")

    def write(label, port, path, payload, expected):
        # Check clocks and generated IDs before normalizing those fields for the comparison.
        before = time.time_ns() // 1_000_000
        actual = post(port, path, payload)
        after = time.time_ns() // 1_000_000
        normalized = deepcopy(actual)
        row = payload_data(normalized)
        if isinstance(row, dict):
            if expected["id"] == GENERATED:
                session_id = row.get("id")
                check(isinstance(session_id, str) and session_id.startswith("ses_") and len(session_id) > 4,
                      label, f"invalid generated session ID: {session_id!r}")
                row["id"] = GENERATED
            times = row.get("time")
            if isinstance(times, dict):
                if path == SESSION or path.endswith("/fork"):
                    check(times.get("created") == times.get("updated"), label,
                          "write did not set created and updated to the same timestamp")
                for field, value in expected["time"].items():
                    if value == CLOCK:
                        timestamp = times.get(field)
                        check(type(timestamp) is int and before <= timestamp <= after,
                              label, f"{field} {timestamp!r} is outside the write interval [{before}, {after}]")
                        if field in times:
                            times[field] = CLOCK
        record(label, normalized, data(expected))
        return actual

    def detail(label, port, session_id, expected, original):
        actual = request(port, f"{SESSION}/{session_id}", BASIC)
        check(actual == original, label, "detail differs from the original write response")
        row = payload_data(actual)
        if isinstance(row, dict):
            if expected["id"] == GENERATED and row.get("id") == session_id:
                row["id"] = GENERATED
            if isinstance(row.get("time"), dict):
                for field, value in row["time"].items():
                    check(type(value) is int, label, f"{field} timestamp is not a JSON integer: {value!r}")
                for field, value in expected["time"].items():
                    if value == CLOCK and field in row["time"]:
                        row["time"][field] = CLOCK
        record(label, actual, data(expected))

    def messages(label, port, session_id, rows, *, order="asc"):
        path = query(f"{SESSION}/{session_id}/message", [("order", order)])
        record(label, request(port, path, BASIC), response(page_body(rows, order)))

    def fork_history(label, port, session_id, expected):
        actual = request(port, f"{SESSION}/{session_id}/message?order=asc", BASIC)
        entries = payload_data(actual)
        if isinstance(entries, list):
            ids = [entry.get("id") for entry in entries]
            valid_ids = all(isinstance(value, str) and re.fullmatch(r"msg_[A-Za-z0-9]+_[0-9]+", value)
                            for value in ids)
            check(valid_ids and len(set(ids)) == len(ids), label,
                  "fork history does not have distinct generated message IDs")
            if valid_ids:
                check(not set(ids) & {entry["id"] for entry in expected}, label, "fork reused a source message ID")
            check(actual["body"] == page_body(entries, "asc"), label, "fork history cursors do not use its copied IDs")
            actual["body"] = {"data": [{key: value for key, value in entry.items() if key != "id"} for entry in entries]}
        record(label, actual, data([{key: value for key, value in entry.items() if key != "id"} for entry in expected]))

    def fork_notice(label, port, session_id):
        actual = request(port, f"{SESSION}/{session_id}/inbox", BASIC)
        entries = payload_data(actual)
        if isinstance(entries, list) and len(entries) == 1:
            item = entries[0]
            check(item.get("id") == f"msg_fork_notice_{session_id}" and item.get("sessionID") == session_id,
                  label, "notice does not belong to the fork")
            check(type(item.get("time", {}).get("created")) is int, label, "notice lacks a creation timestamp")
            check(bool(item.get("payload", {}).get("text")), label, "notice lacks text")
            item["id"], item["sessionID"], item["time"]["created"] = "msg_fork_notice_<child>", GENERATED, CLOCK
            item["payload"]["text"] = "<notice-text>"
        record(label, actual, data([{
            "id": "msg_fork_notice_<child>", "sessionID": GENERATED, "type": "synthetic", "delivery": "steer",
            "time": {"created": CLOCK}, "payload": {"text": "<notice-text>", "description": "Fork notice"},
        }]))

    forks = []

    def fork(port, label, payload, boundary, forked_rows):
        expected = created(project, workspace, title=source["title"] + " (fork #1)", model=MODEL,
                           agent=source["agent"], metadata=METADATA, permissions=PERMISSIONS,
                           fork={"sessionID": IMPORT_ID, "boundary": boundary})
        actual = write(f"fork-{label}", port, f"{SESSION}/{IMPORT_ID}/fork", payload, expected)
        child = payload_data(actual) or {}
        if session_id := child.get("id"):
            fork_history(f"fork-{label}-history", port, session_id, forked_rows)
            fork_notice(f"fork-{label}-notice", port, session_id)
            forks.append((label, session_id, expected, forked_rows))

    def catalog(label, port):
        actual = request(port, "/api/project", BASIC)
        if isinstance(actual.get("body"), list):
            actual["body"] = sorted(
                ({"id": row.get("id"), "canonical": row.get("canonical"), "vcs": row.get("vcs")}
                 for row in actual["body"]), key=lambda row: row["id"],
            )
        record(label, actual, response(expected_projects))

    def transfer(info, rows, directory=None):
        payload = {"info": info, "messages": rows}
        if directory is not None:
            payload["location"] = {"directory": str(directory)}
        return payload

    selection_id = "ses_write_selection"
    selection_path = f"{SESSION}/{selection_id}"
    changed_model = {"id": "selected", "providerID": "fixture-provider"}
    selected = {"agent": "plan", "model": {**changed_model, "variant": "default"}, "viewed": 20}

    def read_selection(label, port):
        row = payload_data(request(port, selection_path, BASIC)) or {}
        record(label, {"agent": row.get("agent"), "model": row.get("model"), "viewed": row.get("time", {}).get("viewed")},
               selected)
        history = payload_data(request(port, f"{selection_path}/message?order=asc", BASIC)) or []
        projected = [{key: value for key, value in entry.items() if key not in ("id", "time")} for entry in history]
        record(f"{label}-transcript", data(projected), data([
            {"type": "agent-switched", "agent": "plan", "previous": "build"},
            {"type": "model-switched", "model": changed_model, "previous": MODEL},
        ]))

    with server(daemon, state, workspace, env) as (port, pid, discovery):
        ready("startup", pid, discovery)
        record("startup-location", request(port, LOCATION, BASIC),
               response(location_body(workspace, project, workspace, workspace)))
        for label, route in (("create", SESSION), ("import", IMPORT)):
            record(f"{label}-auth-required-before-payload", post(port, route, b"{", None), AUTH_REQUIRED)
            record(f"{label}-wrong-password", post(port, route, {}, f"Basic {credential(password='wrong')}"),
                   AUTH_REQUIRED)

        for label, payload, expected in (
            ("missing-body", None, invalid("Expected object")),
            ("malformed-json", b"{", invalid("Expected a valid JSON body")),
            ("null-body", b"null", invalid("Expected object")),
            ("array-body", [], invalid("Expected object")),
            ("bad-id", {"id": "invalid"}, invalid('Expected a string starting with "ses"', "id")),
            ("bad-title", {"title": 0}, invalid("Expected string | null", "title")),
            ("incomplete-model", {"model": {"id": "m"}}, invalid("Missing key", "model", "providerID")),
            ("bad-model-variant", {"model": {"id": "", "providerID": "", "variant": None}},
             invalid("Expected string", "model", "variant")),
            ("incomplete-location", {"location": {}}, invalid("Missing key", "location", "directory")),
            ("bad-metadata", {"metadata": []}, invalid("Expected Session.Metadata | null", "metadata")),
            ("bad-permission-effect", {"permissions": [{"action": "read", "resource": "*", "effect": "invalid"}]},
             invalid("Expected Permission.Effect", "permissions", 0, "effect")),
            ("missing-parent", {"id": "ses_write_orphan", "parentID": MISSING_ID}, missing(MISSING_ID)),
        ):
            record(f"create-{label}", post(port, SESSION, payload), expected)

        no_title = write("create-omitted-title", port, SESSION, {}, created(project, workspace))
        empty_title = created(project, workspace, session_id="ses", title="")
        empty_result = write("create-empty-title-with-prefix-only-id", port, SESSION,
                             {"id": "ses", "title": ""}, empty_title)
        null_fields = dict.fromkeys((
            "id", "parentID", "title", "agent", "model", "location", "metadata", "permissions",
        ))
        write("create-explicit-nulls", port, SESSION, null_fields, created(project, workspace))
        empty_model = {"id": "", "providerID": "", "variant": ""}
        write("create-empty-model-fields", port, SESSION, {"model": empty_model, "agent": ""},
              created(project, workspace, model=empty_model, agent=""))
        default_model = {"id": "fixture-model", "providerID": "fixture-provider"}
        write("create-default-model-variant", port, SESSION, {"model": default_model},
              created(project, workspace, model={**default_model, "variant": "default"}))
        missing_directory = workspace / "missing"
        write("create-at-missing-subdirectory", port, SESSION, {"location": {"directory": str(missing_directory)}},
              created(project, missing_directory, subpath=missing_directory.name))
        parent_fields = {
            "title": "External parent", "agent": "fixture-agent", "model": MODEL,
            "metadata": METADATA, "permissions": PERMISSIONS,
        }
        expected_parent = created(alternate_project, parent_dir, session_id=CREATE_ID, subpath=parent_dir.name,
                                  **parent_fields)
        parent_result = write("create-discovers-alternate-project", port, SESSION,
                              {"id": CREATE_ID, "location": {"directory": str(parent_dir)}, **parent_fields},
                              expected_parent)
        path = query(SESSION, [("project", alternate_project)])
        actual_list = request(port, path, BASIC)
        listed_rows = payload_data(actual_list)
        parent_row = payload_data(parent_result)
        check(isinstance(parent_row, dict) and listed_rows == [parent_row], "list-resolved-project",
              "project-scoped list did not return the newly discovered session")
        if isinstance(listed_rows, list):
            for row in listed_rows:
                if isinstance(row, dict) and isinstance(row.get("time"), dict):
                    for field in ("created", "updated"):
                        if field in row["time"]:
                            row["time"][field] = CLOCK
            actual_list["body"].pop("cursor", None)
        record("list-resolved-project", actual_list, data([expected_parent]))

        catalog("project-catalog-includes-create-target", port)

        retry_create = {"id": CREATE_ID, "parentID": MISSING_ID, "title": "Changed",
                        "location": {"directory": str(workspace)}, "metadata": {}, "permissions": []}
        retry = post(port, SESSION, retry_create)
        record("create-idempotent-retry", {"unchanged": retry == parent_result}, {"unchanged": True})
        child_id = "ses_write_child"
        child_fields = {"parentID": CREATE_ID, "metadata": METADATA, "permissions": PERMISSIONS}
        expected_child = created(alternate_project, parent_dir, session_id=child_id, subpath=parent_dir.name,
                                 **child_fields)
        child_result = write("create-child-inherits-location-metadata-permissions", port, SESSION,
                             {"id": child_id, "parentID": CREATE_ID, "location": {"directory": str(workspace)}},
                             expected_child)
        write("create-child-overrides-metadata-permissions", port, SESSION,
              {"parentID": CREATE_ID, "metadata": {}, "permissions": []},
              created(alternate_project, parent_dir, subpath=parent_dir.name, parentID=CREATE_ID,
                      metadata={}, permissions=[]))

        payload = transfer(source, rows)
        for label, invalid_payload, expected in (
            ("missing-info", {}, invalid("Missing key", "info")),
            ("missing-messages", {"info": source}, invalid("Missing key", "messages")),
            ("bad-cost", transfer({**source, "cost": "USD"}, []), invalid("Expected Money.USD", "info", "cost")),
            ("bad-message-id", transfer(source, [{**rows[0], "id": "msg"}]),
             invalid('Expected a string starting with "msg_"', "messages", 0, "id")),
            ("bad-message-type", transfer(source, [{**rows[0], "type": "unknown"}]),
             invalid("Expected Session.Message.Info", "messages", 0)),
            ("bad-message-timestamp", transfer(source, [{**rows[0], "time": {"created": "invalid"}}]),
             invalid("Expected number", "messages", 0, "time", "created")),
            ("missing-parent", transfer({**source, "parentID": MISSING_ID}, []), missing(MISSING_ID)),
        ):
            record(f"import-{label}", post(port, IMPORT, invalid_payload), expected)
        record("invalid-import-left-no-session", request(port, f"{SESSION}/{IMPORT_ID}", BASIC), missing(IMPORT_ID))

        import_result = write("import-recomputes-default-target", port, IMPORT, payload, primary_import)
        messages("import-ascending-payload-order", port, IMPORT_ID, rows)
        messages("import-descending-payload-order", port, IMPORT_ID, rows[::-1], order="desc")

        fork_path = f"{SESSION}/{IMPORT_ID}/fork"
        for label, path, request_body, expected in (
            ("missing-body", fork_path, None, invalid("Expected object")),
            ("array-body", fork_path, [], invalid("Expected object")),
            ("null-body", fork_path, b"null", invalid("Expected object")),
            ("bad-before", fork_path, {"before": "invalid"},
             invalid('Expected a string starting with "msg_"', "before")),
            ("missing-source", f"{SESSION}/{MISSING_ID}/fork", {}, missing(MISSING_ID)),
            ("empty-source", f"{SESSION}/ses/fork", {}, response({
                "_tag": "InvalidRequestError", "message": "Cannot fork empty session: ses", "kind": "empty_session",
            }, 400)),
            ("missing-cutoff", fork_path, {"before": "msg_write_missing_fork"}, response({
                "_tag": "MessageNotFoundError", "sessionID": IMPORT_ID,
                "messageID": "msg_write_missing_fork", "message": "Message not found: msg_write_missing_fork",
            }, 404)),
        ):
            record(f"fork-{label}", post(port, path, request_body), expected)
        fork(port, "before-first", {"before": rows[0]["id"]},
             {"type": "before", "messageID": rows[0]["id"]}, [])
        fork(port, "before-assistant", {"before": rows[3]["id"]},
             {"type": "before", "messageID": rows[3]["id"]}, rows[:3])
        fork(port, "through-last", {"before": None},
             {"type": "through", "messageID": rows[-1]["id"]}, rows)
        messages("fork-keeps-source-history", port, IMPORT_ID, rows)
        for label, duplicate, session_id in (
            ("retry", payload, IMPORT_ID),
            ("retry-alternate-target", transfer(source, rows, destination), IMPORT_ID),
            ("existing-create-id", transfer({**source, "id": CREATE_ID}, []), CREATE_ID),
        ):
            record(f"import-conflict-{label}", post(port, IMPORT, duplicate), conflict(session_id))

        # These otherwise valid payloads fail before resolving the request's destination.
        rejected = {**source, "id": "ses_write_precedence"}
        orphan = {**rejected, "parentID": MISSING_ID}
        existing_orphan = {**orphan, "id": IMPORT_ID}
        stored_collision = [rows[0]]
        new_message = message("write_precedence_unique", "user", 17, text="Duplicated in the request")
        batch_collision = [new_message, new_message]
        relative = "relative write destination"
        for label, info, batch, target, expected in (
            ("existing-session-before-stored-collision", existing_orphan, stored_collision, relative,
             conflict(IMPORT_ID)),
            ("existing-session-before-batch-collision", existing_orphan, batch_collision, relative,
             conflict(IMPORT_ID)),
            ("stored-collision-before-missing-parent", orphan, stored_collision, None,
             conflict(rejected["id"], messages=True)),
            ("batch-collision-before-missing-parent", orphan, batch_collision, None,
             conflict(rejected["id"], messages=True)),
            ("stored-collision-before-invalid-target", rejected, stored_collision, relative,
             conflict(rejected["id"], messages=True)),
            ("batch-collision-before-invalid-target", rejected, batch_collision, relative,
             conflict(rejected["id"], messages=True)),
            ("missing-parent-before-invalid-target", orphan, [], relative, missing(MISSING_ID)),
            ("existing-session-in-undiscovered-project", source, [], unopened, conflict(IMPORT_ID)),
            ("stored-collision-in-undiscovered-project", rejected, stored_collision, unopened,
             conflict(rejected["id"], messages=True)),
            ("batch-collision-in-undiscovered-project", rejected, batch_collision, unopened,
             conflict(rejected["id"], messages=True)),
            ("missing-parent-in-undiscovered-project", orphan, [], unopened, missing(MISSING_ID)),
        ):
            record(f"import-precedence-{label}", post(port, IMPORT, transfer(info, batch, target)), expected)
        catalog("rejected-imports-do-not-register-project", port)
        record("precedence-rejections-left-no-session", request(port, f"{SESSION}/{rejected['id']}", BASIC),
               missing(rejected["id"]))

        # Bounds are inclusive for every schema DateTime, even when import replaces the value.
        boundary_time = {"created": 1, "updated": 2, "busy": 3, "idle": 4}
        for field in ("created", "updated", "busy", "idle", "viewed", "archived"):
            for bound, epoch in (("minimum", -MAX_DATE_MS), ("maximum", MAX_DATE_MS)):
                label = f"import-{field}-at-{bound}-date"
                at_bound = {**source, "id": f"ses_{field}_{bound}", "time": {**boundary_time, field: epoch}}
                write(label, port, IMPORT, transfer(at_bound, []), imported(at_bound, project, workspace))
                overflow = {**at_bound, "id": f"ses_{field}_past_{bound}", "time": {
                    **boundary_time, field: epoch + (1 if epoch > 0 else -1),
                }}
                unexpected(f"import-{field}-past-{bound}-date", post(port, IMPORT, transfer(overflow, [])))

        # Busy and viewed are projected only with idle. Their input dates are still decoded first.
        out_of_range = MAX_DATE_MS + 1
        invalid_dates = {"created": 1, "updated": 2}
        for field in ("busy", "viewed"):
            ignored = {**rejected, "time": {**invalid_dates, field: out_of_range}}
            unexpected(f"import-invalid-{field}-without-idle", post(port, IMPORT, transfer(ignored, [])))
        invalid_update = {**existing_orphan, "time": {**invalid_dates, "updated": out_of_range}}
        unexpected("import-invalid-updated-before-session-conflict",
                   post(port, IMPORT, transfer(invalid_update, batch_collision, relative)))

        invalid_created = {**rejected, "title": 1, "time": {**invalid_dates, "created": out_of_range}}
        unexpected("import-invalid-created-before-title", post(port, IMPORT, transfer(invalid_created, [])))
        record("import-invalid-cost-before-created",
               post(port, IMPORT, transfer({**invalid_created, "cost": "USD"}, [])),
               invalid("Expected Money.USD", "info", "cost"))
        invalid_message = {**rows[0], "text": 1, "time": {"created": out_of_range}}
        unexpected("import-invalid-message-date-before-text",
                   post(port, IMPORT, transfer(rejected, [invalid_message])))

        fractional_rows, clipped_rows = fractional_history(rows)
        fractional_info = {
            **source, "id": "ses_write_fractional", "cost": 0.125,
            "tokens": {**ZERO_TOKENS, "input": 0.375, "cache": {"read": 0.625, "write": 0.875}},
            "time": {"created": -0.5, "updated": 2.75, "busy": 2.2, "idle": 9.9, "viewed": -4.7, "archived": 0.1},
        }
        clipped_info = {**fractional_info, "time": {
            "created": 0, "updated": 2, "busy": 2, "idle": 9, "viewed": -4, "archived": 0,
        }}
        expected_fractional = imported(clipped_info, project, workspace)
        fractional_result = write("import-clips-date-times-and-preserves-fractional-usage", port, IMPORT,
                                  transfer(fractional_info, fractional_rows), expected_fractional)
        messages("import-clips-native-dates-and-preserves-opaque-tool-data", port, fractional_info["id"],
                 clipped_rows)

        assistant, _, _, unfinished, _ = fractional_rows
        bad_retry = {**assistant, "retry": {**assistant["retry"], "at": out_of_range}}
        bad_tool = deepcopy(assistant)
        bad_tool["content"][2]["time"]["ran"] = out_of_range
        bad_reasoning = deepcopy(assistant)
        bad_reasoning["content"][0]["time"]["completed"] = out_of_range
        bad_unfinished = {**unfinished, "time": {"created": out_of_range}}
        for label, info, batch in (
            ("retry-date-before-parent-lookup", orphan, [bad_retry]),
            ("tool-date-before-message-conflict", rejected, [*stored_collision, bad_tool]),
            ("reasoning-date-before-session-conflict", existing_orphan, [bad_reasoning]),
            ("unfinished-date-before-session-conflict", existing_orphan, [bad_unfinished]),
            ("unfinished-date-with-no-conflict", rejected, [bad_unfinished]),
        ):
            unexpected(f"import-invalid-{label}", post(port, IMPORT, transfer(info, batch)))
        record("invalid-dates-left-no-session", request(port, f"{SESSION}/{rejected['id']}", BASIC),
               missing(rejected["id"]))

        override_info = {**source, "id": "ses_write_override", "parentID": child_id}
        write("import-explicit-destination-wins-over-cross-project-parent", port, IMPORT,
              transfer(override_info, [], destination),
              imported(override_info, project, destination, subpath=destination.name))
        # The other project is used even when the source parent and source location both point to the alternate.
        other_child = {**source, "id": "ses_write_import_child", "parentID": CREATE_ID}
        write("import-default-destination-wins-over-cross-project-parent", port, IMPORT,
              transfer(other_child, []), imported(other_child, project, workspace))

        old_rows, current_rows = legacy_messages(rows)
        legacy_info = {**source, "id": "ses_write_legacy"}
        write("import-pre-v2-1-export", port, IMPORT, transfer(legacy_info, old_rows),
              imported(legacy_info, project, workspace))
        messages("import-legacy-aliases-upgraded", port, legacy_info["id"], current_rows)

        collision_info = {**source, "id": "ses_write_collision"}
        duplicate_info = {**source, "id": "ses_write_duplicate"}
        first = message("write_rollback_first", "user", 75, text="Reusable after collision")
        repeated = message("write_rollback_repeated", "user", 74, text="Reusable after duplicate batch")
        for label, info, batch, target in (
            ("existing-message", collision_info, [first, rows[0]], alternate),
            ("duplicate-in-batch", duplicate_info, [repeated, {**repeated, "text": "Repeated ID"}], None),
        ):
            session_id = info["id"]
            record(f"import-conflict-{label}", post(port, IMPORT, transfer(info, batch, target)),
                   conflict(session_id, messages=True))
            record(f"import-rollback-{label}-detail", request(port, f"{SESSION}/{session_id}", BASIC),
                   missing(session_id))
            record(f"import-rollback-{label}-history", request(port, f"{SESSION}/{session_id}/message", BASIC),
                   missing(session_id))
        messages("conflicts-did-not-alter-original-history", port, IMPORT_ID, rows)

        selection_info = {**source, "id": selection_id, "agent": "build", "model": MODEL,
                          "time": {"created": 10, "updated": 20, "idle": 20}}
        check(post(port, IMPORT, transfer(selection_info, []))["status"] == 200,
              "selection fixture", "unable to import starting state")
        no_content = {"status": 204, "media_type": None}
        for label, endpoint, selection_payload in (
            ("agent", "agent", {"agent": "plan"}),
            ("agent-retry", "agent", {"agent": "plan"}),
            ("model", "model", {"model": changed_model}),
            ("model-retry", "model", {"model": {**changed_model, "variant": "default"}}),
            ("view-fractional", "view", {"idle": 20.9}),
            ("view-stale", "view", {"idle": 19}),
        ):
            record(f"select-{label}", post(port, f"{selection_path}/{endpoint}", selection_payload), no_content)
        record("select-agent-missing-field", post(port, f"{selection_path}/agent", {}), invalid("Missing key", "agent"))
        read_selection("selection-after-mutations", port)

        secondary = state / "secondary daemon"
        secondary_env = isolated_environment(secondary)
        secondary_workspace, _, _, _, _, _, _ = prepare(secondary, secondary_env)
        git(secondary_workspace, secondary_env, "commit", "--quiet", "--amend", "--allow-empty",
            "-m", "V2 Session Write Secondary")
        secondary_project = git(secondary_workspace, secondary_env, "rev-parse", "HEAD")
        secondary_rows = [{**rows[0], "text": "Same message ID, isolated transcript"}]
        with server(daemon, secondary, secondary_workspace, secondary_env) as (second_port, second_pid, second_ready):
            ready("secondary startup", second_pid, second_ready)
            write("import-reuses-session-and-message-ids-on-another-daemon", second_port, IMPORT,
                  transfer(source, secondary_rows), imported(source, secondary_project, secondary_workspace))
            messages("isolated-secondary-history", second_port, IMPORT_ID, secondary_rows)
            messages("unchanged-primary-history", port, IMPORT_ID, rows)

    with server(daemon, state, workspace, env) as (port, restarted_pid, discovery):
        ready("restart", restarted_pid, discovery)
        check(restarted_pid != pid, "restart", "discovery reported the original PID")
        read_selection("restart-selection-restored", port)
        detail("restart-parent-detail", port, CREATE_ID, expected_parent, parent_result)
        detail("restart-child-detail", port, child_id, expected_child, child_result)
        detail("restart-empty-title-detail", port, "ses", empty_title, empty_result)
        omitted_row = payload_data(no_title)
        if isinstance(omitted_row, dict) and isinstance(omitted := omitted_row.get("id"), str):
            detail("restart-omitted-title-detail", port, omitted, created(project, workspace), no_title)
        detail("restart-import-detail", port, IMPORT_ID, primary_import, import_result)
        detail("restart-fractional-usage-and-clipped-dates", port, fractional_info["id"], expected_fractional,
               fractional_result)
        messages("restart-clipped-native-dates", port, fractional_info["id"], clipped_rows)
        messages("restart-import-history", port, IMPORT_ID, rows)
        for label, session_id, expected, forked_rows in forks:
            actual = request(port, f"{SESSION}/{session_id}", BASIC)
            if row := payload_data(actual):
                if row.get("id") == session_id:
                    row["id"] = GENERATED
                for key in ("created", "updated"):
                    if key in row["time"]:
                        row["time"][key] = CLOCK
            record(f"restart-fork-{label}-detail", actual, data(expected))
            fork_history(f"restart-fork-{label}-history", port, session_id, forked_rows)
            fork_notice(f"restart-fork-{label}-notice", port, session_id)
        messages("restart-upgraded-history", port, legacy_info["id"], current_rows)
        catalog("restart-catalog-excludes-rejected-target", port)
        record("restart-duplicate-import-remains-conflict", post(port, IMPORT, payload), conflict(IMPORT_ID))
        retry = post(port, SESSION, retry_create)
        record("restart-idempotent-create-remains-unchanged", {"unchanged": retry == parent_result},
               {"unchanged": True})
        for label, info, corrected in (
            ("collision", collision_info, first), ("duplicate-batch", duplicate_info, repeated),
        ):
            expected = imported(info, project, workspace)
            write(f"restart-retry-corrected-{label}", port, IMPORT, transfer(info, [corrected]), expected)
            messages(f"restart-retry-restores-{label}-history", port, info["id"], [corrected])

        for label, target, target_project in (
            ("empty-directory", "", project), ("existing-file", existing_file, file_project),
        ):
            info = {**source, "id": f"ses_write_{label.replace('-', '_')}"}
            expected = imported(info, target_project, target)
            result = write(f"import-target-{label}", port, IMPORT, transfer(info, [], target), expected)
            detail(f"import-target-{label}-detail", port, info["id"], expected, result)

    return observations, failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path, help="pinned OpenCode executable or platform archive")
    parser.add_argument("--candidate", type=Path, help="native V2 executable")
    parser.add_argument("--candidate-config", type=Path, help="candidate daemon settings JSON")
    parser.add_argument("--stock-control", action="store_true", help="run the pinned release on both sides")
    parser.add_argument("--output", required=True, type=Path, help="write observations and failures")
    args = parser.parse_args()
    if args.stock_control:
        if args.candidate or args.candidate_config:
            parser.error("--stock-control cannot be combined with a candidate")
    elif not args.candidate or not args.candidate_config:
        parser.error("--candidate and --candidate-config are required without --stock-control")

    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-session-write-") as tmp:
        root = Path(tmp).resolve()
        oracle = select_daemon(args.oracle, None, root)
        candidate = oracle if args.stock_control else select_daemon(args.candidate, args.candidate_config, root)
        for label, daemon in (("oracle", oracle), ("candidate", candidate)):
            records, problems = collect(daemon, root / label)
            results[label] = {**daemon.evidence(), "observations": records}
            failures.extend(f"{label} {problem}" for problem in problems)

    left, right = (results[label]["observations"] for label in ("oracle", "candidate"))
    if not failures:
        for label in sorted(set(left) | set(right)):
            if (problem := difference(left.get(label), right.get(label))) is not None:
                failures.append(f"{label}: {problem}")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 session writes passed {len(left)} paired probes. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
