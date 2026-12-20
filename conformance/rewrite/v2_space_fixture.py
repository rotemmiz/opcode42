#!/usr/bin/env python3
"""Compare durable OpenCode V2 Space sync and subscriptions with the pinned release."""

from contextlib import ExitStack
import sys
import time

sys.dont_write_bytecode = True
from capture import probe
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, pair_checks, prepare, server
from v2_event_bootstrap_fixture import EVENT_ID, STREAM_ID, Stream

BASE = "/api/experimental/space/"
UPDATED = "experimental.space.updated"
DELETED = "experimental.space.deleted"
RESYNC = "experimental.space.resync"


def change(space, key, value):
    return {"space": space, "key": key, "value": value}


def ref(space, cursor=None):
    return {"space": space, **({} if cursor is None else {"cursor": cursor})}


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    checks = {}

    def check(label, actual, expected):
        if actual != expected:
            raise ValueError(f"{daemon.source} {label}: expected {expected!r}, got {actual!r}")
        checks[label] = actual

    def call(route, body=None, *, label=None, status=200, auth=True):
        result = probe(port, "POST", BASE + route, USER if auth else None, body, password=PASSWORD)
        if result["status"] != status:
            raise ValueError(f"{daemon.source} {route}: expected {status}, got {result!r}")
        if label:
            checks[label] = result
        return result.get("body")

    def sync(*refs):
        return call("sync", {"spaces": refs})["pages"]

    def write(*changes):
        return call("write", {"changes": changes})["spaces"]

    def normalized(rows):
        output = []
        for row in rows:
            epoch, dot, position = row["cursor"].partition(".")
            if not dot or not STREAM_ID.fullmatch(epoch) or position != str(row["revision"]):
                raise ValueError(f"{daemon.source}: invalid space cursor in {row!r}")
            if row.get("epoch", epoch) != epoch:
                raise ValueError(f"{daemon.source}: page epoch does not match cursor in {row!r}")
            if "next" in row and not row["next"].startswith(row["cursor"]):
                raise ValueError(f"{daemon.source}: continuation does not cover page {row!r}")
            output.append({key: value for key, value in row.items() if key not in ("cursor", "epoch", "next")})
            if "next" in row:
                output[-1]["next"] = row["next"].removeprefix(epoch + ".")
        return output

    def subscribe(stream, *refs):
        call("subscribe", {"stream": stream.connected["data"]["stream"], "spaces": refs}, status=204)

    def event(stream, label, kind, data):
        deadline = time.monotonic() + 3
        received = stream.frame(deadline)
        while received is None:
            received = stream.frame(deadline)
        if (set(received) != {"id", "created", "type", "data"}
                or not EVENT_ID.fullmatch(received["id"]) or not isinstance(received["created"], int)):
            raise ValueError(f"{daemon.source} {label}: invalid space event envelope {received!r}")
        check(label, [received["type"], received["data"]], [kind, data])

    def expected_update(space, key, value, revision):
        return {**change(space, key, value), "revision": revision}

    with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as streams:
        for route in ("write", "sync", "reset", "subscribe", "unsubscribe"):
            call(route, auth=False, status=401, label=f"{route} requires authorization")
        call("write", {"changes": []}, status=400, label="changes must be nonempty")
        call("write", {"changes": [change("bad space", "key", "")]}, status=400, label="invalid space name")
        call("write", {"changes": [change("primary", "", "")]}, status=400, label="invalid empty key")
        call("write", {"changes": [change("primary", "😀" * 513, "")]}, status=400, label="key is bounded in UTF-16")
        call("write", {"changes": [change("primary", "key", "")] * 1025}, status=400, label="batch is bounded")
        call("write", {"changes": [change("primary", "key", ""), change("primary", "huge", "λ" * (524288 + 1))]},
             status=400, label="batch rejects oversize UTF-8")
        call("sync", {"spaces": [ref("primary"), ref("primary")]}, status=400, label="duplicate sync spaces")
        call("subscribe", {"stream": "missing", "spaces": [ref("primary", "")]}, status=400, label="unknown subscribe stream")
        call("unsubscribe", {"stream": "missing", "spaces": ["primary"]}, status=400, label="unknown unsubscribe stream")

        blank, control_blank = sync(ref("primary"), ref("control"))
        check("invalid batches commit nothing", normalized([blank]), [
            {"type": "snapshot", "space": "primary", "revision": 0, "entries": []},
        ])
        check("nonexistent deletes leave revisions unchanged", normalized(write(change("primary", "missing", None))), [
            {"space": "primary", "revision": 0},
        ])
        heads = write(change("primary", "b", "B"), change("control", "start", "S"), change("primary", "a", "A"),
                      change("primary", "b", "B"), change("primary", "a", None))
        check("batch heads in first-seen order and same-value set takes a revision", normalized(heads), [
            {"space": "primary", "revision": 4}, {"space": "control", "revision": 1},
        ])
        check("delta collapses writes on a key", normalized(sync(ref("primary", blank["cursor"]))), [
            {"type": "delta", "space": "primary", "revision": 4, "entries": [{"key": "b", "value": "B"}], "deleted": ["a"]},
        ])

        # A barrier-space event proves an earlier event did not leak, without sleeps.
        main = Stream(streams, port, "subscribed stream", query="types=session.created")
        other = Stream(streams, port, "unsubscribed stream")
        subscribe(main, ref("primary", blank["cursor"]), ref("control", heads[1]["cursor"]))
        subscribe(other, ref("control", control_blank["cursor"]))
        event(main, "catch-up bypasses global filters", UPDATED, expected_update("primary", "b", "B", 3))
        event(main, "catch-up reaches latest deletion", DELETED, {"space": "primary", "key": "a", "revision": 4})
        event(other, "independent subscription", UPDATED, expected_update("control", "start", "S", 1))
        write(change("primary", "b", "B1"), change("primary", "b", ""), change("control", "barrier", "B"))
        event(main, "first live write", UPDATED, expected_update("primary", "b", "B1", 5))
        event(main, "second live write keeps empty string", UPDATED, expected_update("primary", "b", "", 6))
        for stream, label in ((main, "subscribed stream sees second space"), (other, "primary writes stay off unrelated stream")):
            event(stream, label, UPDATED, expected_update("control", "barrier", "B", 2))
        call("unsubscribe", {"stream": main.connected["data"]["stream"], "spaces": ["primary", "missing"]}, status=204)
        old_head, _ = write(change("primary", "b", "final"), change("control", "barrier", "next"))
        event(main, "unsubscribe ends primary delivery", UPDATED, expected_update("control", "barrier", "next", 3))
        subscribe(main, ref("primary", "invalid"))
        event(main, "invalid subscribe cursor triggers resync", RESYNC, {"space": "primary"})

        large = sync(ref("large"))[0]
        write(*(change("large", f"key-{i:03}", str(i)) for i in reversed(range(515))))
        first, = sync(ref("large"), ref("control"))
        check("shared page budget omits later spaces", (first["revision"], len(first["entries"]), first["entries"][0]["key"]),
              (500, 500, "key-514"))
        write(change("large", "new", "after snapshot"))
        tail, control = sync(ref("large", first["next"]), ref("control"))
        check("snapshot continuation stops at captured head",
              (tail["type"], tail["revision"], len(tail["entries"]), tail["next"] == tail["cursor"], control["revision"]),
              ("snapshot", 515, 15, True, 3))
        delta, = sync(ref("large", tail["next"]))
        check("pagination then reaches concurrent write", normalized([delta]), [
            {"type": "delta", "space": "large", "revision": 516, "entries": [{"key": "new", "value": "after snapshot"}], "deleted": []},
        ])
        subscribe(main, ref("large", large["cursor"]), ref("control", control["cursor"]))
        event(main, "oversize catch-up asks for resync", RESYNC, {"space": "large"})
        event(main, "exhausted catch-up budget also resyncs later space", RESYNC, {"space": "control"})

        # Force compaction above the retained tombstone budget.
        stale, = sync(ref("retention"))
        for start in range(0, 10064, 1000):
            keys = [f"deleted-{i}" for i in range(start, min(start + 1000, 10064))]
            write(*(change("retention", key, "") for key in keys))
            write(*(change("retention", key, None) for key in keys))
        compacted, = sync(ref("retention", stale["cursor"]))
        check("deletion retention falls back to a fresh snapshot", normalized([compacted]), [
            {"type": "snapshot", "space": "retention", "revision": 20128, "entries": []},
        ])
        subscribe(main, ref("retention", stale["cursor"]))
        event(main, "compacted cursor asks for stream resync", RESYNC, {"space": "retention"})

        call("reset", status=204, label="epoch reset")
        reset, = sync(ref("primary", old_head["cursor"]))
        check("reset changes epoch but keeps contents",
              (reset["cursor"] != old_head["cursor"], normalized([reset])),
              (True, [{"type": "snapshot", "space": "primary", "revision": 7, "entries": [{"key": "b", "value": "final"}]}]))
        write(change("primary", "b", "after reset"))
        event(main, "reset preserves existing subscriptions", UPDATED, expected_update("primary", "b", "after reset", 8))

    with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as streams:
        kept, = sync(ref("primary", reset["cursor"]))
        check("restart preserves epoch and delta", (kept["epoch"] == reset["epoch"], normalized([kept])),
              (True, [{"type": "delta", "space": "primary", "revision": 8,
                       "entries": [{"key": "b", "value": "after reset"}], "deleted": []}]))
        reconnected = Stream(streams, port, "reconnected stream")
        subscribe(reconnected, ref("primary", reset["cursor"]))
        event(reconnected, "new stream catches up after restart", UPDATED, expected_update("primary", "b", "after reset", 8))

    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 spaces", __doc__)
