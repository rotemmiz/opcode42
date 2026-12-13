#!/usr/bin/env python3
"""Pair V2 session statistics over imported, forked, and live histories."""

import argparse
from datetime import datetime, timezone
import json
from pathlib import Path
import re
import sys
import tempfile
from threading import Event
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import probe
from capture_v2_persistent_restart import require
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, initialize_repository, server
from v2_daemon import select_daemon
from v2_instruction_fixture import provider


STATS = "/api/experimental/session/stats"
IMPORT = "/api/experimental/session/import"
SEED = 1_704_182_400_000  # 2024-01-02 midnight in America/Los_Angeles.
SMALL = {"id": "small", "providerID": "fixture", "variant": "fast"}
LARGE = {"id": "large", "providerID": "fixture"}


def tokens(input=0, output=0, reasoning=0, read=0, write=0):
    return {"input": input, "output": output, "reasoning": reasoning, "cache": {"read": read, "write": write}}


def message(case, kind, offset, **fields):
    return {"id": "msg_stats_" + case, "type": kind, "time": {"created": SEED + offset}, **fields}


def tool(case, name, status, duration=None):
    time = {"created": SEED, "ran": SEED + 1}
    state = {"status": status, "input": {}}
    if duration is not None:
        time["completed"] = time["ran"] + duration
    if status == "completed":
        state["content"] = [{"type": "text", "text": "Fixture result"}]
    elif status == "error":
        state["error"] = {"type": "ToolError", "message": "Fixture failure"}
    else:
        state["input"] = ""
    return {"id": "call_" + case, "type": "tool", "name": name, "state": state, "time": time}


