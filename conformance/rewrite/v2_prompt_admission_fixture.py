#!/usr/bin/env python3
"""Compare V2 prompt admission, persistent inbox mutations, and optional execution."""

import argparse
from concurrent.futures import ThreadPoolExecutor, TimeoutError
import hashlib
import http.client
import hashlib
import json
from pathlib import Path
import secrets
import sys
import tempfile
from threading import Event

sys.dont_write_bytecode = True
from capture import probe, sha256
from capture_event_filters import read_event
from capture_v2_crash_restart import closed_stream, event_stream, require
from restart_process_fixture import available_port, crash_server, restart_environment, restart_server
from restart_provider_fixture import restart_model
from v2_bootstrap_fixture import git, initialize_repository
from v2_daemon import select_daemon
from v2_mcp_fixture import scoped
from v2_skill_mcp_fixture import skill_fixture, until
from v2_skill_prompt_fixture import skill_prompt_text


API = "/api/session"
SESSION = "ses_inbox_fixture"
OTHER = "ses_inbox_fixture_other"
MISSING = "ses_inbox_fixture_missing"
IMPORTED = "ses_inbox_fixture_imported"
SYNTHETIC = "ses_inbox_fixture_synthetic"
SKILL_SESSION = "ses_standalone_skill"
SKILL_ID = "prompt-fixture"
SKILL_TEXT = "\n# Local skill\n"
SKILL_ACTIVATED = "session.skill.activated"
ENQUEUED = "session.inbox.enqueued"
CHANGED = "session.inbox.delivery.changed"
CANCELLED = "session.inbox.cancelled"
DELIVERED = "session.inbox.delivered"
STARTED = "session.execution.started"
SUCCEEDED = "session.execution.succeeded"
INBOX_EVENTS = {ENQUEUED, CHANGED, CANCELLED, DELIVERED, STARTED, SUCCEEDED}
UNSUPPORTED_URI = "https://example.invalid/attachment"
HELD_TEXT = "Hold this turn while the client waits"


def path(session, leaf):
    return f"{API}/{session}/{leaf}"


def invalid(message, field, *, kind="Payload"):
    return {"_tag": "InvalidRequestError", "message": message + "\n  at " + field, "kind": kind}


def conflict(message, resource):
    return {"_tag": "ConflictError", "message": f"{message}: {resource}", "resource": resource}


def missing(session):
    return {"_tag": "SessionNotFoundError", "sessionID": session, "message": f"Session not found: {session}"}


def event(kind, session, inbox=None, **fields):
    data = {"sessionID": session, **fields}
    if inbox is not None:
        data["inboxID"] = inbox
    return kind, data


def enqueued(receipt):
    item = {key: receipt[key] for key in ("type", "payload", "delivery")}
    return event(ENQUEUED, receipt["sessionID"], receipt["id"], item=item)


def events_through(response, marker, observed, seen_ids, sequences):
    selected = []
    for _ in range(256):
        row = read_event(response)
        observed.append(row)
        require(isinstance(row["id"], str) and row["id"] and row["id"] not in seen_ids,
                f"SSE reused an event ID: {row}")
        seen_ids.add(row["id"])
        if row["type"] in INBOX_EVENTS:
            session = row["data"]["sessionID"]
            seq = row["durable"]["seq"]
            require(row["durable"] == {"aggregateID": session, "seq": seq, "version": 1}
                    and type(seq) is int and seq > sequences.get(session, -1),
                    f"Invalid durable session event: {row}")
            require(type(row["created"]) is int, f"Invalid event timestamp: {row}")
            sequences[session] = seq
            selected.append((row["type"], row["data"]))
        if (row["type"], row["data"]) == marker:
            return selected
    raise RuntimeError(f"Did not receive SSE marker {marker!r}")


