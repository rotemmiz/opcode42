#!/usr/bin/env python3
"""Capture the TUI bootstrap contract from a checksum-pinned local OpenCode release."""

import argparse
import json
import os
from pathlib import Path
import platform
import subprocess
import sys
import tempfile
from urllib.parse import quote_plus, urlencode

sys.dont_write_bytecode = True
from capture import PASSWORD, ROOT, install_binary, probe, sha256
from v2_daemon import ORACLE
sys.path.insert(0, str(ROOT.parents[1] / "android" / "e2e"))
from v2_fixture import seed_decisions, server
from v2_scripted_model import scripted_model

SOURCE = "ses_tui_source"
RECENT = "ses_tui_recent"
CHILD = "ses_tui_child"
ARCHIVED = "ses_tui_archived"
BASE_TIME = 1730000000000
WORKSPACE = "/fixture/TUI project λ"
DIRECTORY = WORKSPACE + "/nested scope + λ"
TOKENS = {"input": 12, "output": 4, "reasoning": 1, "cache": {"read": 0, "write": 0}}
MODEL = {"providerID": "fixture", "id": "tui-bootstrap", "variant": "fixture-variant"}
TEXTS = ["First fixture prompt", "First fixture reply", "Second fixture prompt", "Second fixture reply"]


def terminal_badge(settings):
    return f"V2 · {settings['version']}"


def terminal_evidence(daemon, executable):
    return {**daemon.evidence(), "executable_sha256": sha256(executable)}


def seed_transcript(project_id, directory):
    messages = []
    for index, text in enumerate(TEXTS, 1):
        timestamp = BASE_TIME + index
        message = {"id": f"msg_tui_source_{index:02d}", "time": {"created": timestamp}}
        if index % 2:
            message.update(type="user", text=text)
        else:
            message["time"]["completed"] = timestamp
            message.update(
                type="assistant", agent="build", model=MODEL, cost=0, tokens=TOKENS, finish="stop",
                content=[{"type": "reasoning", "text": "Fixture reasoning"}, {"type": "text", "text": text}],
            )
        messages.append(message)
    return {
        "info": {
            "id": SOURCE, "projectID": project_id, "title": "TUI transcript fixture",
            "location": {"directory": directory}, "cost": 0, "tokens": TOKENS,
            "time": {"created": BASE_TIME, "updated": BASE_TIME + 4},
            "agent": "build", "model": MODEL,
        },
        "messages": messages,
    }


def normalize(probes, replacements):
    """Keep scalar types and references stable while redacting per-run values."""
    time_keys = {"created", "updated", "archived", "completed", "viewed", "idle", "busy"}
    times = set()

    def walk(value, on_scalar, key=""):
        if isinstance(value, dict):
            return {k: walk(v, on_scalar, k) for k, v in value.items()}
        if isinstance(value, list):
            return [walk(v, on_scalar, key) for v in value]
        return on_scalar(value, key)

    def register(value, key):
        if key in time_keys and isinstance(value, (int, float)) and value > BASE_TIME + 10:
            times.add(value)
        return value

    walk(probes, register)
    stable_times = {value: BASE_TIME + 100 + i for i, value in enumerate(sorted(times))}
    variants = {quote_plus(a): quote_plus(b) for a, b in replacements.items()}
    variants.update(replacements)
    redactions = sorted(variants.items(), key=lambda item: -len(item[0]))

    def redact(value, key):
        if isinstance(value, str):
            for raw, stable in redactions:
                value = value.replace(raw, stable)
        elif key in time_keys and isinstance(value, (int, float)):
            value = stable_times.get(value, value)
        return value

    return walk(probes, redact)


