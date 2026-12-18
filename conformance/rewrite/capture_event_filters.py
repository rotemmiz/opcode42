#!/usr/bin/env python3
"""Compare raw V2 SSE type filters against the released OpenCode recording."""

import argparse
import base64
from contextlib import ExitStack, closing
import difflib
import http.client
import json
from pathlib import Path
import sys
import tempfile
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import PASSWORD, ROOT, probe
from capture_tui_bootstrap import server
from v2_daemon import ORACLE, select_daemon

FIXTURE = ROOT / "fixtures" / "event-filters-v2.4.5.json"
SESSION = "ses_fixture_v2_wire_type_filter"
FINAL_SESSION = "ses_fixture_v2_wire_type_filter_end"
CREATED, RENAMED, DELETED = ("session.created", "session.renamed", "session.deleted")
SESSION_EVENTS = (CREATED, RENAMED, DELETED)
AUTHORIZATION = "Basic " + base64.b64encode(f"opencode:{PASSWORD}".encode()).decode()
FILTERS = (
    ("unfiltered", "", SESSION_EVENTS),
    ("scalar", urlencode({"types": DELETED}), (DELETED,)),
    ("repeated", urlencode([("types", CREATED), ("types", DELETED)]), (CREATED, DELETED)),
    ("brackets", urlencode([("types[]", CREATED), ("types[]", DELETED)]), SESSION_EVENTS),
    ("duplicates", urlencode([("types", CREATED), ("types", DELETED), ("types", CREATED)]), (CREATED, DELETED)),
    ("rpc-prefix", urlencode([("types", "rpc."), ("types", DELETED)]), (DELETED,)),
)
INVALID_FILTERS = (
    ("comma", urlencode({"types": f"{CREATED},{DELETED}"})),
    ("unknown", urlencode({"types": "no.such.fixture.event"})),
    ("empty", urlencode({"types": ""})),
    ("mixed", urlencode([("types", CREATED), ("types", "no.such.fixture.event")])),
    ("mixed-two-digit-index", urlencode([("types", CREATED)] * 10 + [("types", "no.such.fixture.event")])),
    ("first-invalid-index", urlencode([("types", "no.such.fixture.event")] + [("types", CREATED)] * 9
                                      + [("types", "session.missing")])),
)
ANONYMOUS_FILTERS = (
    ("anonymous-valid", urlencode({"types": DELETED})),
    ("anonymous-invalid", urlencode({"types": "no.such.fixture.event"})),
)


def event_path(query):
    return "/api/event" + ("?" + query if query else "")


def read_event(response, max_bytes=1 << 20):
    data = []
    event_name = b""
    remaining = max_bytes
    while remaining:
        line = response.readline(remaining)
        remaining -= len(line)
        if not line:
            raise RuntimeError("Event stream ended before the selected event")
        if line in (b"\n", b"\r\n"):
            if data:
                if event_name not in (b"", b"message"):
                    raise RuntimeError(f"Expected default SSE message, got {event_name!r}")
                return json.loads(b"\n".join(data))
            event_name = b""
        elif line.startswith(b"data:"):
            data.append(line[5:].removeprefix(b" ").rstrip(b"\r\n"))
        elif line.startswith(b"event:"):
            event_name = line[6:].removeprefix(b" ").rstrip(b"\r\n")
    raise RuntimeError("SSE frame exceeds the fixture byte limit")


def named_probe(name, path, status, media_type):
    return {"name": name, "operation_id": "event.subscribe", "method": "GET",
            "path": path, "status": status, "media_type": media_type}


def subscribe(stack, port, path):
    connection = stack.enter_context(closing(http.client.HTTPConnection("127.0.0.1", port, timeout=5)))
    connection.request("GET", path, headers={"Authorization": AUTHORIZATION, "Accept": "text/event-stream"})
    response = stack.enter_context(closing(connection.getresponse()))
    if response.status != 200 or response.headers.get_content_type() != "text/event-stream":
        raise RuntimeError(f"{path}: expected an authenticated SSE stream, got HTTP {response.status}")
    connected = read_event(response)
    data = connected.get("data")
    identity = data.get("stream") if isinstance(data, dict) else None
    event_id = connected.get("id")
    if (connected.get("type") != "server.connected" or not isinstance(event_id, str) or not event_id
            or not isinstance(identity, str) or not identity):
        raise RuntimeError(f"{path}: expected server.connected with stream identity, got {connected}")
    return response, identity


def session_events(response, path, wanted):
    observed = []
    for _ in range(64):
        event = read_event(response)
        kind = event["type"]
        if wanted != SESSION_EVENTS and kind not in wanted:
            raise RuntimeError(f"{path}: received excluded event type {kind}")
        data = event.get("data")
        if not isinstance(data, dict):
            continue
        session = data.get("sessionID")
        final_delete = session == FINAL_SESSION and kind == DELETED
        if session != SESSION and not final_delete:
            continue
        durable = event["durable"]
        if durable["aggregateID"] != session or type(durable["seq"]) is not int:
            raise RuntimeError(f"{path}: unexpected durable event identity {durable}")
        if final_delete:
            break
        observed.append(event)
    else:
        raise RuntimeError(f"{path}: did not receive the final session deletion")
    kinds = tuple(event["type"] for event in observed)
    if kinds != wanted:
        raise RuntimeError(f"{path}: expected {wanted}, received {kinds}")
    return observed