def exercise(daemon, state, report, wake):
    workspace = state / "Prompt admission workspace λ"
    port = available_port()
    password = secrets.token_urlsafe(24)
    records = report["http"] = {}
    seen_ids, sequences = set(), {}

    def request(label, method, route, body=None, *, status=200, expected=None, user="opencode", wrong=False):
        result = probe(port, method, route, user, body, password="wrong" if wrong else password)
        records[label] = {"method": method, "path": route, "request": body, **result}
        require(result["status"] == status, f"{label}: expected HTTP {status}, got {result}")
        require(result["media_type"] == (None if status == 204 else "application/json"),
                f"{label}: unexpected media type {result}")
        if expected is not None:
            require(result["body"] == expected, f"{label}: expected {expected}, got {result['body']}")
        if status == 401:
            require(result.get("www_authenticate") == 'Basic realm="Secure Area"',
                    f"{label}: invalid authentication challenge")
        return result.get("body")

    def prompt(label, session, payload, *, delivery="steer", stored=None, kind="user"):
        leaf = "synthetic" if kind == "synthetic" else "prompt"
        body = request(label, "POST", path(session, leaf), {"resume": False, **payload})
        row = body["data"]
        created = row["time"]["created"]
        require(type(created) is int and created > 0, f"{label}: invalid receipt timestamp {created}")
        item_id = payload.get("id")
        if item_id is None:
            item_id = row["id"]
            require(isinstance(item_id, str) and item_id.startswith("msg_") and len(item_id) > 4,
                    f"{label}: invalid generated ID {item_id!r}")
        expected_payload = {"text": payload["text"]} if stored is None else stored
        require(body == {"data": {"id": item_id, "sessionID": session, "time": {"created": created},
                                  "type": kind, "payload": expected_payload, "delivery": delivery}},
                f"{label}: unexpected prompt receipt {body}")
        return row

    def inbox(label, session, rows):
        request(label, "GET", path(session, "inbox"), expected={"data": rows})

    def patch(label, session, item_id, delivery, status=204):
        expected = conflict(f"Pending input cannot change to {delivery}", item_id) if status == 409 else None
        request(label, "PATCH", path(session, f"inbox/{item_id}"), {"delivery": delivery},
                status=status, expected=expected)

    def cancel(label, session, item_id):
        request(label, "DELETE", path(session, f"inbox/{item_id}"), status=204)

    def retry(label, row, *, delivery="queue"):
        return prompt(label, row["sessionID"], {"id": row["id"], "text": "Changed retry text", "delivery": "queue",
                                                "metadata": {"new": True}, "files": [{"uri": UNSUPPORTED_URI}]},
                      delivery=delivery, stored=row["payload"])

    def prompt_conflict(label, session, item_id):
        request(label, "POST", path(session, "prompt"), {"id": item_id, "text": "Collision", "resume": False},
                status=409, expected=conflict("Prompt message ID conflicts with an existing durable record", item_id))

    def dormant(label, model):
        request(label + "-history", "GET", path(SESSION, "message?order=asc"),
                expected={"data": [], "cursor": {"previous": None, "next": None}})
        request(label + "-active", "GET", API + "/active", expected={"data": {}})
        require(model.calls() == [], f"{label}: admission started a provider call")

    def check_events(response, ready, label, expected, marker=None):
        observed = report.setdefault(label, [])
        if ready is not None:
            require(ready["id"] not in seen_ids, "Restart reused a connected event ID")
            seen_ids.add(ready["id"])
            observed.append(ready)
        selected = events_through(response, expected[-1] if marker is None else marker, observed, seen_ids, sequences)
        require(selected == expected, f"{label}: expected events {expected!r}, got {selected!r}")

    with restart_model(state / "model", state / "provider.log", HELD_TEXT) as model:
        env = restart_environment(state / "home", workspace, daemon.settings, model.config, password)
        behavior, trace, config, settings = skill_fixture(workspace)
        servers = settings["mcp"]["servers"]
        servers["disabled"] = {**servers["team"], "disabled": True}
        settings["policies"] = [
            {"action": "skill.use", "resource": skill, "effect": "deny"}
            for skill in ("blocked-skill", "team:billing.blocked")
        ]
        config.write_text(json.dumps(settings))
        local_skill = workspace / ".opencode/skills/prompt-fixture"
        local_skill.mkdir(parents=True)
        (local_skill / "SKILL.md").write_text("---\nname: Fixture Display\n---\n\n# Local skill\n")
        (local_skill / "notes.txt").write_text("Prompt fixture notes")
        (local_skill / "node_modules").mkdir()
        (local_skill / "node_modules/ignored.txt").write_text("Ignored dependency")
        (local_skill.parent / "blocked-skill").mkdir()
        (local_skill.parent / "blocked-skill/SKILL.md").write_text("# A skill blocked by policy\n")

        def start(log):
            return restart_server(daemon.binary, daemon.settings, port, workspace, env, password, state / log)

        with start("before.log") as first, event_stream(port, password) as (events, first_ready):
            for session in (SESSION, OTHER):
                created = request(f"create-{session}", "POST", API, {
                    "id": session, "title": "Prompt admission fixture", "location": {"directory": str(workspace)},
                })
                require(created["data"]["id"] == session, "Session creation changed the requested ID")
            request("wait-missing-session", "POST", wait_path(MISSING), status=404, expected=missing(MISSING))
            request("wait-invalid-session-id", "POST", wait_path("invalid"), status=400,
                    expected=invalid('Expected a string starting with "ses"', '["sessionID"]', kind="Params"))
            request("wait-idle", "POST", wait_path(SESSION), status=204)
            for method, leaf, body in (
                ("POST", "prompt", {"text": "Fixture", "resume": False}), ("GET", "inbox", None),
                ("PATCH", "inbox/msg_absent", {"delivery": "queue"}), ("DELETE", "inbox/msg_absent", None),
            ):
                auth = {"_tag": "UnauthorizedError", "message": "Authentication required"}
                request(f"anonymous-{method}", method, path(SESSION, leaf), body, status=401, expected=auth, user=None)
                request(f"wrong-password-{method}", method, path(SESSION, leaf), body, status=401, expected=auth, wrong=True)
                request(f"missing-session-{method}", method, path(MISSING, leaf), body,
                        status=404, expected=missing(MISSING))
            request("invalid-session-id", "GET", path("invalid", "inbox"), status=400,
                    expected=invalid('Expected a string starting with "ses"', '["sessionID"]', kind="Params"))
            for method, body in (("PATCH", {"delivery": "queue"}), ("DELETE", None)):
                request(f"invalid-inbox-id-{method}", method, path(SESSION, "inbox/invalid"), body, status=400,
                        expected=invalid('Expected a string starting with "msg_"', '["inboxID"]', kind="Params"))
            for label, fields, message, field in (
                ("missing-text", {}, "Missing key", '["text"]'),
                ("numeric-text", {"text": 1}, "Expected string", '["text"]'),
                ("invalid-id", {"text": "x", "id": "invalid"}, 'Expected a string starting with "msg_"', '["id"]'),
                ("invalid-resume", {"text": "x", "resume": 0}, "Expected boolean | null", '["resume"]'),
                ("invalid-delivery", {"text": "x", "delivery": "bad"}, "Expected Session.Inbox.Delivery", '["delivery"]'),
                ("invalid-file", {"text": "x", "files": [{}]}, "Missing key", '["files"][0]["uri"]'),
                ("invalid-agent", {"text": "x", "agents": [{}]}, "Missing key", '["agents"][0]["name"]'),
                ("invalid-skill", {"text": "x", "skills": [{}]}, "Missing key", '["skills"][0]["id"]'),
            ):
                request(label, "POST", path(SESSION, "prompt"), {"resume": False, **fields}, status=400,
                        expected=invalid(message, field))
            for body, message in (({}, "Missing key"), ({"delivery": None}, "Expected Session.Inbox.Delivery")):
                request(f"patch-invalid-{message}", "PATCH", path(SESSION, "inbox/msg_absent"), body, status=400,
                        expected=invalid(message, '["delivery"]'))
            patch("patch-absent", SESSION, "msg_absent", "queue", 409)
            cancel("cancel-absent", SESSION, "msg_absent")
            for field, attachment, message in (
                ("files", {"uri": UNSUPPORTED_URI}, f"Unsupported attachment URI: {UNSUPPORTED_URI}"),
                ("skills", {"id": "missing-admission-skill"}, "Skill not found: missing-admission-skill"),
            ):
                request(f"unsupported-{field}", "POST", path(SESSION, "prompt"),
                        {"text": "Attachment error", "resume": False, field: [attachment]}, status=400,
                        expected={"_tag": "InvalidRequestError", "message": message, "field": field})
            inbox("initial-inbox", SESSION, [])

            default = prompt("default-delivery", SESSION, {"id": "msg_inbox_z_default", "text": "Default λ", "extra": 1})
            queue = prompt("explicit-queue", SESSION, {"id": "msg_inbox_queue", "text": "Run scripted input", "delivery": "queue"},
                           delivery="queue")
            rich = prompt("null-delivery", OTHER, {"id": "msg_inbox_rich", "text": "", "delivery": None, "files": [],
                                                   "agents": [], "skills": [], "metadata": {"nested": [1, None, {}]}},
                          stored={"text": "", "files": [], "agents": [], "metadata": {"nested": [1, None, {}]}})
            mention = {"start": 0, "end": 8, "text": "@fixture"}
            file = {"name": "greeting.txt", "description": "Inline greeting", "source": {"type": "inline"}}
            attachment = prompt("file-and-agent-attachments", OTHER, {
                "text": "@fixture", "delivery": "queue", "id": "msg_inbox_attachment",
                "files": [{**file, "uri": "data:text/plain;base64,aGVsbG8=", "extra": True}],
                "agents": [{"name": "fixture-agent", "mention": mention, "extra": True}],
            }, stored={"text": "@fixture", "files": [{**file, "data": "aGVsbG8=", "mime": "text/plain"}],
                       "agents": [{"name": "fixture-agent", "mention": mention}]}, delivery="queue")
            generated = prompt("omitted-id", OTHER, {"text": "Generated ID", "delivery": "steer"})
            null_id = prompt("null-id", OTHER, {"id": None, "text": "Null ID"})
            require(null_id["id"] != generated["id"], "Admissions with generated IDs must be distinct")
            inbox("first-session-in-admission-order", SESSION, [default, queue])
            inbox("second-session-in-admission-order", OTHER, [rich, attachment, generated, null_id])
            dormant("initial-admissions", model)
            request("wait-idle-with-pending-input", "POST", wait_path(SESSION), status=204)
            require(retry("same-session-changed-retry", default, delivery="steer") == default,
                    "Pending prompt retry changed its receipt")
            prompt_conflict("other-session-pending-conflict", OTHER, default["id"])
            patch("patch-foreign", OTHER, default["id"], "steer", 409)
            cancel("cancel-foreign", OTHER, default["id"])
            patch("patch-same-queue", SESSION, queue["id"], "queue", 409)
            patch("patch-same-steer", SESSION, default["id"], "steer", 409)
            patch("patch-steer-to-queue", SESSION, default["id"], "queue")
            updated = {**default, "delivery": "queue"}
            require(retry("retry-returns-current-pending-delivery", default) == updated,
                    "Pending prompt retry did not reflect the PATCH")
            inbox("patch-keeps-order", SESSION, [updated, queue])
            dormant("after-patch-to-queue", model)

            cancel("cancel-default", SESSION, default["id"])
            cancel("cancel-default-again", SESSION, default["id"])
            reclaimed = prompt("reuse-cancelled-id-elsewhere", OTHER, {"id": default["id"], "text": "New session owns this"})
            prompt_conflict("old-owner-cannot-claim-current-reservation", SESSION, default["id"])
            cancel("cancel-reclaimed-id", OTHER, default["id"])
            inbox("before-crash-primary-inbox", SESSION, [queue])
            inbox("before-crash-secondary-inbox", OTHER, [rich, attachment, generated, null_id])
            synthetic = check_synthetic_admission(request, prompt, prompt_conflict, inbox, workspace, queue)
            expected = [*map(enqueued, (default, queue, rich, attachment, generated, null_id)),
                        event(CHANGED, SESSION, default["id"], delivery="queue"), event(CANCELLED, SESSION, default["id"]),
                        enqueued(reclaimed), event(CANCELLED, OTHER, default["id"]), enqueued(synthetic)]
            check_events(events, first_ready, "before_crash_events", expected)
            activation, skill_message = check_skill_activation(request, events, inbox, workspace, model)
            report["standalone_skill_event"] = activation
            last_id = activation["id"]
            crash_server(first, port)
            report["closed_stream_bytes"] = closed_stream(events)

        with start("after.log") as second, event_stream(port, password, last_id) as (events, ready):
            require(second.pid != first.pid and ready["data"]["stream"] != first_ready["data"]["stream"],
                    "Restart reused the original process or SSE stream")
            inbox("after-crash-primary-inbox", SESSION, [queue])
            inbox("after-crash-secondary-inbox", OTHER, [rich, attachment, generated, null_id])
            inbox("synthetic-inbox-after-crash", SYNTHETIC, [synthetic])
            stored = prompt("synthetic-retry-after-crash", SYNTHETIC, {"id": synthetic["id"], "text": "Replacement"},
                            kind="synthetic", delivery=synthetic["delivery"], stored=synthetic["payload"])
            require(stored == synthetic, "Synthetic receipt changed after restart")
            dormant("after-crash", model)
            request("standalone-skill-message-after-crash", "GET", path(SKILL_SESSION, "message/" + skill_message["id"]),
                    expected={"data": skill_message})
            inbox("standalone-skill-inbox-after-crash", SKILL_SESSION, [])
            require(retry("after-crash-same-id-retry", queue) == queue, "Pending receipt changed after restart")
            prompt_conflict("after-crash-cross-session-conflict", OTHER, queue["id"])
            previous = prompt("after-crash-reuse-cancelled-id", OTHER, {"id": default["id"], "text": "New input after crash"})
            check_events(events, ready, "after_crash_events", [enqueued(previous)])

            transcript_checks(request, prompt, prompt_conflict, workspace)
            if wake:
                patch("patch-queue-to-steer", SESSION, queue["id"], "steer")
                check_events(events, None, "execution_events", [event(CHANGED, SESSION, queue["id"], delivery="steer"),
                             event(STARTED, SESSION), event(DELIVERED, SESSION, queue["id"]), event(SUCCEEDED, SESSION)])
                inbox("after-delivery-inbox", SESSION, [])
                history = request("after-delivery-history", "GET", path(SESSION, "message?order=asc"))["data"]
                require([row["type"] for row in history] == ["user", "assistant", "idle"],
                        f"Unexpected transcript after waking the queue: {history}")
                require(history[0]["id"] == queue["id"] and history[0]["text"] == queue["payload"]["text"]
                        and history[1]["finish"] == "stop" and history[2]["outcome"] == "succeeded",
                        f"The wake did not deliver the pending prompt and finish its scripted turn: {history}")
                require(model.calls() == [queue["payload"]["text"]], "Wake should make one scripted model call")
                delivered = {**queue, "time": history[0]["time"]}
                require(retry("delivered-queue-retry", queue) == delivered, "Delivered retry did not use the transcript")
                decoded = prompt("delivered-default-retry", SESSION, {"id": queue["id"], "text": "Replacement"},
                                 stored=queue["payload"])
                require(decoded == {**delivered, "delivery": "steer"}, "Delivered retry did not use default delivery")
                prompt_conflict("other-session-delivered-conflict", OTHER, queue["id"])
                prompt_conflict("assistant-transcript-conflict", SESSION, history[1]["id"])
                patch("patch-delivered", SESSION, queue["id"], "queue", 409)
                cancel("cancel-delivered", SESSION, queue["id"])
                inbox("delivered-retries-do-not-enqueue", SESSION, [])
                require(model.calls() == [queue["payload"]["text"]], "Delivered retry started another provider call")
                wait_checks(request, model)
                require(model.calls() == [queue["payload"]["text"], HELD_TEXT],
                        f"Wait changed provider activity: {model.calls()}")
            check_skill_attachments(request, prompt, inbox, retry, workspace, local_skill, behavior, trace)
            check_skill_activation_mcp(request, behavior)
            check_synthetic_after_location_removal(request, prompt, inbox, workspace)
            if wake:
                check_skill_resume(request, prompt, inbox, model, skill_message)
                check_synthetic_delivery(request, prompt, inbox, model, synthetic)
            report["provider_calls"] = model.calls()