def exercise(daemon, state, checks):
    env = isolated_environment(state / "home")
    workspace, neighbor = state / "workspace", state / "neighbor"
    initialize_repository(workspace, env)
    initialize_repository(neighbor, {**env, "GIT_AUTHOR_NAME": "Statistics neighboring project"})

    def request(method, route, value=None, user=USER):
        return probe(port, method, route, user, value, password=PASSWORD)

    def call(method, route, value=None, status=200):
        result = request(method, route, value)
        require(result["status"] == status, f"{route}: expected {status}, received {result!r}")
        return result.get("body", {}).get("data")

    def stats(label, query="", *, status=200, user=USER, record=True):
        response = request("GET", STATS + query, user=user)
        require(response["status"] == status, f"{label}: expected {status}, received {response!r}")
        body = response.get("body")
        if status == 500:
            require(re.fullmatch(r"err_[0-9a-f]{8}", body.get("ref", "")), f"{label}: missing internal error reference")
            body["ref"] = "<error-ref>"
        if record:
            checks[label] = response
        return body.get("data")

    def seed(case, rows, directory=workspace, parent=None):
        sid = "ses_stats_" + case
        location = {"directory": str(directory)}
        info = {"id": sid, "title": case, "location": location, "projectID": "fixture", "model": SMALL,
                "cost": 32, "tokens": tokens(999), "time": {"created": SEED - 1000, "updated": SEED}}
        if parent is not None:
            info["parentID"] = parent
        return call("POST", IMPORT, {"info": info, "messages": rows, "location": location})

    def span(start, end, **options):
        return "?" + urlencode({"from": start, "to": end, **options})

    def plain(case, offset, model=LARGE, content=None, cost=0, counts=None):
        row = message(case, "assistant", offset, agent="build", model=model, cost=cost,
                      content=content or [{"type": "text", "text": "Fixture answer"}], tokens=counts or tokens())
        row["time"]["completed"] = row["time"]["created"] + 10
        return row

    def live_stats(label, start, end, utc_date, *, steps, usage):
        result = stats(label, span(start, end), record=False)
        require(result["range"] == {"from": start, "to": end}, f"{label}: range changed")
        require(result["sessions"] == result["steps"] == result["prompts"] == steps and result["tokens"] == usage,
                f"{label}: wrong live usage or turn counts {result!r}")
        require(result["activity"] == ([{"date": utc_date, "steps": steps}] if steps else []),
                f"{label}: wrong live activity {result!r}")
        result["range"] = {"from": "<start>", "to": "<end>"}
        if steps:
            result["activity"][0]["date"] = "<live-day>"
        checks[label] = result
        return result

    with provider(*(Event() for _ in range(4))) as (model, _, _):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(model)
        with server(daemon, state, workspace, env) as (port, _, _):
            empty = stats("empty", span(10, 20))
            require(empty["sessions"] == empty["activeDays"] == 0 and empty["models"] == [], f"unexpected stats {empty!r}")
            stats("authentication", user=None, status=401)
            for label, query, status in (
                ("equal-range", "?from=10&to=10", 400), ("invalid-number", "?from=n%2Fa", 500),
                ("duplicate-from", "?from=1&from=2", 400), ("out-of-range-number", "?to=1e40", 500),
                ("invalid-timezone", "?timezone=Unknown%2FZone", 400), ("invalid-tools", "?tools=all", 400),
                ("fractional-and-hex", "?from=0x10&to=30.9", 200), ("blank-lower-bound", "?from=%20&to=20", 200),
            ):
                stats(label, query, status=status)
            base = seed("root", [
                message("root-user", "user", -2, text="Inspect the fixture."),
                plain("root-first", -1, SMALL, [tool("success", "shell", "completed", 5),
                                                tool("failure", "shell", "error", 6)], 0.125, tokens(19, 4, 1)),
                plain("root-second", 1, LARGE, [tool("pending", "shell", "streaming"),
                                                 tool("lookup", "lookup", "completed", 2)], 0.25, tokens(9, 3, read=80)),
                message("imported-summary", "compaction", 3, reason="manual", status="completed",
                        summary="Imported summary", tokens=tokens(555), cost=18, model=SMALL),
            ])
            seed("subagent", [
                message("child-user", "user", 5, text="Subagent input"),
                plain("child", 6, SMALL, counts=tokens(2, 1)),
            ], parent=base["id"])
            other = seed("neighbor", [plain("neighbor", 9, counts=tokens(8))], directory=neighbor)
            require(base["projectID"] != other["projectID"], "fixture projects merged")
            call("POST", "/api/session/" + base["id"] + "/fork", {})

            lower, upper = SEED - 2, SEED + 10
            selected = span(lower, upper, timezone="america/los_angeles", tools="detail", project=base["projectID"])
            detail = stats("project-and-detail", selected)
            require(detail["sessions"] == detail["subagents"] == detail["prompts"] == 1 and detail["steps"] == 3,
                    f"forks and subagents counted incorrectly: {detail!r}")
            require(detail["tokens"] == tokens(30, 8, 1, 80) and detail["cost"] == 0.375, f"incorrect total usage {detail!r}")
            require(detail["streak"] == detail["activeDays"] == 2 and detail["models"][0]["model"] == LARGE,
                    f"incorrect time grouping or model ranking {detail!r}")
            require(detail["tools"]["totals"] == {"calls": 4, "succeeded": 2, "failed": 1, "unfinished": 1}
                    and detail["tools"]["usage"][0]["durationP50"] == 5.5, f"incorrect tool outcomes {detail!r}")
            stats("exclusive-upper-bound", span(SEED - 1, SEED + 1))
            stats("tools-none", span(lower, upper, tools="none"))
            stats("fixed-offset-zone", span(lower, upper, timezone="-08:00"))
            stats("default-from", "?" + urlencode({"to": upper, "tools": "summary"}))
            stats("empty-project", span(lower, upper, project="fixture-absent"))

            sid = "ses_stats_live"
            route = "/api/session/" + sid
            wait = "/api/experimental/session/" + sid + "/wait"
            call("POST", "/api/session", {"id": sid, "title": "Live statistics"})
            live_start = int(time.time() * 1000)
            call("POST", route + "/prompt", {"text": "Automatic compaction seed. Statistics fixture."})
            call("POST", wait, status=204)
            call("POST", route + "/generate", {"prompt": "Generate from initial instructions."})
            live_end = int(time.time() * 1000) + 1
            history = call("GET", route + "/message?order=asc")
            created = next(row["time"]["created"] for row in history if row["type"] == "assistant")
            utc_date = datetime.fromtimestamp(created / 1000, tz=timezone.utc).date().isoformat()
            live_stats("turn-with-buffered-generation", live_start, live_end, utc_date, steps=1, usage=tokens(100, 4))
            before_compaction = call("GET", route)["tokens"]
            time.sleep(0.01)
            compact_from = int(time.time() * 1000)
            call("POST", route + "/compact", {})
            call("POST", wait, status=204)
            compact_to = int(time.time() * 1000) + 1
            history = call("GET", route + "/message?order=asc")
            require(any(row["type"] == "compaction" and row.get("status") == "completed" for row in history),
                    "manual compaction did not complete")
            total = call("GET", route)["tokens"]
            expected = {**before_compaction, "input": before_compaction["input"] + 100, "output": before_compaction["output"] + 4}
            require(total == expected, f"compaction usage was not billed: {total!r}")
            compaction = live_stats("compaction-only", compact_from, compact_to, utc_date, steps=0, usage=tokens())
            require(compaction["models"] == [], f"compaction was counted as an assistant step: {compaction!r}")
        with server(daemon, state, workspace, env) as (port, _, _):
            require(stats("restart-history", selected, record=False) == detail, "restart changed imported statistics")
            require(live_stats("restart-compaction", compact_from, compact_to, utc_date, steps=0,
                               usage=tokens()) == compaction, "restart changed compaction statistics")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--candidate-config", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    report, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-session-stats-") as scratch:
        root = Path(scratch).resolve()
        for name, binary, config in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            daemon = select_daemon(binary, config, root)
            checks = {}
            report[name] = {**daemon.evidence(), "checks": checks}
            try:
                exercise(daemon, root / name, checks)
            except (KeyError, OSError, RuntimeError, ValueError) as error:
                failures.append(f"{name}: {error}")
    if not failures:
        left, right = (report[name]["checks"] for name in ("oracle", "candidate"))
        for label in sorted(left.keys() | right.keys()):
            if left.get(label) != right.get(label):
                failures.append(f"{label}: oracle={left.get(label)!r}, candidate={right.get(label)!r}")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": failures}, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 session statistics passed {len(left)} paired checks. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