def capture(port, directory):
    probes = []

    def record(name, path, *, method="GET", body=None, status=200, user="opencode", stream=False):
        reply = probe(port, method, path, user, body, stream)
        media = "text/event-stream" if stream else "application/json"
        if reply["status"] != status or reply["media_type"] != media:
            raise RuntimeError(f"{name}: expected {status} {media}, received {reply}")
        row = {"name": name, "method": method, "path": path}
        if body is not None:
            row["request_body"] = body
        probes.append({**row, **reply})
        return reply.get("event") if stream else reply.get("body")

    def query(path, **params):
        return f"{path}?{urlencode(params)}"

    def detail(id):
        return f"/api/session/{id}"

    def ids(page):
        return [entry["id"] for entry in page["data"]]

    def texts(page):
        return [
            row["text"] if row["type"] == "user" else next(
                part["text"] for part in row["content"] if part["type"] == "text"
            )
            for row in page["data"]
        ]

    info = record("discovery", "/api/info")
    record("unauthorized", "/api/info", status=401, user=None)
    event = record("event-connected", "/api/event", stream=True)
    assert info["version"] == "2.4.5" and event["type"] == "server.connected"

    location_path = query("/api/location", **{"location[directory]": str(directory)})
    location = record("resolve-location", location_path)
    project = location["project"]
    assert Path(location["directory"]) == directory
    assert Path(project["canonical"]) == Path(project["directory"]) == directory.parent
    seed = seed_transcript(project["id"], str(directory))
    endpoint = "/api/experimental/session/import"
    assert probe(port, "POST", endpoint, "opencode", seed)["status"] == 200
    recent = dict(seed["info"], id=RECENT, title="Latest eligible root", time={
        "created": BASE_TIME + 8, "updated": BASE_TIME + 9,
    })
    assert probe(port, "POST", endpoint, "opencode", {"info": recent, "messages": []})["status"] == 200
    child = {"id": CHILD, "title": "Newer child", "parentID": RECENT}
    assert probe(port, "POST", "/api/session", "opencode", child)["status"] == 200
    archived = {"id": ARCHIVED, "title": "Newer archived root", "location": location_ref(location)}
    assert probe(port, "POST", "/api/session", "opencode", archived)["status"] == 200
    assert probe(port, "PATCH", detail(ARCHIVED), "opencode", {"archived": True})["status"] == 204

    scope = {"limit": 2, "order": "desc", "directory": str(directory)}
    first = record("session-list-first", query("/api/session", **scope))
    session_next = first["cursor"]["next"]
    second = record("session-list-next", query("/api/session", cursor=session_next))
    assert set(ids(first)) == {CHILD, ARCHIVED}
    excluded = {row["id"]: row for row in first["data"]}
    assert excluded[CHILD]["parentID"] == RECENT and excluded[ARCHIVED]["time"]["archived"]
    assert ids(second) == [RECENT, SOURCE]
    continued = record("continue-root", query(
        "/api/session", **dict(scope, parentID="null", archived="false", limit=1),
    ))
    assert ids(continued) == [RECENT]
    explicit = record("session-detail", detail(SOURCE))
    assert explicit["data"]["id"] == SOURCE and explicit["data"]["location"] == location_ref(location)

    history = detail(SOURCE) + "/message"
    recent_history = record("history-first", query(history, limit=2, order="desc"))
    history_next = recent_history["cursor"]["next"]
    older_history = record("history-next", query(history, cursor=history_next))
    observed = texts(recent_history) + texts(older_history)
    assert len(ids(recent_history)) == len(ids(older_history)) == 2
    assert observed == list(reversed(TEXTS)), (ids(recent_history), ids(older_history), observed)

    replacements = {
        str(directory): DIRECTORY,
        str(directory.parent): WORKSPACE,
        project["id"]: "tui_fixture_project",
        str(info["paths"]["tmp"]): "/fixture/server-tmp",
        event["id"]: "evt_tui_connected",
        event["data"]["stream"]: "stream_tui_bootstrap",
    }
    replacements.update({url: "http://127.0.0.1:4096" for url in info["urls"]})
    info["pid"] = 4242
    if info.get("hostname"):
        info["hostname"] = "fixture-host"

    source_ids = {message["id"] for message in seed["messages"]}
    for label, body, expected in (
        ("full", {}, TEXTS),
        ("anchored", {"before": seed["messages"][2]["id"]}, TEXTS[:2]),
    ):
        fork = record(label + "-fork", detail(SOURCE) + "/fork", method="POST", body=body)["data"]
        fork_id = fork["id"]
        assert fork_id != SOURCE
        durable = record(label + "-fork-detail", detail(fork_id))["data"]
        for key in ("id", "title", "location", "projectID", "fork"):
            assert durable.get(key) == fork.get(key), (label, key, durable.get(key), fork.get(key))
        fork_history = record(label + "-fork-history", detail(fork_id) + "/message")
        assert texts(fork_history) == list(reversed(expected)), (label, ids(fork_history), texts(fork_history))
        replacements[fork_id] = f"ses_tui_{label}_fork"
        assert source_ids.isdisjoint(ids(fork_history)), label
        for index, row in enumerate(reversed(fork_history["data"]), 1):
            replacements[row["id"]] = f"msg_tui_{label}_fork_{index:02d}"

    # Cursors encode per-run IDs, directories, and timestamps. Preserve reuse between rows.
    cursor_names = {}
    for row in probes:
        body = row.get("body")
        if isinstance(body, dict):
            for direction, cursor in body.get("cursor", {}).items():
                if cursor and cursor not in cursor_names:
                    cursor_names[cursor] = f"cursor_{row['name'].replace('-', '_')}_{direction}"
    replacements.update(cursor_names)
    return normalize(probes, replacements)