def check_synthetic_admission(request, prompt, prompt_conflict, inbox, workspace, user):
    endpoint = path(SYNTHETIC, "synthetic")
    request("anonymous-synthetic", "POST", endpoint, {"text": "Anonymous"}, user=None,
            status=401, expected={"_tag": "UnauthorizedError", "message": "Authentication required"})
    request("synthetic-invalid-session-id", "POST", path("bad", "synthetic"), {"text": "Invalid session"},
            status=400, expected=invalid('Expected a string starting with "ses"', '["sessionID"]', kind="Params"))
    request("synthetic-missing-session", "POST", path(MISSING, "synthetic"), {"text": "Missing session"},
            status=404, expected=missing(MISSING))
    for label, payload, message, field in (
        ("synthetic-missing-text", {}, "Missing key", "text"),
        ("synthetic-invalid-id", {"id": "bad", "text": "Fixture"}, 'Expected a string starting with "msg_"', "id"),
        ("synthetic-invalid-description", {"text": "Fixture", "description": 7}, "Expected string | null", "description"),
        ("synthetic-invalid-delivery", {"text": "Fixture", "delivery": "bad"}, "Expected Session.Inbox.Delivery", "delivery"),
    ):
        request(label, "POST", endpoint, payload, status=400, expected=invalid(message, f'["{field}"]'))
    request("create-synthetic-session", "POST", API, {
        "id": SYNTHETIC, "title": "Synthetic input fixture", "location": {"directory": str(workspace)},
    })
    payload = {"text": "Scripted synthetic input λ", "description": "A notification label", "metadata": {"source": [None, "fixture"]}}
    row = prompt("queued-synthetic", SYNTHETIC, {**payload, "id": "msg_synthetic_fixture", "delivery": "queue"},
                 kind="synthetic", delivery="queue", stored=payload)
    replay = prompt("synthetic-retries-reuse-pending-payload", SYNTHETIC, {
        "id": row["id"], "text": "Retry text", "description": "Retry label", "delivery": None,
    }, kind="synthetic", delivery="queue", stored=payload)
    require(replay == row, "Synthetic pending retry changed its receipt")
    for label, session, ident in (
        ("synthetic-id-conflicts-across-sessions", OTHER, row["id"]),
        ("synthetic-id-conflicts-with-user", user["sessionID"], user["id"]),
    ):
        request(label, "POST", path(session, "synthetic"), {"id": ident, "text": "Conflict", "resume": False},
                status=409, expected=conflict("Synthetic input ID conflicts with an existing durable record", ident))
    prompt_conflict("user-id-conflicts-with-synthetic", SYNTHETIC, row["id"])
    inbox("synthetic-is-once-in-inbox", SYNTHETIC, [row])
    return row


