#!/usr/bin/env python3
"""Verify V2 prompt durability through a real daemon crash and restart."""

import argparse
import base64
from contextlib import closing, contextmanager
from dataclasses import replace
import http.client
import json
from pathlib import Path
import secrets
import signal
import sys
import tempfile

sys.dont_write_bytecode = True
from capture import ROOT, probe, sha256
from capture_event_filters import read_event
from released_server_transport_fixture import loopback_arguments
from v2_daemon import ORACLE, select_daemon

sys.path.insert(0, str(ROOT.parents[1] / "android" / "e2e"))
from restart_process_fixture import available_port, crash_server, restart_environment, restart_server
from restart_provider_fixture import restart_model

EXPECTED = ROOT / "fixtures/v2-crash-restart-v2.4.5.json"
SESSION = "ses_crash_restart_fixture"
TITLE = "V2 crash and restart fixture"
AFTER_TITLE = "V2 restart stream ready"
SESSION_PATH = "/api/session/" + SESSION
HISTORY_PATH = SESSION_PATH + "/message?order=asc"
INBOX_PATH = SESSION_PATH + "/inbox"
COMPLETED = {"id": "msg_restart_completed", "text": "Restart completed fixture λ"}
INTERRUPTED = {"id": "msg_restart_interrupted", "text": "Restart interrupted fixture λ"}
QUEUED = {"id": "msg_restart_queued", "text": "Restart queued fixture λ", "resume": False, "delivery": "queue"}
REPLY = "scripted turn complete"
OPERATIONS = {
    ("GET", "/api/info"): "server.info",
    ("GET", "/api/event"): "event.subscribe",
    ("POST", "/api/session"): "session.create",
    ("GET", SESSION_PATH): "session.get",
    ("PATCH", SESSION_PATH): "session.update",
    ("GET", HISTORY_PATH): "session.message.list",
    ("GET", INBOX_PATH): "session.inbox.list",
    ("PATCH", INBOX_PATH + "/" + QUEUED["id"]): "session.inbox.update",
    ("GET", "/api/session/active"): "session.active",
    ("POST", SESSION_PATH + "/prompt"): "session.prompt",
}


def require(condition, detail):
    if not condition:
        raise RuntimeError(detail)


@contextmanager
def event_stream(port, password, last_event=None):
    auth = base64.b64encode(f"opencode:{password}".encode()).decode()
    headers = {"Accept": "text/event-stream", "Authorization": "Basic " + auth}
    if last_event is not None:
        headers["Last-Event-ID"] = last_event
    with closing(http.client.HTTPConnection("127.0.0.1", port, timeout=10)) as connection:
        connection.request("GET", "/api/event", headers=headers)
        with closing(connection.getresponse()) as response:
            require(response.status == 200 and response.headers.get_content_type() == "text/event-stream",
                    "The V2 restart event subscription did not open")
            ready = read_event(response)
            require(ready["type"] == "server.connected" and ready.get("id") and ready["data"].get("stream"),
                    f"Missing connected frame or stream identity: {ready}")
            yield response, ready


def through(response, wanted, matches=lambda _data: True):
    events = []
    for _ in range(256):
        event = read_event(response)
        events.append(event)
        data = event.get("data", {})
        if event["type"] == wanted and data.get("sessionID") == SESSION and matches(data):
            return events
    raise RuntimeError(f"The event stream did not deliver {wanted} for {SESSION}")


def session_sequences(events):
    return [event["durable"]["seq"] for event in events
            if (event.get("durable") or {}).get("aggregateID") == SESSION]


def closed_stream(response):
    try:
        tail = response.read(1 << 20)
    except http.client.IncompleteRead as aborted:
        tail = aborted.partial
    require(len(tail) < 1 << 20 and response.isclosed(), "The original SSE connection did not close after the crash")
    return len(tail)


def snapshot(call):
    return {
        "session": call("GET", SESSION_PATH)["data"],
        "history": call("GET", HISTORY_PATH)["data"],
        "inbox": call("GET", INBOX_PATH)["data"],
        "active": call("GET", "/api/session/active")["data"],
    }


def row(rows, id_):
    matches = [item for item in rows if item["id"] == id_]
    require(len(matches) == 1, f"Expected exactly one row with ID {id_}, got {len(matches)}")
    return matches[0]


