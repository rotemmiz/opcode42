#!/usr/bin/env python3
"""Compare native V2 transcript history and restart with pinned OpenCode."""

import argparse
import base64
from contextlib import closing
from copy import deepcopy
import http.client
import json
from pathlib import Path
import re
import sqlite3
import sys
import tempfile
from urllib.parse import quote

sys.dont_write_bytecode = True
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, LOCATION, credential, prepare, query, request, server
from v2_daemon import select_daemon
from v2_session_reads_fixture import (
    AUTH_REQUIRED, BASIC, IMPORT, INVALID_CURSOR, TIMESTAMP, candidate_seed, decode_token, difference,
    invalid, missing, normalize_paths, response, session,
)


SESSION = "/api/session"
MESSAGE_TYPES = (
    "agent-switched", "model-switched", "location-switched", "user", "synthetic", "system",
    "skill", "shell", "assistant", "compaction", "idle",
)
INVALID_TYPE = "Expected " + " | ".join(json.dumps(kind) for kind in MESSAGE_TYPES)
ORDER_CONFLICT = response({"_tag": "InvalidCursorError", "message": "Cursor cannot be combined with order"}, 400)
BARE_NOT_FOUND = {"status": 404, "media_type": None}
MODEL = {"id": "fixture-model", "providerID": "fixture-provider", "variant": "fixture-variant"}


