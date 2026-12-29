#!/usr/bin/env python3
"""Compare V2 heap capture while verifying each runtime's actual dump format."""

from concurrent.futures import ThreadPoolExecutor
import json
import math
from pathlib import Path
import re
from stat import S_IMODE

from capture import probe
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, pair_checks, query, server

PATH = "/api/debug/heap-dump"
COUNTERS = {"rss", "heapTotal", "heapUsed", "external", "arrayBuffers"}


def exercise(daemon, state):
    env = isolated_environment(state)
    stock = daemon.source == "pinned-release"
    default = state / "data" / ("opencode" if stock else "opcode42") / "log"
    directory = state / "directory + λ" / "nested"
    regular = state / "regular"
    regular.write_text("preserve this")
    checks, dumps = {}, {}

    def capture(parameters=(), user=USER):
        path = query(PATH, parameters) if parameters else PATH
        return probe(port, "POST", path, user, password=PASSWORD)

    def verify_dump(label, response, target):
        if response["status"] != 200 or response["media_type"] != "application/json":
            raise AssertionError(f"{label}: {response}")
        body = response["body"]
        memory = body["memory"]
        if set(body) != {"path", "pid", "memory"} or body["pid"] != pid or set(memory) != COUNTERS:
            raise AssertionError(f"Wrong process or response shape: {body}")
        if not all(isinstance(n, (int, float)) and math.isfinite(n) and n >= 0 for n in memory.values()):
            raise AssertionError(f"Invalid memory counters: {memory}")
        if min(memory[key] for key in ("rss", "heapTotal", "heapUsed")) <= 0:
            raise AssertionError("Missing live memory counters")
        file = Path(body["path"])
        suffix = ".heapsnapshot" if stock else ".heapdump"
        info = file.stat()
        if file.parent != target or not file.name.startswith(f"heap-{pid}-") or file.suffix != suffix:
            raise AssertionError(f"{label} wrote outside the requested directory or used the wrong format")
        if not file.is_file() or S_IMODE(info.st_mode) != 0o600 or info.st_size == 0:
            raise AssertionError(f"{label} did not return a private file with contents")
        with file.open("rb") as stream:
            if stock:
                dump = json.load(stream)
                if dump["snapshot"]["node_count"] <= 0 or not all(dump[k] for k in ("nodes", "edges", "strings")):
                    raise AssertionError("Missing stock heap graph")
            else:
                if stream.readline(32) != b"go1.7 heap dump\n" or stream.read(1) != b"\x06":
                    raise AssertionError("Missing native Go heap header and parameters")
                stream.seek(-1, 2)
                if stream.read(1) != b"\x00":
                    raise AssertionError("Missing native Go heap terminator")
        checks[label] = {"status": 200, "pid_matches": True, "mode": "0600", "complete_runtime_dump": True}
        dumps[label] = {"bytes": info.st_size, "memory": memory}
        return file

    with server(daemon, state, state, env) as (port, pid, _):
        invalid = (
            ("anonymous", 401, [("directory", str(directory))], None),
            ("relative", 400, [("directory", "relative/path")], USER),
            ("empty", 400, [("directory", "")], USER),
            ("repeated", 400, [("directory", str(directory)), ("directory", str(default))], USER),
        )
        for label, status, parameters, user in invalid:
            response = capture(parameters, user)
            if response["status"] != status or response["media_type"] != "application/json":
                raise AssertionError(f"{label}: {response}")
            checks[label] = response
        if directory.parent.exists():
            raise AssertionError("A rejected request wrote into the requested path")

        blocked = regular / "child"
        response = capture([("directory", str(blocked))])
        failure = response.get("body", {})
        if (response["status"] != 500 or response["media_type"] != "application/json"
                or failure.get("_tag") != "UnknownError" or not re.fullmatch(r"err_[\da-f]{8}", failure.get("ref", ""))
                or not failure.get("message", "").startswith("Failed to write heap snapshot: ")
                or str(regular) not in failure["message"] or regular.read_text() != "preserve this"):
            raise AssertionError(f"Filesystem failure was mishandled: {response}")
        checks["write failure"] = {"status": 500, "tag": failure["_tag"], "ref": True, "original_file_intact": True}

        verify_dump("default after failure", capture(), default)
        parameters = [("directory", str(directory) + "/")]
        with ThreadPoolExecutor(max_workers=2) as pool:
            a, b = (pool.submit(capture, parameters) for _ in range(2))
            first = verify_dump("explicit directory", a.result(), directory)
            second = verify_dump("concurrent capture", b.result(), directory)
        if first == second or set(directory.iterdir()) != {first, second}:
            raise AssertionError("Concurrent captures did not leave two distinct files")
        checks["unique paths"] = True

    return {**daemon.evidence(), "checks": checks, "format": "V8 heap snapshot" if stock else "Go heap dump", "dumps": dumps}


if __name__ == "__main__":
    pair_checks(exercise, "V2 daemon heap capture", __doc__)