def transcript_shape(messages):
    shape = []
    for item in messages:
        kind = item["type"]
        represented = {"type": kind}
        if kind == "user":
            represented.update(id=item["id"], text=item["text"])
        elif kind == "assistant":
            represented["text"] = "".join(part["text"] for part in item["content"] if part["type"] == "text")
            represented["finish"] = item.get("finish")
        elif kind == "idle":
            represented["outcome"] = item["outcome"]
        shape.append(represented)
    return shape


def admit(call, payload):
    receipt = call("POST", SESSION_PATH + "/prompt", payload)["data"]
    require(receipt["id"] == payload["id"] and receipt["sessionID"] == SESSION and receipt["type"] == "user",
            "Prompt admission did not preserve the caller's message ID")
    require(receipt["payload"]["text"] == payload["text"], "Prompt admission changed the supplied text")
    return receipt


def exercise(daemon, state, password, report):
    workspace = state / "Restart workspace λ"
    port = available_port()
    logs = state / "logs"
    logs.mkdir()
    report["http"] = []

    def record(method, route, status):
        observation = {"operation_id": OPERATIONS[(method, route)], "method": method, "path": route, "status": status}
        if observation not in report["http"]:
            report["http"].append(observation)

    def call(method, route, body=None, status=200):
        result = probe(port, method, route, "opencode", body, password=password)
        require(result["status"] == status, f"{method} {route}: expected HTTP {status}, got {result}")
        if status != 204:
            require(result["media_type"] == "application/json", f"{method} {route}: expected JSON")
        record(method, route, status)
        return result.get("body")

    with restart_model(state / "model", logs / "provider.log", INTERRUPTED["text"]) as model:
        env = restart_environment(state / "home", workspace, daemon.settings, model.config, password)

        def start(log):
            return restart_server(daemon.binary, daemon.settings, port, workspace, env, password, logs / log)

        with start("before.log") as first, event_stream(port, password) as (events, first_ready):
            record("GET", "/api/info", 200)
            record("GET", "/api/info", 401)
            record("GET", "/api/event", 200)
            call("POST", "/api/session", {
                "id": SESSION, "title": TITLE, "location": {"directory": str(workspace)},
            })
            admit(call, COMPLETED)
            witnessed = through(events, "session.execution.succeeded")
            completed = snapshot(call)
            complete_shape = [
                {"type": "user", **COMPLETED},
                {"type": "assistant", "text": REPLY, "finish": "stop"},
                {"type": "idle", "outcome": "succeeded"},
            ]
            require(transcript_shape(completed["history"]) == complete_shape,
                    "The initial turn did not produce a completed transcript before the crash")
            require(not completed["inbox"] and SESSION not in completed["active"],
                    "The initial turn did not leave an empty inbox and idle session")

            admit(call, INTERRUPTED)
            partial = through(events, "session.text.delta", lambda data: data["delta"] == "scripted ")
            interrupted_assistant = partial[-1]["data"]["assistantMessageID"]
            witnessed += partial
            require(model.blocked.wait(3), "The provider did not hold the active reply after its first text frame")
            queued = admit(call, QUEUED)
            require(queued["delivery"] == "queue" and admit(call, QUEUED) == queued,
                    "The repeated queued admission changed its receipt")
            witnessed += through(events, "session.inbox.enqueued", lambda data: data["inboxID"] == QUEUED["id"])
            before = snapshot(call)
            require(before["active"].get(SESSION, {}).get("type") == "running" and before["inbox"] == [queued],
                    "The crash fixture was not running with exactly one pending prompt")
            interrupted_row = row(before["history"], INTERRUPTED["id"])
            require(interrupted_row["text"] == INTERRUPTED["text"]
                    and all(item["id"] != QUEUED["id"] for item in before["history"]),
                    "The held prompt and pending prompt were not separated in history")
            require(before["history"][:len(completed["history"])] == completed["history"],
                    "The active prompt changed the previously completed history")
            pre_calls = model.calls()
            require(pre_calls == [COMPLETED["text"], INTERRUPTED["text"]],
                    "The provider did not receive exactly the completed and held work before the crash")
            report["before"] = before
            report["first_run"] = {"pid": first.pid, "stream": first_ready["data"]["stream"], "events": witnessed}
            crash_server(first, port)
            model.release()
            report["crash"] = {"exit": first.returncode, "listener_closed": True,
                               "buffered_event_bytes": closed_stream(events)}

        last_id = witnessed[-1]["id"]
        with start("after.log") as second, event_stream(port, password, last_id) as (events, second_ready):
            require(second.pid != first.pid and second_ready["data"]["stream"] != first_ready["data"]["stream"],
                    "The restart did not create a fresh process and event stream")
            after = snapshot(call)
            report["after_restart"] = after
            session_keys = ("id", "projectID", "location", "title")
            require(all(after["session"][key] == before["session"][key] for key in session_keys),
                    "The session identity, location or title changed across restart")
            require(after["history"][:len(completed["history"])] == completed["history"],
                    "The exact committed transcript prefix changed across restart")
            require(row(after["history"], INTERRUPTED["id"]) == interrupted_row and after["inbox"] == [queued],
                    "The interrupted user input or queued admission changed across restart")
            require(row(after["history"], interrupted_assistant)["type"] == "assistant",
                    "The interrupted assistant identity changed across restart")
            require(all(item["id"] != QUEUED["id"] for item in after["history"]),
                    "The passive reopen unexpectedly delivered the queued prompt")

            call("PATCH", SESSION_PATH, {"title": AFTER_TITLE}, status=204)
            fresh_events = through(events, "session.renamed", lambda data: data["title"] == AFTER_TITLE)
            old_events = {event["id"] for event in [first_ready, *witnessed]}
            require(all(event["id"] not in old_events for event in [second_ready, *fresh_events]),
                    "The reconnected SSE stream replayed an earlier event")
            require(admit(call, QUEUED) == queued and model.calls() == pre_calls,
                    "The passive restart or same-ID queue retry ran additional provider work")
            report["second_run"] = {"pid": second.pid, "stream": second_ready["data"]["stream"],
                                    "json_event_id_sent_as_header_probe": last_id, "before_wake_events": fresh_events}

            call("PATCH", INBOX_PATH + "/" + QUEUED["id"], {"delivery": "steer"}, status=204)
            recovered_events = through(events, "session.execution.succeeded")
            new_events = [*fresh_events, *recovered_events]
            sequences = session_sequences(new_events)
            require(all(event["id"] not in old_events for event in new_events)
                    and sequences and sequences == sorted(set(sequences))
                    and sequences[0] > max(session_sequences(witnessed)),
                    "The new stream did not continue with fresh, increasing durable session sequences")
            recovered = snapshot(call)
            queued_row = row(recovered["history"], QUEUED["id"])
            require(queued_row["text"] == QUEUED["text"] and not recovered["inbox"] and SESSION not in recovered["active"],
                    "Waking the queue did not deliver the surviving input once and return to idle")
            require(recovered["history"][:len(completed["history"])] == completed["history"],
                    "Recovery changed the previously completed history")
            failed = row(recovered["history"], interrupted_assistant)
            require(failed["finish"] == "error" and failed["error"]["type"] == "aborted",
                    "Waking the queue did not close the interrupted assistant step")
            relevant = {"session.inbox.delivery.changed", "session.execution.started", "session.step.failed",
                        "session.inbox.delivered", "session.execution.succeeded"}
            transitions = [event for event in recovered_events
                           if event["type"] in relevant and event["data"].get("sessionID") == SESSION]
            require([event["type"] for event in transitions] == [
                "session.inbox.delivery.changed", "session.execution.started", "session.step.failed",
                "session.inbox.delivered", "session.execution.succeeded",
            ], "Recovery did not abort the held step before delivering the queued prompt once")
            required_sequences = session_sequences([fresh_events[-1], *transitions])
            require(len(required_sequences) == len(transitions) + 1
                    and all(type(seq) is int for seq in required_sequences),
                    "The rename and recovery transitions did not all carry durable session sequences")
            require(transitions[0]["data"]["inboxID"] == QUEUED["id"]
                    and transitions[0]["data"]["delivery"] == "steer"
                    and transitions[2]["data"]["assistantMessageID"] == interrupted_assistant
                    and transitions[2]["data"]["error"] == failed["error"]
                    and transitions[3]["data"]["inboxID"] == QUEUED["id"],
                    "The recovery events did not refer to the expected assistant and inbox item")
            final_calls = model.calls()
            require(final_calls == [*pre_calls, QUEUED["text"]],
                    "Waking the queue repeated provider work for an earlier prompt")
            report["recovered"] = recovered
            report["second_run"]["recovery_events"] = recovered_events
            report["provider_calls"] = final_calls
        require(second.returncode in (0, -signal.SIGTERM, 128 + signal.SIGTERM),
                f"The recovered daemon did not exit normally on shutdown: {second.returncode}")
        with start("reopen.log") as third, event_stream(port, password) as (_events, last_ready):
            require(third.pid not in (first.pid, second.pid) and last_ready["data"]["stream"] not in (
                first_ready["data"]["stream"], second_ready["data"]["stream"],
            ), "The final reopen did not use a fresh process and event stream")
            final = snapshot(call)
            require(final["history"] == recovered["history"] and not final["inbox"]
                    and SESSION not in final["active"] and final["session"]["title"] == AFTER_TITLE,
                    "The recovered transcript, title or idle state changed on the next restart")
            require(model.calls() == final_calls, "The final reopen ran additional provider work")
            report["final_reopen"] = {"pid": third.pid, "stream": last_ready["data"]["stream"], "state": final}
        require(third.returncode in (0, -signal.SIGTERM, 128 + signal.SIGTERM),
                f"The reopened daemon did not exit normally on shutdown: {third.returncode}")
        report["contract"] = {
            "before_crash_history": transcript_shape(before["history"]),
            "passive_reopen_history": transcript_shape(after["history"]),
            "passive_reopen_active": after["active"].get(SESSION),
            "recovered_history": transcript_shape(recovered["history"]),
            "recovery_events": [event["type"] for event in transitions],
            "interrupted_step_error": failed["error"]["type"],
            "provider_calls": final_calls,
            "queued_receipt_survived": True,
            "fresh_stream_after_crash": True,
            "durable_events_advance_after_restart": True,
            "recovered_history_survived_second_restart": True,
        }


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def failure_logs(state):
    snippets = {}
    for path in sorted((state / "logs").glob("*.log")):
        with path.open("rb") as stream:
            stream.seek(max(0, path.stat().st_size - 8192))
            snippets[path.name] = stream.read().decode(errors="replace")
    return snippets


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 archive")
    parser.add_argument("output", type=Path, help="directory for restart evidence")
    parser.add_argument("--candidate", type=Path, help="local native V2 executable")
    parser.add_argument("--candidate-config", type=Path, help="shared V2 launch JSON")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    signal.signal(signal.SIGTERM, stop)
    args.output.mkdir(parents=True, exist_ok=True)
    evidence = Path(tempfile.mkdtemp(prefix="v2-crash-restart-", dir=args.output.resolve())) / "evidence.json"
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-crash-restart-") as temporary:
        state = Path(temporary).resolve()
        try:
            released = select_daemon(args.archive, None, state)
            if args.archive.resolve() == released.binary:
                parser.error("the restart reference must be the checksum-pinned release archive")
            daemon = select_daemon(args.candidate, args.candidate_config, state) if args.candidate else released
            arguments = loopback_arguments(daemon.settings["arguments"], required_host="127.0.0.1")
            daemon = replace(daemon, settings={**daemon.settings, "arguments": arguments})
        except (OSError, ValueError) as error:
            parser.error(str(error))
        report = {**daemon.evidence(), "reference_archive_sha256": sha256(args.archive),
                  "reference_binary_sha256": sha256(released.binary)}
        password = secrets.token_urlsafe(24)
        try:
            exercise(daemon, state, password, report)
            expected = json.loads(EXPECTED.read_text())
            observed = {key: report[key] for key in ("oracle", "http", "contract")}
            require(observed == expected, "The observed behavior differs from the pinned restart contract")
        except (RuntimeError, OSError, ValueError, KeyError, TypeError, http.client.HTTPException) as error:
            report["error"] = str(error).replace(password, "<fixture-password>")
            report["failure_logs"] = failure_logs(state)
            raise SystemExit(f"Restart fixture failed: {report['error']}. Evidence: {evidence}") from None
        finally:
            basic = base64.b64encode(f"opencode:{password}".encode()).decode()
            encoded = json.dumps(report, ensure_ascii=False, indent=2).replace(str(state), "/fixture")
            evidence.write_text(encoded.replace(password, "<fixture-password>").replace(basic, "<fixture-auth>") + "\n")
    print(evidence)


if __name__ == "__main__":
    main()