def check_synthetic_delivery(request, prompt, inbox, model, original):
    previous = model.calls()
    retry = prompt("resume-synthetic-with-original-receipt", SYNTHETIC, {
        "id": original["id"], "text": "Unused replacement", "resume": None,
    }, kind="synthetic", delivery=original["delivery"], stored=original["payload"])
    require(retry == original, "Resuming a synthetic input changed its pending receipt")
    request("wait-for-synthetic-turn", "POST", wait_path(SYNTHETIC), status=204)
    require(model.calls() == previous + [original["payload"]["text"]], "Synthetic content did not reach the model once")
    history = request("synthetic-message-in-history", "GET", path(SYNTHETIC, "message?order=asc"))["data"]
    require([row["type"] for row in history] == ["synthetic", "assistant", "idle"] and
            history[0] == {"id": original["id"], "type": "synthetic", "time": history[0]["time"], **original["payload"]} and
            history[-1]["outcome"] == "succeeded", f"Unexpected synthetic input history {history}")
    for delivery in ("steer", "queue"):
        delivered = prompt("delivered-synthetic-retry-" + delivery, SYNTHETIC, {
            "id": original["id"], "text": "Unused replacement", "delivery": delivery,
        }, kind="synthetic", delivery=delivery, stored=original["payload"])
        require(delivered == {**original, "delivery": delivery, "time": history[0]["time"]},
                "Synthetic transcript replay did not use the delivery timestamp and requested delivery")
    inbox("synthetic-delivery-keeps-inbox-empty", SYNTHETIC, [])

    staged = request("stage-revert-at-synthetic-message", "POST", path(SYNTHETIC, "revert/stage"), {
        "messageID": original["id"], "files": False,
    })["data"]
    require(staged["messageID"] == original["id"], f"Could not stage synthetic transcript revert: {staged}")
    held = prompt("admit-synthetic-during-staged-revert", SYNTHETIC, {
        "id": None, "text": "", "description": None, "metadata": {}, "resume": True, "delivery": None,
    }, kind="synthetic", stored={"text": "", "metadata": {}})
    request("wait-while-synthetic-remains-staged", "POST", wait_path(SYNTHETIC), status=204)
    inbox("staged-revert-leaves-synthetic-pending", SYNTHETIC, [held])
    current = request("synthetic-admission-preserved-revert", "GET", f"{API}/{SYNTHETIC}")["data"]
    require(current.get("revert") == staged and model.calls() == previous + [original["payload"]["text"]],
            "Synthetic admission committed a staged revert or started the model")


def check_synthetic_after_location_removal(request, prompt, inbox, workspace):
    session = "ses_synthetic_removed_location"
    directory = workspace / "Removable synthetic input location"
    directory.mkdir()
    request("create-session-for-synthetic-removed-location", "POST", API, {
        "id": session, "location": {"directory": str(directory)},
    })
    directory.rmdir()
    row = prompt("synthetic-input-after-location-removal", session, {
        "text": "Background work completed after the location was removed.",
    }, kind="synthetic")
    inbox("synthetic-is-durable-without-workspace", session, [row])


def skill_path(session=SKILL_SESSION):
    return f"/api/experimental/session/{session}/skill"


def check_skill_activation(request, events, inbox, workspace, model):
    skill = {"id": SKILL_ID, "resume": False}
    request("anonymous-skill-activation", "POST", skill_path(), skill, user=None, status=401,
            expected={"_tag": "UnauthorizedError", "message": "Authentication required"})
    request("invalid-skill-session-id", "POST", skill_path("invalid"), skill, status=400,
            expected={"_tag": "InvalidRequestError", "message": "Invalid session ID", "field": "sessionID"})
    request("skill-session-not-found", "POST", skill_path(MISSING), {}, status=404, expected=missing(MISSING))
    session = {"title": "Standalone skill fixture", "location": {"directory": str(workspace)}}
    initial = request("create-standalone-skill-session", "POST", API, {**session, "id": SKILL_SESSION})["data"]
    for label, payload, field, message in (
        ("skill-id-missing", {}, "id", "Missing key"),
        ("skill-id-invalid", {"id": 7}, "id", "Expected Skill.ID"),
        ("skill-resume-invalid", {"id": SKILL_ID, "resume": "false"}, "resume", "Expected boolean | null"),
    ):
        request(label, "POST", skill_path(), payload, status=400, expected=invalid(message, f'["{field}"]'))
    closed = "ses_standalone_skill_closed"
    request("create-closed-skill-session", "POST", API, {**session, "id": closed, "metadata": {
        "codemodeAgent": {"childID": closed, "structured": False, "closed": True},
    }})
    request("activate-skill-in-closed-session", "POST", skill_path(closed), skill, status=409,
            expected=conflict("Session is closed and read-only", closed))
    for label, ident in (
        ("unknown-standalone-skill", "absent-skill"),
        ("standalone-skill-denied", "blocked-skill"),
        ("standalone-skill-uri-uses-exact-id", "team:skill://fixture/deploy/SKILL.md"),
    ):
        request(label, "POST", skill_path(), {**skill, "id": ident}, status=404,
                expected={"_tag": "SkillNotFoundError", "skill": ident, "message": f"Skill not found: {ident}"})
    request("standalone-validation-left-history-empty", "GET", path(SKILL_SESSION, "message?order=asc"),
            expected={"data": [], "cursor": {"previous": None, "next": None}})
    request("activate-standalone-skill-dormant", "POST", skill_path(), skill, status=204)
    for _ in range(32):
        activation = read_event(events)
        if activation["type"] == SKILL_ACTIVATED:
            break
    else:
        raise RuntimeError("Standalone skill event did not arrive")
    require(activation["id"].startswith("evt_") and type(activation["created"]) is int and
            activation["durable"] == {"aggregateID": SKILL_SESSION, "seq": 1, "version": 1} and
            activation["location"] == {"directory": str(workspace)} and
            activation["data"] == {"sessionID": SKILL_SESSION, "id": SKILL_ID, "name": "Fixture Display", "text": SKILL_TEXT},
            f"Unexpected standalone skill event {activation}")
    record = {"id": "msg_" + activation["id"].removeprefix("evt_"), "time": {"created": activation["created"]},
              "type": "skill", "skill": SKILL_ID, "name": "Fixture Display", "text": SKILL_TEXT}
    request("standalone-skill-message", "GET", path(SKILL_SESSION, "message/" + record["id"]), expected={"data": record})
    request("standalone-skill-session-clock", "GET", f"{API}/{SKILL_SESSION}", expected={"data": initial})
    inbox("standalone-skill-bypasses-inbox", SKILL_SESSION, [])
    require(not model.calls(), "Dormant standalone skill unexpectedly started a model call")
    return activation, record