def mutate_session(port, directory):
    path = f"/api/session/{SESSION}"
    mutations = (
        ("POST", "/api/session", {"id": SESSION, "title": "wire initial",
                                 "location": {"directory": str(directory)}}, 200),
        ("PATCH", path, {"title": "wire renamed"}, 204),
        ("DELETE", path, None, 204),
        # Every filter includes DELETED, so this marker bounds the tail check.
        ("POST", "/api/session", {"id": FINAL_SESSION, "title": "wire end",
                                 "location": {"directory": str(directory)}}, 200),
        ("DELETE", f"/api/session/{FINAL_SESSION}", None, 204),
    )
    for method, path, body, status in mutations:
        result = probe(port, method, path, "opencode", body)
        media = "application/json" if status == 200 else None
        if result["status"] != status or result["media_type"] != media:
            raise RuntimeError(f"{method} {path}: expected HTTP {status} with media {media}, got {result}")


def capture(port, directory):
    result = []
    for name, query in ANONYMOUS_FILTERS:
        path = event_path(query)
        response = probe(port, "GET", path, None, stream=True)
        error = response.get("body", {})
        scheme = response.get("www_authenticate", "").partition(" ")[0].lower()
        if (response["status"] != 401 or response["media_type"] != "application/json" or scheme != "basic"
                or error.get("_tag") != "UnauthorizedError"):
            raise RuntimeError(f"{path}: expected authentication before filtering, got {response}")
        result.append({
            **named_probe(name, path, 401, "application/json"),
            "error": {"_tag": error["_tag"]}, "challenge_scheme": scheme,
        })

    with ExitStack() as stack:
        streams = {}
        identities = set()
        for name, query, wanted in FILTERS:
            path = event_path(query)
            response, identity = subscribe(stack, port, path)
            streams[name] = (response, path, wanted)
            identities.add(identity)
        if len(identities) != len(streams):
            raise RuntimeError("Distinct SSE subscriptions reused a stream identity")

        mutate_session(port, directory)
        witness = session_events(*streams["unfiltered"])
        by_kind = {event["type"]: event for event in witness}
        ids = {event.get("id") for event in witness}
        if len(ids) != len(witness) or not all(isinstance(id_, str) and id_ for id_ in ids):
            raise RuntimeError("The witness did not receive unique nonempty event IDs")
        if by_kind[CREATED]["data"]["title"] != "wire initial" or by_kind[RENAMED]["data"]["title"] != "wire renamed":
            raise RuntimeError("The witness event titles differ from the committed mutations")

        for name, (response, path, wanted) in streams.items():
            events = witness if name == "unfiltered" else session_events(response, path, wanted)
            if events != [by_kind[kind] for kind in wanted]:
                raise RuntimeError(f"{path}: streamed events differ from the unfiltered witness")
            result.append({
                **named_probe(name, path, 200, "text/event-stream"),
                "first_event": "server.connected",
                "final_marker": {"type": DELETED, "sessionID": FINAL_SESSION},
                "events": [{"type": event["type"], "sequence": event["durable"]["seq"]} for event in events],
            })

    for name, query in INVALID_FILTERS:
        path = event_path(query)
        response = probe(port, "GET", path, "opencode", stream=True)
        error = response.get("body", {})
        if (response["status"] != 400 or response["media_type"] != "application/json"
                or error.get("_tag") != "InvalidRequestError" or error.get("kind") != "Query"
                or not isinstance(error.get("message"), str) or not error["message"]):
            raise RuntimeError(f"{path}: expected a typed invalid query response, got {response}")
        result.append({
            **named_probe(name, path, 400, "application/json"),
            "error": error,
        })
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode archive or candidate executable")
    parser.add_argument("output", type=Path, help="directory for the observation report")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a local daemon executable")
    parser.add_argument("--record", action="store_true", help="produce a new release observation to review")
    args = parser.parse_args()
    if args.record and args.candidate_config is not None:
        parser.error("--record requires the pinned release")
    args.output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="opcode42-event-filters-") as temporary:
        state = Path(temporary)
        try:
            daemon = select_daemon(args.archive, args.candidate_config, state)
        except (OSError, ValueError) as error:
            parser.error(str(error))
        with server(daemon.binary, daemon.settings, state / "daemon", args.output / "daemon.log",
                    "Wire event types") as (port, directory, _):
            probes = capture(port, directory)
        report = args.output / "event-filters.json"
        report.write_text(json.dumps({**daemon.evidence(), "probes": probes}, indent=2) + "\n")

    if not args.record:
        fixture = json.loads(FIXTURE.read_bytes())
        expected = fixture["probes"]
        if fixture["oracle"] != ORACLE:
            raise RuntimeError("Event filter fixture has the wrong oracle")
        if probes != expected:
            diff = "".join(difflib.unified_diff(
                json.dumps(expected, indent=2).splitlines(keepends=True),
                json.dumps(probes, indent=2).splitlines(keepends=True),
                fromfile=str(FIXTURE), tofile=str(report),
            ))
            raise SystemExit(diff)
    print(report)


if __name__ == "__main__":
    main()