def encode_token(data):
    raw = json.dumps(data, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    return base64.urlsafe_b64encode(raw).decode("ascii").rstrip("=")


def message(suffix, kind, timestamp, **fields):
    return {"id": f"msg_transcript_{suffix}", "type": kind, "time": {"created": TIMESTAMP + timestamp}, **fields}


def history(workspace, project):
    attached = message(
        "z_user_<&☉\u2028\\u2029>", "user", 43, text="Inspect @fixture-agent and @fixture-skill.\nUnicode π — 測試",
        metadata={"fixture": {"pinned": True, "labels": ["first", "second"], "unset": None}},
        files=[
            {"data": "aGVsbG8=", "mime": "text/plain", "source": {"type": "inline"}, "name": "spec π.txt"},
            {
                "data": "eA==", "mime": "text/plain", "source": {
                    "type": "uri", "uri": (workspace / "notes.txt").as_uri(),
                },
                "description": "Fixture workspace file", "mention": {"start": 0, "end": 7, "text": "Inspect"},
            },
        ],
        agents=[{"name": "fixture-agent", "mention": {"start": 8, "end": 22, "text": "@fixture-agent"}}],
        skills=[{"id": "fixture-skill", "name": "fixture-skill", "text": "Fixture skill instructions."}],
    )
    assistant = message(
        "c_assistant", "assistant", 14, agent="fixture-agent", model=MODEL,
        content=[
            {"type": "reasoning", "text": "Compare the stored rows.", "native": {"fixture": {"kind": "reasoning"}},
             "time": {"created": TIMESTAMP + 15, "completed": TIMESTAMP + 17}},
            {"type": "text", "text": "Stored response\nwith Unicode ✓", "native": {"fixture": {"sequence": [1, 2]}}},
            {
                "type": "tool", "id": "fixture-call", "name": "fixture_lookup", "executed": True,
                "time": {"created": TIMESTAMP + 17, "ran": TIMESTAMP + 18, "completed": TIMESTAMP + 20},
                "state": {
                    "status": "completed", "input": {"values": ["example", 2, False], "enabled": True},
                    "content": [
                        {"type": "text", "text": "Stored tool output"},
                        {"type": "file", "uri": "data:text/plain;base64,eA==", "mime": "text/plain", "name": "result.txt"},
                    ],
                    "metadata": {"exit": 0, "result": {"nested": ["kept"]}},
                },
                "native": {"fixture": {"tool": "retained"}},
            },
        ],
        finish="stop", rawFinish="fixture-complete", native={"fixture": {"wire": True}}, cost=0.0125,
        tokens={"input": 4, "output": 5, "reasoning": 6, "cache": {"read": 7, "write": 8}},
    )
    assistant["time"].update({
        "firstToken": TIMESTAMP + 15, "streamed": TIMESTAMP + 20, "completed": TIMESTAMP + 21,
    })
    final_assistant = message(
        "q_assistant", "assistant", 33, agent="fixture-agent", model=MODEL,
        content=[{"type": "text", "text": "A second assistant turn."}],
    )
    final_assistant["time"]["completed"] = TIMESTAMP + 34
    # Import order differs from both the timestamp order and the ID order.
    return [
        attached,
        message("m_agent", "agent-switched", 16, agent="fixture-agent", previous="previous-agent"),
        message("r_system", "system", 32, text="Fixture instructions.", description="Stored system note"),
        assistant,
        message("a_model", "model-switched", 92, model=MODEL, previous={"id": "old", "providerID": "fixture"}),
        message("k_user", "user", 14, text="Second user prompt", files=[]),
        message("j_location", "location-switched", 57, location={"directory": str(workspace)}, projectID=project,
                previous={"location": {"directory": str(workspace.parent)}, "projectID": project}),
        message("p_synthetic", "synthetic", 2, text="Fixture queued note.", description="Imported synthetic turn"),
        message("b_skill", "skill", 16, skill="fixture-skill", name="fixture-skill", text="Fixture skill text."),
        message("d_shell", "shell", 39, shellID="sh_fixture", command="echo fixture", status="exited", exit=0,
                output={"output": "fixture\n", "cursor": 8, "size": 8, "truncated": False}),
        message("e_compaction", "compaction", 71, status="completed", reason="manual", summary="Stored summary."),
        message("u_user", "user", 11, text="Third user prompt"),
        final_assistant,
        message("h_idle", "idle", 4, outcome="succeeded"),
    ]


def import_transcripts(port, groups):
    with closing(http.client.HTTPConnection(HOST, port, timeout=5)) as conn:
        for row, messages in groups:
            payload = {"info": row, "messages": messages, "location": row["location"]}
            conn.request("POST", IMPORT, json.dumps(payload), {
                "Authorization": BASIC, "Accept": "application/json", "Content-Type": "application/json",
            })
            reply = conn.getresponse()
            raw = reply.read()
            if reply.status != 200 or json.loads(raw).get("data", {}).get("id") != row["id"]:
                raise ValueError(f"import of {row['id']} returned status {reply.status}: {raw!r}")


def seed(daemon, state, port, groups):
    if daemon.source == "pinned-release":
        import_transcripts(port, groups)
    else:
        database = state / "data" / "opcode42" / "opcode42.db"
        candidate_seed(database, [row for row, _ in groups])
        # Go has no fixture import dependency. Seed its persisted native rows in ledger order.
        with closing(sqlite3.connect(database.as_uri() + "?mode=rw", uri=True)) as db, db:
            db.execute("PRAGMA foreign_keys = ON")
            db.executemany(
                "INSERT INTO session_transcript (id, session_id, type, native) VALUES (?, ?, ?, ?)",
                [(entry["id"], row["id"], entry["type"], json.dumps(entry, ensure_ascii=False))
                 for row, messages in groups for entry in messages],
            )


def page_body(rows, order):
    cursors = {"previous": None, "next": None}
    if rows:
        for direction, row in (("previous", rows[0]), ("next", rows[-1])):
            cursors[direction] = encode_token({"id": row["id"], "order": order, "direction": direction})
    return {"data": rows, "cursor": cursors}


def retained_context_fixture(rows):
    retained = deepcopy(rows)
    for row in retained:
        row["id"] = row["id"].replace("msg_transcript_", "msg_context_", 1)
    boundary = next(i for i, row in enumerate(retained) if row["type"] == "compaction")
    checkpoint = retained[boundary]
    checkpoint["metadata"] = {"keepID": retained[0]["id"], "recent": "stale copy", "fixture": True}
    shell = next(row for row in retained if row["type"] == "shell")
    prefix = "λ" * 1249 + "💡"
    output = prefix + "This text exceeds the retained shell output limit."
    size = len(output.encode())
    shell["output"] = {"output": output, "cursor": size, "size": size, "truncated": False}
    failed = message("context_failed", "compaction", 99, status="failed", reason="manual",
                     error={"type": "unknown", "message": "Fixture summary unavailable."})
    retired = message("context_retired_instruction", "system", 98, text="Old instruction", description="Old instruction notice",
                      metadata={"notice": "instructions"})
    note = message("context_system_note", "system", 93, text="Stored system note", description="Ordinary system message")
    retained.extend([retired, note, failed])
    recent = "\n\n".join([
        "[Skill activated: fixture-skill]\nFixture skill instructions.\n"
        f"[User]: {retained[0]['text']}\n[Attached text/plain: spec π.txt]\n"
        f"[Attached text/plain: {retained[0]['files'][1]['source']['uri']}]",
        '[Assistant]: Stored response\nwith Unicode ✓\n[Assistant tool call]: fixture_lookup({"values":["example",2,false],"enabled":true})'
        "\n[Tool result]: Stored tool output\n[Attached text/plain: result.txt]",
        "[User]: Second user prompt",
        "[User]: The working directory has been changed to " + next(
            row["location"]["directory"] for row in retained if row["type"] == "location-switched"
        ) + ".",
        "[Synthetic context]: Fixture queued note.",
        "[Skill activated: fixture-skill]\nFixture skill text.",
        f"[Shell]: echo fixture\n{prefix}\n[truncated]",
    ])
    active_checkpoint = {**checkpoint, "metadata": {**checkpoint["metadata"], "recent": recent}}
    active = [active_checkpoint, *(row for row in retained[boundary + 1:] if row != retired)]
    return retained, active


def collect(daemon, state):
    env = isolated_environment(state)
    workspace, _, _, _, _, _, project = prepare(state, env)
    main = session("transcript_main", "Native transcript", project, workspace, 1)
    foreign = session("transcript_foreign", "Foreign transcript", project, workspace, 2)
    empty = session("transcript_empty", "Empty transcript", project, workspace, 3)
    bulk = session("transcript_bulk", "Transcript page limits", project, workspace, 4)
    retained = session("context_retained", "Retained compaction context", project, workspace, 5)
    native = session("context_native", "Provider context checkpoint", project, workspace, 6)
    corrupt = session("context_corrupt", "Unreadable context message", project, workspace, 7)
    rows = history(workspace, project)
    newest = rows[::-1]
    foreign_rows = [message(f"foreign_{i}", "user", 7 - i, text=f"Foreign entry {i}") for i in range(3)]
    foreign_rows[0]["id"] = "msg_transcript_foreign_%2F/100%"
    bulk_rows = [message(f"bulk_{i:03}", "user", i % 2, text=f"Bulk entry {i}") for i in range(205)]
    newest_bulk = bulk_rows[::-1]
    retained_rows, retained_context = retained_context_fixture(rows)
    native_checkpoint = message("context_native_checkpoint", "compaction", 10, status="completed", reason="manual",
                                summary="", model=MODEL, native={"messages": []},
                                metadata={"keepID": retained_rows[0]["id"], "recent": "Imported text"})
    native_tail = message("context_native_tail", "user", 11, text="Continue after provider checkpoint")
    native_rows = [message("context_native_old", "user", 9, text="Old provider context"), native_checkpoint, native_tail]
    corrupt_row = message("context_bad_record", "user", 15, text="Will be corrupted in the fixture database")
    groups = [(main, rows), (foreign, foreign_rows), (empty, []), (bulk, bulk_rows)]

    def path_for(session_id):
        return f"{SESSION}/{session_id}/message"

    main_path, foreign_path, empty_path, bulk_path = [path_for(row["id"]) for row, _ in groups]
    missing_path = path_for("ses_missing")
    bad_path = path_for("invalid")
    observations = {}
    failures = []

    def record(label, expected, pairs=(), *, path=main_path, auth=BASIC, method="GET"):
        result = request(port, query(path, pairs) if pairs else path, auth, method=method)
        observations[label] = normalize_paths(result, state)
        if label == "context-decode-failure" and re.fullmatch(r"err_[0-9a-f]{8}", result.get("body", {}).get("ref", "")):
            observations[label]["body"]["ref"] = "<error-ref>"
        if (problem := difference(observations[label], normalize_paths(expected, state))) is not None:
            failures.append(f"{label}: {problem}")
        return result

    def page(label, expected_rows, pairs=(), *, order="desc", path=main_path):
        result = record(label, response(page_body(expected_rows, order)), pairs, path=path)
        body = result.get("body")
        tokens = body.get("cursor") if isinstance(body, dict) else None
        if not isinstance(tokens, dict):
            return {}
        try:
            # Keep the actual tokens and their decoded contract alongside the full typed payload.
            observations[label]["decoded_cursor"] = {direction: decode_token(token) for direction, token in tokens.items()}
        except ValueError as error:
            failures.append(f"{label}: {error}")
        return tokens

    def turn(label, cursors, direction, expected_rows, pairs=(), **kwargs):
        token = cursors.get(direction)
        if not isinstance(token, str):
            failures.append(f"{label}: missing {direction} source cursor")
            return {}
        return page(label, expected_rows, [("cursor", token), *pairs], **kwargs)

    def message_path(base, message_id):
        return f"{base}/{quote(message_id, safe='')}"

    def missing_message(session_id, message_id):
        return response({"_tag": "MessageNotFoundError", "sessionID": session_id, "messageID": message_id,
                         "message": "Message not found: " + message_id}, 404)

    def readiness(label, actual, pid):
        if actual["status"] != 200 or not isinstance(actual.get("body"), dict) or actual["body"].get("pid") != pid:
            raise ValueError(f"{label}: discovery did not confirm the launched daemon: {actual!r}")

    def context_path(session_id):
        return f"{SESSION}/{session_id}/context"

    def context_probes(prefix=""):
        for label, row, expected in (
            ("without-checkpoint", foreign, foreign_rows), ("empty", empty, []), ("unpaginated", bulk, bulk_rows),
            ("summary-with-retained-history", retained, retained_context), ("provider-checkpoint", native, native_rows[1:]),
        ):
            record(prefix + "context-" + label, response({"data": expected}), path=context_path(row["id"]))

    with server(daemon, state, workspace, env) as (port, first_pid, ready):
        readiness("startup", ready, first_pid)
        location = request(port, LOCATION, BASIC)
        if location["status"] != 200 or location.get("body", {}).get("project", {}).get("id") != project:
            raise ValueError(f"fixture location did not resolve its project: {location!r}")
        seed(daemon, state, port, groups)
        import_transcripts(port, [(retained, retained_rows), (native, native_rows), (corrupt, [corrupt_row])])
        context_probes()
        record("context-unused-query-ignored", response({"data": retained_context}), [("limit", 1), ("order", "desc")],
               path=context_path(retained["id"]))
        record("context-global-window", response({"data": rows[10:]}), path=context_path(main["id"]))
        record("context-original-checkpoint", response({"data": next(
            row for row in retained_rows if row["type"] == "compaction" and row["status"] == "completed"
        )}), path=message_path(path_for(retained["id"]), retained_context[0]["id"]))
        record("context-auth", AUTH_REQUIRED, path=context_path(main["id"]), auth=None)
        record("context-missing-session", missing("ses_missing"), path=context_path("ses_missing"))
        record("context-invalid-session", invalid("sessionID", 'Expected a string starting with "ses"', "Params"),
               path=context_path("invalid"))
        if daemon.source == "pinned-release":
            database, table, column = state / "data" / "opencode" / "opencode.db", "session_message", "data"
        else:
            database, table, column = state / "data" / "opcode42" / "opcode42.db", "session_transcript", "native"
        with closing(sqlite3.connect(database.as_uri() + "?mode=rw", uri=True)) as db, db:
            updated = db.execute(f"UPDATE {table} SET {column} = json_set({column}, '$.text', 42) WHERE id = ?", (corrupt_row["id"],))
            if updated.rowcount != 1:
                raise ValueError("could not seed one undecodable message for the context check")
        record("context-decode-failure", response({"_tag": "UnknownError", "ref": "<error-ref>",
                                                  "message": "Unexpected server error. Check server logs for details."}, 500),
               path=context_path(corrupt["id"]))
        record("auth-missing", AUTH_REQUIRED, auth=None)
        record("auth-bad-password", AUTH_REQUIRED, auth=f"Basic {credential(password='wrong')}")
        record("auth-before-path-and-query", AUTH_REQUIRED, [("limit", 0)], path=bad_path, auth=None)
        record("head", {"status": 200, "media_type": "application/json"}, method="HEAD")
        record("post-unregistered", BARE_NOT_FOUND, method="POST")
        page("default-descending", newest)
        page("ascending", rows, [("order", "asc")], order="asc")
        page("trailing-slash", newest, path=main_path + "/")
        page("trailing-double-slash", newest, path=main_path + "//")
        page("empty-ledger", [], path=empty_path)
        page("unknown-query-ignored", newest, [("extra", "value")])
        page("empty-cursor-with-order", rows, [("cursor", ""), ("order", "asc")], order="asc")

        for index, row in enumerate(rows):
            record(f"point-record-{index}-{row['type']}", response({"data": row}), path=message_path(main_path, row["id"]))
        foreign_id = foreign_rows[0]["id"]
        record("point-message-literal-percent-and-slash", response({"data": foreign_rows[0]}),
               path=message_path(foreign_path, foreign_id))
        record("point-message-outside-session", missing_message(main["id"], foreign_id),
               path=message_path(main_path, foreign_id))
        record("point-message-missing", missing_message(main["id"], "msg_missing"), path=main_path + "/msg_missing")
        record("point-message-missing-session", missing("ses_missing"), path=missing_path + "/msg_missing")
        record("point-message-invalid-id", invalid("messageID", 'Expected a string starting with "msg_"', "Params"),
               path=main_path + "/msg")
        record("point-message-auth-before-id", AUTH_REQUIRED, path=main_path + "/bad", auth=None)

        first = page("descending-first", newest[:3], [("order", "desc"), ("limit", 3)])
        middle = turn("descending-next", first, "next", newest[3:7], [("limit", 4)])
        turn("descending-previous", middle, "previous", newest[:3], [("limit", 3)])
        turn("descending-before-first", first, "previous", [])
        tail = turn("descending-remaining", middle, "next", newest[7:])
        turn("descending-after-last", tail, "next", [])

        asc = page("ascending-first", rows[:3], [("order", "asc"), ("limit", 3)], order="asc")
        asc_second = turn("ascending-next", asc, "next", rows[3:7], [("limit", 4)], order="asc")
        turn("ascending-previous", asc_second, "previous", rows[1:3], [("limit", 2)], order="asc")
        turn("ascending-before-first", asc, "previous", [], order="asc")
        asc_tail = turn("ascending-remaining", asc_second, "next", rows[7:], order="asc")
        turn("ascending-after-last", asc_tail, "next", [], order="asc")

        for kind in MESSAGE_TYPES:
            page(f"filter-{kind}", [row for row in newest if row["type"] == kind], [("type", kind)])
        page("valid-filter-empty-result", [], [("type", "assistant")], path=foreign_path)
        users = [row for row in rows if row["type"] == "user"]
        user_page = page("ascending-filtered-first", users[:1], [("type", "user"), ("order", "asc"), ("limit", 1)],
                         order="asc")
        turn("filter-before-page-limit", user_page, "next", users[1:2], [("type", "user"), ("limit", 1)], order="asc")
        turn("filter-is-outside-cursor", user_page, "next", rows[1:3], [("limit", 2)], order="asc")
        # The anchor resolves against the session ledger before applying the page's type filter.
        assistants = [row for row in rows if row["type"] == "assistant"]
        turn("changed-type-excludes-anchor", user_page, "next", assistants, [("type", "assistant")], order="asc")
        turn("unfiltered-anchor-excluded-by-request-type", middle, "previous", users[-1:], [("type", "user")])
        page("foreign-ledger-populated", foreign_rows[::-1], path=foreign_path)
        turn("anchor-from-another-session", user_page, "next", [], path=foreign_path, order="asc")

        page("bulk-default-limit-50", newest_bulk[:50], path=bulk_path)
        bulk_first = page("bulk-maximum-limit-200", newest_bulk[:200], [("limit", 200)], path=bulk_path)
        turn("bulk-remaining-after-maximum", bulk_first, "next", newest_bulk[200:], path=bulk_path)
        bulk_asc = page("bulk-ascending-minimum-limit-1", bulk_rows[:1], [("order", "asc"), ("limit", 1)],
                        path=bulk_path, order="asc")
        turn("bulk-cursor-default-limit-50", bulk_asc, "next", bulk_rows[1:51], path=bulk_path, order="asc")
        for label, value in (("exponent", "1e0"), ("hexadecimal", "0x1")):
            page(f"limit-{label}", newest[:1], [("limit", value)])

        for label, pairs, expected in (
            ("limit-zero", [("limit", 0)], invalid("limit", "Expected a value greater than or equal to 1")),
            ("limit-negative", [("limit", -1)], invalid("limit", "Expected a value greater than or equal to 1")),
            ("limit-empty", [("limit", "")], invalid("limit", "Expected a value greater than or equal to 1")),
            ("limit-over-maximum", [("limit", 201)], invalid("limit", "Expected a value less than or equal to 200")),
            ("limit-fractional", [("limit", "1.5")], invalid("limit", "Expected an integer")),
            ("limit-nonnumeric", [("limit", "NaN")], invalid("limit", "Expected an integer")),
            ("limit-unsafe-integer", [("limit", "9007199254740992")], invalid("limit", "Expected an integer")),
            ("limit-duplicate", [("limit", 1), ("limit", 2)], invalid("limit", "Expected string")),
            ("order-uppercase", [("order", "ASC")], invalid("order", 'Expected "asc" | "desc"')),
            ("order-empty", [("order", "")], invalid("order", 'Expected "asc" | "desc"')),
            ("order-duplicate", [("order", "asc"), ("order", "desc")], invalid("order", 'Expected "asc" | "desc"')),
            ("type-unknown", [("type", "wrong")], invalid("type", INVALID_TYPE)),
            ("type-empty", [("type", "")], invalid("type", INVALID_TYPE)),
            ("type-duplicate", [("type", "user"), ("type", "assistant")], invalid("type", INVALID_TYPE)),
            ("cursor-duplicate", [("cursor", ""), ("cursor", "")], invalid("cursor", "Expected string")),
            ("order-and-malformed-cursor", [("order", "asc"), ("cursor", "bad")], ORDER_CONFLICT),
            ("query-validated-before-cursor", [("order", "wrong"), ("cursor", "bad")],
             invalid("order", 'Expected "asc" | "desc"')),
            ("limit-validated-first", [("type", "wrong"), ("order", "wrong"), ("limit", 0)],
             invalid("limit", "Expected a value greater than or equal to 1")),
        ):
            record(label, expected, pairs)

        anchor = {"id": rows[0]["id"], "order": "asc", "direction": "next"}
        token = user_page.get("next", encode_token(anchor))
        record("cursor-with-same-explicit-order", ORDER_CONFLICT, [("cursor", token), ("order", "asc")])
        record("cursor-with-opposite-explicit-order", ORDER_CONFLICT, [("cursor", token), ("order", "desc")])
        record("cursor-malformed", INVALID_CURSOR, [("cursor", "garbage")])
        for label, payload in (
            ("empty-object", {}),
            ("null", None),
            ("array", [anchor]),
            ("invalid-id-prefix", {**anchor, "id": "msg"}),
            ("invalid-order", {**anchor, "order": "ASC"}),
            ("invalid-direction", {**anchor, "direction": "backward"}),
            ("missing-order", {"id": anchor["id"], "direction": "next"}),
            ("uppercase-fields", {key.upper(): value for key, value in anchor.items()}),
        ):
            record(f"cursor-{label}", INVALID_CURSOR, [("cursor", encode_token(payload))])
        page("cursor-extra-key-ignored", rows[1:], [("cursor", encode_token({**anchor, "type": "assistant"}))],
             order="asc")
        page("cursor-permissive-base64", rows[1:], [("cursor", f" !{token}===% ")], order="asc")
        page("cursor-unknown-anchor", [], [("cursor", encode_token({**anchor, "id": "msg_missing"}))])
        page("cursor-unknown-anchor-prefix-only", [], [("cursor", encode_token({**anchor, "id": "msg_"}))])
        record("missing-session", missing("ses_missing"), path=missing_path)
        record("missing-session-with-valid-cursor", missing("ses_missing"), [("cursor", token)], path=missing_path)
        record("missing-session-with-malformed-cursor", INVALID_CURSOR, [("cursor", "bad")], path=missing_path)
        record("missing-session-with-invalid-query", invalid("limit", "Expected a value greater than or equal to 1"),
               [("limit", 0)], path=missing_path)
        bad_id = invalid("sessionID", 'Expected a string starting with "ses"', "Params")
        record("invalid-session-id", bad_id, path=bad_path)
        record("path-validated-before-query-or-cursor", bad_id, [("limit", 0), ("cursor", "bad")], path=bad_path)
        record("valid-session-prefix-only", missing("ses"), path=path_for("ses"))
        record("escaped-session-id", missing("ses/"), path=path_for("ses%2F"))
        record("bad-path-utf8", BARE_NOT_FOUND, path=path_for("ses%FF"))

    with server(daemon, state, workspace, env) as (port, pid, ready):
        readiness("restart", ready, pid)
        context_probes("restart-")
        if pid == first_pid:
            failures.append("restart: discovery reported the same PID")
        record("restart-point-message-restored", response({"data": rows[0]}), path=message_path(main_path, rows[0]["id"]))
        page("restart-native-history-restored", newest)
        page("restart-foreign-history-restored", foreign_rows[::-1], path=foreign_path)
        page("restart-empty-session-restored", [], path=empty_path)
        turn("restart-descending-cursor-next", middle, "next", newest[7:])
        turn("restart-descending-cursor-previous", middle, "previous", newest[:3], [("limit", 3)])
        turn("restart-ascending-cursor-next", asc, "next", rows[3:7], [("limit", 4)], order="asc")
        turn("restart-ascending-filtered-cursor", user_page, "next", users[1:], [("type", "user")], order="asc")
        turn("restart-bulk-cursor-default-limit", bulk_asc, "next", bulk_rows[1:51], path=bulk_path, order="asc")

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

    results = {}
    failures = []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-transcript-history-") as tmp:
        root = Path(tmp).resolve()
        oracle = select_daemon(args.oracle, None, root)
        candidate = oracle if args.stock_control else select_daemon(args.candidate, args.candidate_config, root)
        for label, daemon in (("oracle", oracle), ("candidate", candidate)):
            records, problems = collect(daemon, root / label)
            results[label] = {**daemon.evidence(), "observations": records}
            failures.extend(f"{label} {problem}" for problem in problems)

    if not failures:
        left = results["oracle"]["observations"]
        right = results["candidate"]["observations"]
        for label in sorted(set(left) | set(right)):
            if (problem := difference(left.get(label), right.get(label))) is not None:
                failures.append(f"{label}: {problem}")

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 transcript history passed {len(left)} paired probes. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