def check_skill_activation_mcp(request, behavior):
    ident = "team:billing.deploy"
    state = {"publish": 1, "catalog": "duplicates"}
    behavior.write_text(json.dumps({**state, "SKILL.md": "unavailable"}))
    request("standalone-mcp-skill-read-error", "POST", skill_path(), {"id": ident, "resume": False}, status=502,
            expected={"_tag": "SkillLoadError", "skill": ident,
                      "message": f"Failed to load SKILL.md of skill {ident}: Fixture resource unavailable"})
    behavior.write_text(json.dumps(state))
    request("activate-standalone-mcp-skill", "POST", skill_path(), {"id": ident, "resume": False}, status=204)
    rows = request("standalone-mcp-skill-history", "GET", path(SKILL_SESSION, "message?order=asc"))["data"]
    require([row["skill"] for row in rows] == [SKILL_ID, ident] and rows[1]["name"] == ident and
            rows[1]["text"] == 'This skill comes from MCP server "team", not from this machine.\n\n# Deploy\n',
            f"Unexpected standalone MCP skill projection {rows}")


def check_skill_resume(request, prompt, inbox, model, original):
    previous = model.calls()
    request("resume-from-skill-without-pending-input", "POST", skill_path(), {"id": SKILL_ID}, status=204)
    request("wait-for-standalone-skill-turn", "POST", wait_path(SKILL_SESSION), status=204)
    require(model.calls() == previous + [SKILL_TEXT], f"Standalone skill model input changed {model.calls()}")
    rows = request("standalone-skill-turn-history", "GET", path(SKILL_SESSION, "message?order=asc"))["data"]
    require(rows[0] == original and [row["type"] for row in rows] == ["skill", "skill", "skill", "assistant", "idle"]
            and rows[-2]["finish"] == "stop" and rows[-1]["outcome"] == "succeeded", f"Unexpected skill turn {rows}")
    inbox("standalone-skill-resume-with-empty-inbox", SKILL_SESSION, [])
    queued = prompt("queue-before-standalone-skill", SKILL_SESSION, {
        "id": "msg_before_skill_resume", "text": "Deliver this pending prompt.", "delivery": "queue",
    }, delivery="queue")
    request("null-resume-delivers-pending-input", "POST", skill_path(), {"id": SKILL_ID, "resume": None}, status=204)
    request("wait-for-skill-with-pending-input", "POST", wait_path(SKILL_SESSION), status=204)
    require(model.calls() == previous + [SKILL_TEXT, queued["payload"]["text"]], "Skill resume did not deliver pending input")
    inbox("standalone-skill-drains-pending-inbox", SKILL_SESSION, [])


def check_skill_attachments(request, prompt, inbox, retry, workspace, local_skill, behavior, trace):
    session = "ses_prompt_skill"
    request("create-skill-session", "POST", API, {"id": session, "location": {"directory": str(workspace)}})

    ident = "prompt-fixture"
    mentions = [{"id": ident, "mention": {"start": start, "end": start + 8, "text": "@fixture"}} for start in (0, 13)]
    local = prompt("cold-workspace-skill-id", session, {
        "id": "msg_local_skill", "text": "@fixture and @fixture", "skills": mentions,
    }, stored={"text": "@fixture and @fixture", "skills": [
        {**mentions[0], "name": "Fixture Display",
         "text": skill_prompt_text("Fixture Display", "# Local skill", local_skill, [local_skill / "notes.txt"])},
        {**mentions[1], "name": "Fixture Display"},
    ]})
    for label, rejected in (("skill-display-name-is-not-id", "Fixture Display"), ("prompt-skill-denied", "blocked-skill")):
        request(label, "POST", path(session, "prompt"), {
            "text": "Missing skill ID", "skills": [{"id": rejected}], "resume": False,
        }, status=400, expected={"_tag": "InvalidRequestError", "message": f"Skill not found: {rejected}", "field": "skills"})

    ident = "team:deploy"
    catalog = scoped("/api/skill", workspace)

    def listed(rows):
        return any(row["id"] == ident for row in rows["data"])

    require(listed(until(lambda: request("mcp-catalog-for-prompt", "GET", catalog), listed)),
            "MCP skill did not activate")
    attachment = {"id": "msg_remote_skill", "text": "Apply the deployment skill", "skills": [{"id": ident}]}
    behavior.write_text('{"SKILL.md":"unavailable"}')
    request("prompt-skill-resource-unavailable", "POST", path(session, "prompt"), {**attachment, "resume": False},
            status=502, expected={"_tag": "SkillLoadError", "skill": ident,
                                  "message": f"Failed to load SKILL.md of skill {ident}: Fixture resource unavailable"})
    inbox("prompt-skill-failure-did-not-enqueue", session, [local])
    behavior.write_text("{}")
    uri = f"skill://{ident}"
    remote = prompt("listed-mcp-skill-id", session, attachment, stored={
        "text": attachment["text"], "skills": [{"id": ident, "name": ident, "text": skill_prompt_text(
            ident, 'This skill comes from MCP server "team", not from this machine.\n\n# Deploy',
            uri, [uri + "/notes.txt", uri + "/sample.bin"],
        )}],
    })
    require(retry("replay-prompt-skill-receipt", remote, delivery="steer") == remote, "Skill receipt changed on retry")
    reads = [json.loads(row)["params"]["uri"] for row in trace.read_text().splitlines()
             if json.loads(row)["method"] == "resources/read"]
    require(reads == ["skill://fixture/deploy/SKILL.md"] * 2, f"Unexpected prompt skill reads {reads}")
    inbox("stored-skill-prompt-receipts", session, [local, remote])
    check_skill_uris(request, prompt, inbox, retry, session, catalog, behavior, trace, local, remote)


