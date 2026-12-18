#!/usr/bin/env python3
"""Compare V2 event stream bootstrap and committed session writes with the pinned release."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, closing
import http.client
import json
from pathlib import Path
import re
import sys
import tempfile
import time

sys.dont_write_bytecode = True
from capture_event_filters import CREATED, event_path
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, credential, prepare, request, server
from v2_daemon import select_daemon
from v2_session_reads_fixture import AUTH_REQUIRED, BASIC, IMPORT, SESSION, difference, normalize_paths
from v2_session_write_fixture import ZERO_TOKENS, conflict, invalid, payload_data, post
from v2_transcript_history_fixture import message, page_body


EVENT = event_path("")
HEARTBEAT = b": heartbeat\n\n"
CONNECT_DEADLINE = 3
HEARTBEAT_MIN, HEARTBEAT_MAX = 14, 18
FRAME_LIMIT = 1 << 20
EVENT_ID = re.compile(r"evt_[0-9a-f]{12}[0-9A-Za-z]{14}")
STREAM_ID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}")
STREAM_HEADERS = {
    "cache-control": "no-cache, no-transform",
    "content-type": "text/event-stream",
    "x-accel-buffering": "no",
    "x-content-type-options": "nosniff",
    "vary": "Origin",
    "access-control-allow-origin": None,
}
CREATE_ID = "ses_event_create"
IMPORT_ID = "ses_event_import"
MARKER_ID = "ses_event_after_reconnect"


def require(condition, label, detail):
    if not condition:
        raise ValueError(f"{label}: {detail}")


class Stream:
    def __init__(self, stack, port, name, *, query="", accept="text/event-stream", origin=None, last=None):
        self.name = name
        self.path = event_path(query)
        self.frames = []
        self.request_headers = {
            field: value for field, value in (("Accept", accept), ("Origin", origin), ("Last-Event-ID", last))
            if value is not None
        }
        self.started = time.monotonic()
        connection = stack.enter_context(closing(http.client.HTTPConnection(HOST, port, timeout=CONNECT_DEADLINE)))
        connection.request("GET", self.path, headers={"Authorization": BASIC, **self.request_headers})
        self.response = stack.enter_context(closing(connection.getresponse()))
        self.socket = connection.sock
        require(self.response.status == 200, self.name, f"expected HTTP 200, got {self.response.status}")
        actual = {header: self.response.getheader(header) for header in STREAM_HEADERS}
        expected = {**STREAM_HEADERS, "access-control-allow-origin": origin}
        require(actual == expected, self.name, f"expected SSE headers {expected!r}, got {actual!r}")
        self.headers = actual

        deadline = self.started + CONNECT_DEADLINE
        self.connected = self.frame(deadline)
        identity = self.connected.get("data") if isinstance(self.connected, dict) else None
        require(
            isinstance(identity, dict) and set(identity) == {"stream"}
            and STREAM_ID.fullmatch(str(identity["stream"]))
            and set(self.connected) == {"id", "type", "data"}
            and self.connected["type"] == "server.connected"
            and EVENT_ID.fullmatch(str(self.connected["id"])),
            self.name, f"invalid server.connected envelope {self.connected!r}",
        )
        require(self.frame(deadline) is None, self.name, "expected immediate heartbeat after server.connected")

    def frame(self, deadline):
        def line(limit):
            remaining = deadline - time.monotonic()
            require(remaining > 0, self.name, "SSE frame deadline expired")
            if self.socket is not None:
                self.socket.settimeout(remaining)
            try:
                return self.response.readline(limit)
            except TimeoutError as error:
                raise ValueError(f"{self.name}: timed out awaiting an SSE frame") from error

        first = line(FRAME_LIMIT)
        require(bool(first), self.name, "stream ended before the expected frame")
        require(len(first) < FRAME_LIMIT and not first.endswith(b"\r\n") and line(3) == b"\n", self.name,
                f"expected a single SSE line followed by a blank line, got {first[:100]!r}")
        raw = first + b"\n"
        self.frames.append({"elapsed": round(time.monotonic() - self.started, 3), "frame": raw.decode()})
        if raw == HEARTBEAT:
            return None
        require(raw.startswith(b"data: ") and raw.endswith(b"\n\n"), self.name, f"unexpected SSE frame {raw!r}")
        event = json.loads(raw.removeprefix(b"data: "))
        require(isinstance(event, dict) and isinstance(event.get("type"), str), self.name,
                f"unexpected event envelope {event!r}")
        return event

    def created(self, session_id, *, allow_background=False):
        deadline = time.monotonic() + CONNECT_DEADLINE
        for _ in range(64):
            event = self.frame(deadline)
            require(event is not None, self.name, f"heartbeat arrived before session.created for {session_id}")
            if allow_background and not event["type"].startswith("session."):
                continue
            actual = event.get("data")
            require(event["type"] == CREATED and isinstance(actual, dict) and actual.get("sessionID") == session_id,
                    self.name, f"expected session.created for {session_id}, got {event!r}")
            return event
        raise ValueError(f"{self.name}: no session.created for {session_id} within 64 frames")

    def idle(self):
        deadline = self.started + HEARTBEAT_MAX
        event = self.frame(deadline)
        require(event is None, self.name, f"unexpected event before the periodic heartbeat: {event!r}")
        elapsed = self.frames[-1]["elapsed"]
        require(HEARTBEAT_MIN <= elapsed <= HEARTBEAT_MAX, self.name,
                f"expected a periodic heartbeat after 15 seconds, got {elapsed}s")


def committed(port, route, payload, session_id):
    before = time.time_ns() // 1_000_000
    result = post(port, route, payload)
    after = time.time_ns() // 1_000_000
    row = payload_data(result)
    require(result.get("status") == 200 and isinstance(row, dict) and row.get("id") == session_id,
            session_id, f"unexpected successful write response {result!r}")
    require(request(port, f"{SESSION}/{session_id}", BASIC) == result,
            session_id, "the committed detail differs from the write response")
    return row, (before, after)


def validate_created(event, row, write_interval, version):
    session_id = row["id"]
    data = event["data"]
    slug = data.get("slug")
    require(isinstance(slug, str) and bool(slug), session_id, f"invalid event slug {slug!r}")
    require(EVENT_ID.fullmatch(str(event.get("id"))), session_id, f"invalid event ID {event.get('id')!r}")
    created = event.get("created")
    before, after = write_interval
    require(type(created) is int and before <= created <= after, session_id,
            f"event timestamp {created!r} is outside the write interval [{before}, {after}]")
    expected = {
        "id": event["id"], "type": CREATED, "created": created, "location": row["location"],
        "data": {
            "sessionID": session_id, "slug": slug, "version": version, "projectID": row["projectID"],
            "location": row["location"], "subpath": row.get("subpath", ""), "title": row["title"],
        },
        "durable": {"aggregateID": session_id, "seq": 0, "version": 1},
    }
    if (problem := difference(event, expected)) is not None:
        raise ValueError(f"{session_id}: {problem}")
    return {
        **event, "id": "<event-id>", "created": "<event-clock>",
        "data": {**data, "slug": "<slug>", "version": "<daemon-version>"},
    }


def collect(daemon, state, evidence):
    env = isolated_environment(state)
    workspace, _, _, _, _, _, project = prepare(state, env)
    observations = {}
    streams = {}
    try:
        with server(daemon, state, workspace, env) as (port, pid, ready), ExitStack() as stack, ExitStack() as original:
            require(ready.get("status") == 200 and ready.get("body", {}).get("pid") == pid,
                    "startup", f"unexpected discovery response {ready!r}")
            version = ready["body"].get("version")
            require(isinstance(version, str) and bool(version), "startup", f"invalid discovery version {version!r}")
            evidence["reported_version"] = version
            for name, path, auth in (
                ("anonymous", EVENT, None),
                ("wrong-password", EVENT, f"Basic {credential(password='wrong')}"),
                ("anonymous-invalid-filter", event_path("types=session.invalid"), None),
            ):
                result = request(port, path, auth, {"Accept": "text/event-stream"})
                require(result == AUTH_REQUIRED, name, f"expected authentication challenge, got {result!r}")
                observations[name] = result

            def subscribe(name, *, scope=stack, **kwargs):
                streams[name] = Stream(scope, port, name, **kwargs)
                return streams[name]

            unfiltered = subscribe("original", scope=original)
            retained = subscribe("retained-create-filter", query=f"types={CREATED}")
            unmatched = subscribe("unmatched-filter", query="types=rpc.missing.probe")
            location = {"directory": str(workspace)}
            create = {"id": CREATE_ID, "title": "Created through V2", "location": location}
            created, create_interval = committed(port, SESSION, create, CREATE_ID)
            retry = post(port, SESSION, {**create, "title": "Ignored retry"})
            require(payload_data(retry) == created and retry.get("status") == 200,
                    "create retry", f"expected the existing detail, got {retry!r}")
            bad_create = post(port, SESSION, {"id": "ses_event_invalid", "title": 1})
            require(bad_create == invalid("Expected string | null", "title"),
                    "invalid create", f"unexpected response {bad_create!r}")

            imported_message = message("event_import", "user", 1, text="Committed transcript")
            import_payload = {
                "info": {
                    "id": IMPORT_ID, "projectID": project, "title": "Imported through V2", "location": location,
                    "cost": 0, "tokens": ZERO_TOKENS, "time": {"created": 1730000000000, "updated": 1730000000001},
                },
                "messages": [imported_message],
            }
            imported, import_interval = committed(port, IMPORT, import_payload, IMPORT_ID)
            messages = request(port, f"{SESSION}/{IMPORT_ID}/message?order=asc", BASIC)
            require(messages.get("status") == 200 and messages.get("body") == page_body([imported_message], "asc"),
                    "import", f"the committed transcript differs from the import: {messages!r}")
            for label, payload, expected in (
                ("import retry", import_payload, conflict(IMPORT_ID)),
                ("rejected import", {**import_payload, "info": {**import_payload["info"], "id": "ses_event_rejected"}},
                 conflict("ses_event_rejected", messages=True)),
            ):
                actual = post(port, IMPORT, payload)
                require(actual == expected, label, f"unexpected response {actual!r}")
                observations[label] = actual

            prior = unfiltered.created(CREATE_ID, allow_background=True)
            prior_frame = unfiltered.frames[-1]["frame"]
            imported_event = unfiltered.created(IMPORT_ID, allow_background=True)
            imported_frame = unfiltered.frames[-1]["frame"]
            observations["created"] = validate_created(prior, created, create_interval, version)
            observations["imported"] = validate_created(imported_event, imported, import_interval, version)
            for session_id, frame in ((CREATE_ID, prior_frame), (IMPORT_ID, imported_frame)):
                retained.created(session_id)
                require(retained.frames[-1]["frame"] == frame, retained.name, f"payload differs for {session_id}")
            original.close()

            reconnects = (
                subscribe("without-last-event-id", accept=None),
                subscribe("known-last-event-id", accept="application/json", last=prior["id"]),
                subscribe("unknown-last-event-id", origin="http://localhost:3000", last="evt_000000000000AAAAAAAAAAAAAA"),
            )
            marker, marker_interval = committed(
                port, SESSION, {"id": MARKER_ID, "title": "First write after reconnect", "location": location}, MARKER_ID,
            )
            marker_event = retained.created(MARKER_ID)
            observations["after-reconnect"] = validate_created(marker_event, marker, marker_interval, version)
            for stream in reconnects:
                stream.created(MARKER_ID)
                require(stream.frames[-1]["frame"] == retained.frames[-1]["frame"], stream.name,
                        "post-reconnect event differs from the retained subscriber")

            stream_ids = {stream.connected["data"]["stream"] for stream in streams.values()}
            event_ids = {stream.connected["id"] for stream in streams.values()}
            event_ids.update(event["id"] for event in (prior, imported_event, marker_event))
            require(len(stream_ids) == len(streams) and len(event_ids) == len(streams) + 3,
                    "identity", "stream or event IDs were reused")
            with ThreadPoolExecutor() as pool:
                list(pool.map(Stream.idle, (retained, unmatched, *reconnects)))

            observations["streams"] = {
                name: {"path": stream.path, "headers": stream.headers}
                for name, stream in streams.items()
            }
            return normalize_paths(observations, state)
    finally:
        evidence["streams"] = normalize_paths({
            name: {"path": stream.path, "request_headers": stream.request_headers,
                   "response_headers": stream.headers, "frames": stream.frames}
            for name, stream in streams.items()
        }, state)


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
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-event-bootstrap-") as tmp:
        root = Path(tmp).resolve()
        oracle = select_daemon(args.oracle, None, root)
        candidate = oracle if args.stock_control else select_daemon(args.candidate, args.candidate_config, root)
        for label, daemon in (("oracle", oracle), ("candidate", candidate)):
            evidence = results[label] = daemon.evidence()
            try:
                evidence["observations"] = collect(daemon, root / label, evidence)
            except (ValueError, OSError, http.client.HTTPException) as error:
                failures.append(f"{label}: {error}")

    if not failures:
        left, right = (results[label]["observations"] for label in ("oracle", "candidate"))
        if (problem := difference(left, right)) is not None:
            failures.append(problem)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 event bootstrap and session writes passed. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