def location_ref(location):
    return {"directory": location["directory"]}


def go_live_check(test, port, directory):
    env = dict(os.environ, OPCODE42_TUI_FIXTURE_URL=f"http://127.0.0.1:{port}",
               OPCODE42_TUI_FIXTURE_DIRECTORY=str(directory), OPCODE42_TUI_FIXTURE_PASSWORD=PASSWORD)
    subprocess.run(["go", "test", "./internal/tui", "-run", f"^{test}$", "-count=1", "-v"],
                   cwd=ROOT.parents[1], env=env, check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("oracle_file", type=Path, help="pinned release archive or executable")
    parser.add_argument("output", type=Path)
    parser.add_argument("--check-tui-sdk", action="store_true", help="also replay startup through the Go TUI adapter")
    args = parser.parse_args()
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    machine = {"x86_64": "x64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no release archive is pinned for {host}")
    source = args.oracle_file.resolve(strict=True)

    def nested_workspace(workspace, _env):
        directory = workspace / "nested scope + λ"
        directory.mkdir()
        return directory

    with tempfile.TemporaryDirectory(prefix="opcode42-tui-bootstrap-") as temp:
        state = Path(temp).resolve()
        binary = source if sha256(source) == metadata.get("binary_sha256") else install_binary(source, metadata, state)
        with server(binary, oracle["capture"], state / "daemon", state / "daemon.log",
                    "TUI project λ", prepare=nested_workspace) as (port, directory, _env):
            result = {
                "oracle": ORACLE,
                "provenance": {"platform": host, "binary_sha256": sha256(binary)},
                "probes": capture(port, directory),
            }
            if args.check_tui_sdk:
                go_live_check("TestNativeStartupAgainstReleasedServer", port, directory)
                go_live_check("TestNativePTYAgainstReleasedServer", port, directory)
        if args.check_tui_sdk:
            decisions = json.loads((ROOT / "fixtures" / "android-interactions-v2.4.5.json").read_bytes())
            records = {row["name"]: row for row in decisions["http"]}
            with server(binary, oracle["capture"], state / "decisions-daemon", state / "decisions-daemon.log",
                        "TUI decisions",) as (port, directory, _env):
                seed_decisions(port, directory, records, False)
                go_live_check("TestNativeDecisionOwnershipAgainstReleasedServer", port, directory)
            with scripted_model(state / "provider", state / "provider.log", chunk_delays_ms=[30, 40, 50]) as model:
                with server(binary, oracle["capture"], state / "scripted-daemon", state / "scripted-daemon.log",
                            "TUI scripted project", model_config=model) as (port, directory, _env):
                    go_live_check("TestNativePromptStreamingAgainstReleasedServer", port, directory)
    args.output.write_text(json.dumps(result, indent=2, ensure_ascii=False) + "\n")


if __name__ == "__main__":
    main()