def check_skill_uris(request, prompt, inbox, retry, session, catalog, behavior, trace, local, remote):
    listed_uri = "team:skill://fixture/deploy/SKILL.md"
    listed_id = "team:deploy"
    alias = prompt("listed-mcp-skill-uri", session, {
        "id": "msg_listed_skill_uri", "text": "Apply the listed skill", "skills": [{"id": listed_uri}, {"id": listed_id}],
    }, stored={"text": "Apply the listed skill",
               "skills": [*remote["payload"]["skills"], {"id": listed_id, "name": listed_id}]})
    held = [local, remote, alias]

    def rejected(label, address, message, *, status=502, skill=None):
        error = ({"_tag": "SkillLoadError", "skill": skill or address, "message": message} if status == 502
                 else {"_tag": "InvalidRequestError", "field": "skills", "message": message})
        request(label, "POST", path(session, "prompt"), {
            "text": "Skill confirmation fixture", "skills": [{"id": address}], "resume": False,
        }, status=status, expected=error)

    rejected("mcp-skill-uri-not-confirmed", "team:skill://fixture/absent/SKILL.md",
             'MCP server "team" did not confirm skill://fixture/absent/SKILL.md: Fixture skill URI unavailable')
    rejected("mcp-skill-uri-server-unknown", "missing:skill://billing/disputes/SKILL.md",
             'MCP server "missing" did not confirm skill://billing/disputes/SKILL.md: MCP server not found: missing')
    rejected("mcp-skill-uri-server-disabled", "disabled:skill://billing/disputes/SKILL.md",
             'MCP server "disabled" did not confirm skill://billing/disputes/SKILL.md: MCP server "disabled" is disabled.')
    blocked = "team:skill://billing/blocked/SKILL.md"
    rejected("mcp-skill-uri-denied", blocked, f"Skill not found: {blocked}", status=400)

    uri = "skill://billing/disputes/SKILL.md"
    address, ident = f"team:{uri}", "team:billing.disputes"
    redirected = "skill://billing/alias/SKILL.md"
    rejected("mcp-skill-uri-mismatched", f"team:{redirected}",
             f'MCP server "team" did not confirm {redirected}: skills/get for {redirected} returned {uri}')
    dynamic = "team:skill://billing/dynamic/SKILL.md"
    rejected("mcp-skill-uri-dynamic", dynamic, f"Skill not found: {dynamic}", status=400)
    incomplete = "skill://billing/missing-manifest/SKILL.md"
    rejected("mcp-skill-uri-no-manifest", f"team:{incomplete}", f'MCP server "team" did not confirm {incomplete}: '
             f"skills/get returned an invalid entry for {incomplete}: resources must include {incomplete}")
    manifest = b"---\nname: disputes\ndescription: Preview disputes\n---\n# Disputes\n"
    expected_hash = hashlib.sha256(manifest).hexdigest()
    bad_hash = hashlib.sha256(manifest[:-1] + b"!").hexdigest()
    behavior.write_text('{"SKILL.md":"digest"}')
    rejected("mcp-skill-uri-digest-mismatch", address,
             f"Failed to load SKILL.md of skill {ident}: {uri} has digest sha256:{bad_hash}; "
             f"the skill entry lists sha256:{expected_hash}", skill=ident)
    inbox("mcp-skill-uri-errors-did-not-enqueue", session, held)
    behavior.write_text("{}")

    prompt_data = {"text": "Apply the unlisted skill", "skills": [{"id": address}]}
    stored = {"text": prompt_data["text"], "skills": [{"id": ident, "name": ident, "text": skill_prompt_text(
        ident, 'This skill comes from MCP server "team", not from this machine.\n\n# Disputes', f"skill://{ident}", [],
    )}]}
    confirmed = prompt("unlisted-mcp-skill-uri", session, {**prompt_data, "id": "msg_unlisted_skill_uri"}, stored=stored)
    prompt("confirmed-mcp-skill-id", session, {
        **prompt_data, "id": "msg_confirmed_skill_id", "skills": [{"id": ident}],
    }, stored=stored)
    rows = request("confirmed-skill-published", "GET", catalog)["data"]
    mcp_rows = [row for row in rows if row["id"].startswith("team:")]
    require([row["id"] for row in mcp_rows] == [listed_id, ident] and mcp_rows[-1]["content"] == "# Disputes\n",
            f"Confirmation did not publish the verified skill alongside the listed one: {mcp_rows}")

    behavior.write_text('{"publish":1,"catalog":"duplicates"}')

    def replaced(result):
        ids = {row["id"] for row in result["data"]}
        return "team:billing.deploy" in ids and ident not in ids

    require(replaced(until(lambda: request("mcp-skill-confirmation-invalidated", "GET", catalog), replaced)),
            "Confirmed skill did not expire after the server listing changed")
    rejected("expired-mcp-skill-id", ident, f"Skill not found: {ident}", status=400)
    require(retry("receipt-survives-skill-confirmation-expiry", confirmed, delivery="steer") == confirmed,
            "Pending receipt lost the instructions that were attached before the listing changed")
    prompt("reconfirm-mcp-skill-uri-after-list-change", session, {
        **prompt_data, "id": "msg_reconfirm_skill_uri",
    }, stored=stored)
    calls = [json.loads(row) for row in trace.read_text().splitlines()]
    confirmations = [call["params"]["uri"] for call in calls if call["method"] == "skills/get"]
    expected = ["skill://fixture/absent/SKILL.md", "skill://billing/blocked/SKILL.md", redirected,
                "skill://billing/dynamic/SKILL.md", incomplete, uri, uri]
    require(confirmations == expected, f"Unexpected explicit MCP confirmation requests {confirmations}")
    reads = [call["params"]["uri"] for call in calls if call["method"] == "resources/read"]
    require(reads == ["skill://fixture/deploy/SKILL.md"] * 2 + [uri, uri], f"Unexpected MCP skill reads {reads}")


def wait_path(session):
    return f"/api/experimental/session/{session}/wait"


def exercise_moves(daemon, state, report):
    workspace, destination = state / "source", state / "destination"
    removed = workspace / "removed"
    steered, queued = destination / "steered", destination / "queued"
    idle, child, other, active = (f"ses_move_{name}" for name in ("idle", "child", "other", "active"))
    port, password = available_port(), secrets.token_urlsafe(24)

    def request(label, method, route, body=None, *, status=200, expected=None, user="opencode"):
        response = probe(port, method, route, user, body, password=password)
        report["http"]["move-" + label] = {"method": method, "path": route, "request": body, **response}
        require(response["status"] == status and response["media_type"] == (None if status == 204 else "application/json"),
                f"move {label}: unexpected response {response}")
        if expected is not None:
            require(response["body"] == expected, f"move {label}: wrong payload {response}")
        return response.get("body", {}).get("data")

    def location(directory):
        return {"directory": str(directory)}

    def target(directory):
        return {"location": location(directory), "projectID": project, "subpath": directory.name}

    def expect_location(label, session, directory, *, moved=False):
        row = request(label, "GET", f"{API}/{session}")
        require(row["location"] == location(directory), f"move {label}: wrong directory {row}")
        if moved:
            require({key: row.get(key) for key in target(directory)} == target(directory), f"move {label}: wrong project {row}")
        return row

    with restart_model(state / "model", state / "provider.log", HELD_TEXT) as model:
        env = restart_environment(state / "home", workspace, daemon.settings, model.config, password)
        env.update(GIT_AUTHOR_NAME="Move Fixture", GIT_AUTHOR_EMAIL="move@example.invalid",
                   GIT_COMMITTER_NAME="Move Fixture", GIT_COMMITTER_EMAIL="move@example.invalid")
        initialize_repository(destination, env)
        project = git(destination, env, "rev-parse", "HEAD")
        for directory in (steered, queued, removed):
            directory.mkdir()
        (destination / "regular").touch()

        def start(log):
            return restart_server(daemon.binary, daemon.settings, port, workspace, env, password, state / log)

        with start("moves.log"), event_stream(port, password) as (events, _):
            for session, directory, parent in ((idle, removed, None), (child, removed, idle),
                                               (other, removed, idle), (active, workspace, None)):
                request(f"create-{session}", "POST", API, {"id": session, "title": "Move fixture", "parentID": parent,
                                                             "location": location(directory)})
            request("move-child-independently", "POST", path(other, "move"), {"directory": str(queued)}, status=204)
            for label, route, body, expected in (
                ("invalid-id", path("bad", "move"), {"directory": str(steered)}, invalid(
                    'Expected a string starting with "ses"', '["sessionID"]', kind="Params")),
                ("invalid-delivery", path(idle, "move"), {"directory": str(steered), "delivery": "bad"},
                 invalid("Expected Session.Inbox.Delivery", '["delivery"]')),
                ("missing-directory", path(idle, "move"), {"directory": "missing"},
                 {"_tag": "InvalidRequestError", "message": f"Directory does not exist: {removed / 'missing'}"}),
                ("regular-file", path(idle, "move"), {"directory": str(destination / 'regular')},
                 {"_tag": "InvalidRequestError", "message": f"Not a directory: {destination / 'regular'}"}),
            ):
                request(label, "POST", route, body, status=400, expected=expected)
            request("missing-session", "POST", path(MISSING, "move"), {"directory": str(steered)},
                    status=404, expected=missing(MISSING))
            request("unauthenticated", "POST", path(idle, "move"), {"directory": str(steered)}, status=401, user=None)
            pending = request("park-input", "POST", path(idle, "synthetic"),
                              {"id": "msg_move_parked", "text": "Keep queued", "delivery": "queue", "resume": False})
            removed.rmdir()
            request("idle", "POST", path(idle, "move"), {"directory": " ../../destination/steered ", "delivery": "queue"}, status=204)
            expect_location("idle-destination", idle, steered, moved=True)
            expect_location("child-destination", child, steered, moved=True)
            expect_location("independent-child", other, queued, moved=True)
            require(request("idle-inbox", "GET", path(idle, "inbox")) == [pending] and not model.calls(),
                    "Idle move changed queued work or woke the model")

            prompt_ids = ["msg_move_held", "msg_move_before", "msg_move_after", "msg_move_queued"]
            texts = [HELD_TEXT, "Before steering", "After steering", "Queued after the move"]
            request("held-turn", "POST", path(active, "prompt"), {"id": prompt_ids[0], "text": texts[0]})
            require(model.blocked.wait(8), "The move fixture provider never held the active turn")
            request("active-queued", "POST", path(active, "move"), {"directory": str(queued), "delivery": "queue"}, status=204)
            request("input-before", "POST", path(active, "prompt"), {"id": prompt_ids[1], "text": texts[1], "resume": False})
            request("active-steered", "POST", path(active, "move"), {"directory": str(steered), "delivery": None}, status=204)
            request("input-after", "POST", path(active, "prompt"), {"id": prompt_ids[2], "text": texts[2], "resume": False})
            request("input-queued", "POST", path(active, "prompt"),
                    {"id": prompt_ids[3], "text": texts[3], "delivery": "queue", "resume": False})
            controls = [row for row in request("active-inbox", "GET", path(active, "inbox")) if row["type"] == "move"]
            require([(row["delivery"], row["payload"]) for row in controls] == [("queue", target(queued)), ("steer", target(steered))],
                    f"Wrong pending move controls {controls}")
            source = expect_location("still-at-source", active, workspace)
            model.release(complete=True)

            trace = report["move_events"] = []
            for _ in range(256):
                row = read_event(events)
                session = row.get("data", {}).get("sessionID")
                if row["type"] in ("session.moved", "project.updated") or (session == active and row["type"] in {
                    ENQUEUED, DELIVERED, STARTED, "session.step.started", "session.instructions.updated", SUCCEEDED,
                }):
                    trace.append(row)
                if session == active and row["type"] == SUCCEEDED:
                    break
            else:
                raise RuntimeError("The moved turn did not finish")
            require(any(row["type"] == "project.updated" and row.get("location") == location(queued) and
                        row["data"]["id"] == project and row["data"]["canonical"] == str(destination) for row in trace),
                    "The new destination project was not announced")
            moves = [row for row in trace if row["type"] == "session.moved"]
            expected_moves = [(other, None, queued), (idle, None, steered), (child, None, steered),
                              (active, workspace, steered), (active, steered, queued)]
            require(len(moves) == len(expected_moves), f"Wrong number of move events {moves}")
            for row, (session, origin, folder) in zip(moves, expected_moves):
                require(row["data"] == {"sessionID": session, **target(folder)} and
                        row.get("location") == (location(origin) if origin else None) and
                        row["durable"] == {"aggregateID": session, "version": 1, "seq": row["durable"]["seq"]},
                        f"Invalid move event {row}")
            for moved, control in zip(moves[-2:], reversed(controls)):
                delivered = trace[trace.index(moved) - 1]
                require(delivered["type"] == DELIVERED and delivered["data"]["inboxID"] == control["id"] and
                        delivered["durable"]["seq"] + 1 == moved["durable"]["seq"], f"Move did not settle its durable inbox control {control}")
            require([row["location"] for row in trace if row["type"] == "session.step.started"] ==
                    list(map(location, (workspace, workspace, steered, queued))) and
                    sum(row["type"] == STARTED for row in trace) == 1 and model.calls() == texts,
                    f"Move changed step order, workspace, or provider inputs {model.calls()}")
            moves_env = verify_move_environment(trace, model.requests(), Path(env["TMPDIR"]) / "opencode",
                                                workspace, steered, queued, destination)
            expect_location("active-destination", active, queued, moved=True)
            require(request("settled-inbox", "GET", path(active, "inbox")) == [], "Move left pending work")
        with start("moved-restart.log"):
            expect_location("restart-destination", active, queued, moved=True)
            history = request("restart-history", "GET", path(active, "message?order=asc"))
            require([row["id"] for row in history if row["type"] == "user"] == prompt_ids and
                    sum(row["type"] == "assistant" for row in history) == 4 and
                    not any(row["type"] == "move" for row in history), "Move did not preserve the transcript across restart")
            expected_history = []
            previous = {"location": source["location"], "projectID": source["projectID"], "subpath": source.get("subpath", "")}
            for moved in moves[-2:]:
                result = {key: value for key, value in moved["data"].items() if key != "sessionID"}
                expected_history.append({"type": "location-switched", "id": "msg_" + moved["id"].removeprefix("evt_"),
                                         "time": {"created": moved["created"]}, "previous": previous, **result})
                previous = result
            require([row for row in history if row["type"] == "location-switched"] == expected_history,
                    "Durable move events did not project their source and destination into history")
            for updated in moves_env:
                notice_id = "msg_" + updated["id"].removeprefix("evt_")
                notice, = [row for row in history if row["id"] == notice_id]
                require(notice == {"id": notice_id, "type": "system", "time": {"created": updated["created"]},
                                   "text": updated["data"]["text"], "description": "Instructions updated: core/environment",
                                   "metadata": {"notice": "instructions", "instructionSources": ["core/environment"]}},
                        f"Move environment update changed after restart: {notice}")


def verify_move_environment(trace, requests, temporary, workspace, steered, queued, destination):
    def environment(directory, root):
        return (f"<env>\n  Working directory: {directory}\n  Workspace root folder: {root}\n"
                f"  Is directory a git repo: yes\n  Platform: {sys.platform}\n"
                f"  Prefer {temporary.resolve()} over generic system temporary directories such as /tmp; "
                "it is pre-created and approved for external access.\n</env>")

    def visible(request, role, text):
        messages = [row["content"] for row in request["messages"] if row["role"] == role]
        return json.dumps(text, ensure_ascii=False)[1:-1] in json.dumps(messages, ensure_ascii=False)

    def digest(block):
        return hashlib.sha256(json.dumps(block, ensure_ascii=False).encode()).hexdigest()

    key = "core/environment"
    updates = [row for row in trace if row["type"] == "session.instructions.updated" and key in row["data"]["delta"]]
    require(len(updates) == 3, f"Expected an environment baseline and one update per active move: {updates}")
    initial = environment(workspace, workspace)
    require(updates[0]["metadata"] == {"instructions": {"initial": True}} and
            updates[0]["data"]["delta"][key] == digest(initial) and "text" not in updates[0]["data"] and
            visible(requests[0], "system", "Here is some useful information about the environment you are running in:\n" + initial),
            "Initial model request had the wrong environment context")
    for event, request, directory in zip(updates[1:], requests[2:], (steered, queued)):
        block = environment(directory, destination)
        text = "The environment you are running in is now:\n" + block
        notice = "<system-update>\n" + text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;") + "\n</system-update>"
        require(event["location"] == {"directory": str(directory)} and event["durable"]["version"] == 2 and
                event["data"]["delta"][key] == digest(block) and event["data"]["text"] == text and
                visible(request, "user", notice), f"Moved model request had the wrong environment context: {event}")
    return updates[1:]


def wait_checks(request, model):
    request("start-held-turn", "POST", path(SESSION, "prompt"), {"id": "msg_wait_held", "text": HELD_TEXT})
    require(model.blocked.wait(8), "The local provider never held the active turn")
    waiting = Event()

    def wait_for_turn():
        waiting.set()
        request("wait-active-until-interrupted", "POST", wait_path(SESSION), status=204)

    with ThreadPoolExecutor(max_workers=1) as pool:
        result = pool.submit(wait_for_turn)
        require(waiting.wait(2), "The wait request did not start")
        try:
            request("wait-other-session-while-active", "POST", wait_path(OTHER), status=204)
            try:
                result.result(timeout=0.35)
            except TimeoutError:
                pass
            else:
                raise RuntimeError("The wait request returned before the active turn finished")
        finally:
            request("interrupt-waited-turn", "POST", path(SESSION, "interrupt"), expected={"interrupted": True})
            model.release()
        result.result(timeout=8)
    history = request("waited-turn-history", "GET", path(SESSION, "message?order=asc"))["data"]
    require(history[-1]["type"] == "idle" and history[-1]["outcome"] == "interrupted",
            f"Wait returned before the interrupted turn was projected: {history}")


def transcript_checks(request, prompt, prompt_conflict, workspace):
    stored = {"text": "Imported native user λ", "agents": [], "metadata": {"imported": True}}
    synthetic = {"text": "Imported notification", "description": "Imported label", "metadata": {"imported": True}}
    user, notice, idle = "msg_inbox_import_user", "msg_inbox_import_synthetic", "msg_inbox_import_idle"
    info = {"id": IMPORTED, "projectID": "source-project", "location": {"directory": str(workspace)},
            "time": {"created": 100, "updated": 100}, "cost": 0,
            "tokens": {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}}}
    messages = [{"id": user, "type": "user", "time": {"created": 101}, **stored},
                {"id": notice, "type": "synthetic", "time": {"created": 102}, **synthetic},
                {"id": idle, "type": "idle", "time": {"created": 103}, "outcome": "succeeded"}]
    request("import-transcript", "POST", "/api/experimental/session/import", {"info": info, "messages": messages})
    for delivery in ("steer", "queue"):
        receipt = prompt(f"imported-user-retry-{delivery}", IMPORTED, {"id": user, "text": "Replacement", "delivery": delivery},
                         stored=stored, delivery=delivery)
        require(receipt["time"] == {"created": 101}, "Imported user retry did not preserve transcript time")
    receipt = prompt("imported-synthetic-transcript-retry", IMPORTED, {"id": notice, "text": "Replacement"},
                     kind="synthetic", stored=synthetic)
    require(receipt["time"] == {"created": 102}, "Imported synthetic retry did not preserve transcript time")
    prompt_conflict("same-session-non-user-transcript-conflict", IMPORTED, idle)
    prompt_conflict("cross-session-user-transcript-conflict", SESSION, user)
    request("transcript-retries-do-not-enqueue", "GET", path(IMPORTED, "inbox"), expected={"data": []})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path, help="checksum-pinned OpenCode release archive")
    parser.add_argument("--candidate", type=Path, help="native V2 executable")
    parser.add_argument("--candidate-config", type=Path, help="candidate daemon settings JSON")
    parser.add_argument("--stock-control", action="store_true", help="run the pinned release on both sides")
    parser.add_argument("--admission-only", action="store_true", help="omit execution and check only the inbox and transcript-backed retry")
    parser.add_argument("--output", required=True, type=Path, help="write JSON wire evidence to this path")
    args = parser.parse_args()
    if args.stock_control:
        if args.candidate or args.candidate_config:
            parser.error("--stock-control cannot be combined with a candidate")
    elif not args.candidate or not args.candidate_config:
        parser.error("--candidate and --candidate-config are required without --stock-control")

    report = {"execution_checked": not args.admission_only, "failures": []}
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-prompt-admission-") as temporary:
        state = Path(temporary).resolve()
        oracle = select_daemon(args.oracle, None, state)
        if oracle.binary == args.oracle.resolve():
            parser.error("--oracle must be the checksum-pinned archive")
        other = oracle if args.stock_control else select_daemon(args.candidate, args.candidate_config, state)
        report["reference_archive_sha256"] = sha256(args.oracle)
        for label, daemon in (("oracle", oracle), ("candidate", other)):
            report[label] = daemon.evidence()
            try:
                exercise(daemon, state / label, report[label], not args.admission_only)
                if not args.admission_only:
                    exercise_moves(daemon, state / label / "moves", report[label])
            except (RuntimeError, OSError, ValueError, KeyError, TypeError, http.client.HTTPException) as error:
                report["failures"].append(f"{label}: {error}")
        args.output.parent.mkdir(parents=True, exist_ok=True)
        args.output.write_text(json.dumps(report, ensure_ascii=False, indent=2).replace(str(state), "/fixture") + "\n")
    if report["failures"]:
        print("\n".join(report["failures"]), file=sys.stderr)
        return 1
    print(f"V2 prompt admission passed {len(report['oracle']['http'])} paired HTTP probes. Evidence {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
