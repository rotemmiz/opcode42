#!/usr/bin/env python3
"""Pair V2 reference configuration, Git materialization, and plugin transforms."""

import argparse
from contextlib import ExitStack
from hashlib import sha256
import json
from pathlib import Path
import re
import sys
import tempfile
from threading import Event
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, git, initialize_repository, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream
from v2_instruction_fixture import message_text, provider


ROUTE = "/api/reference"
UPDATED = "reference.updated"
PLUGIN = Path(__file__).resolve().parent / "fixtures" / "plugin-reference"
GUIDANCE = "core/reference-guidance"
INSTRUCTIONS_UPDATED = "session.instructions.updated"


def write_config(path, references, **more):
    staged = path.with_suffix(".staged")
    staged.write_text(json.dumps({"references": references, **more}))
    staged.replace(path)


def exercise(daemon, state, report, plugin_host):
    env = isolated_environment(state / "home")
    env.update(GIT_CONFIG_NOSYSTEM="1", GIT_ALLOW_PROTOCOL="file")
    if daemon.source == "candidate-executable":
        env["OPCODE42_V2_PLUGIN_HOST"] = str(plugin_host)

    def mkdir(path):
        path.mkdir(parents=True)
        return path

    main = mkdir(state / "workspace")
    neighbor = mkdir(state / "neighbor")
    plugin = mkdir(state / "plugin-probe")
    source = mkdir(state / "repository-source")
    global_config = mkdir(Path(env["XDG_CONFIG_HOME"]) / "opencode")
    cache = Path(env["XDG_DATA_HOME"]) / "opencode" / "repos"
    remote = "https://reference-fixture.invalid/team/source.git"

    def commit(value):
        (source / "fixture.txt").write_text(value)
        git(source, env, "add", "fixture.txt")
        git(source, env, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
            "-c", "commit.gpgsign=false", "commit", "-qm", "reference")

    git(source, env, "init", "-qb", "main")
    commit("main fixture\n")
    git(source, env, "checkout", "-qb", "feature/topic")
    commit("feature fixture\n")
    git(source, env, "checkout", "-q", "main")
    git(state, env, "config", "--global", f"url.{source.as_uri()}.insteadOf", remote)

    write_config(global_config / "opencode.json", {"z-first": "./shared", "override": "./old", "2": "./two", "1": "./one"})
    configured = {
        "override": {"path": "./guides", "description": "Local guide", "hidden": True},
        "missing": "./missing", "home": "~/other", "bad alias": "./ignored",
        "git-main": {"repository": remote, "hidden": False},
        "git-feature": {"repository": remote, "branch": "feature/topic"},
        "bad-branch": {"repository": remote, "branch": "bad~branch"},
        "local-git": {"repository": source.as_uri()},
    }
    write_config(main / "opencode.json", configured)
    write_config(plugin / "opencode.json", {"replace-me": "./old"},
                 plugins=[{"package": str(PLUGIN), "options": {"path": str(plugin / "provided")}}])

    def local(name, path, **metadata):
        return {"name": name, "path": str(path), "source": {"type": "local", "path": str(path)}, **metadata}

    def remote_row(name, suffix, **source_options):
        return {"name": name, "path": str(cache / ("reference-fixture.invalid/team/source" + suffix)),
                "source": {"type": "git", "repository": remote, **source_options}}

    common = [local("1", global_config / "one"), local("2", global_config / "two"),
              local("z-first", global_config / "shared"), local("override", global_config / "old")]
    expected = [*common[:-1], local("override", main / "guides", description="Local guide", hidden=True),
                local("missing", main / "missing"), local("home", Path(env["HOME"]) / "other"),
                {**remote_row("git-main", ""), "hidden": False},
                remote_row("git-feature", "@feature%2Ftopic", branch="feature/topic")]
    checks = report["checks"] = {}

    def call(method, path, directory=None, body=None, user=USER):
        if directory is not None:
            path += "?" + urlencode({"location[directory]": str(directory)})
        return probe(port, method, path, user, body, password=PASSWORD)

    def check(label, response, status, body=None):
        require(response["status"] == status and (body is None or response.get("body") == body), f"{label}: {response!r}")
        checks[label] = normalize(response, {str(state): "<fixture>"})

    def catalog(label, path, rows):
        expected_body = {"location": {"directory": str(path)}, "data": rows}
        actual = None

        def ready():
            nonlocal actual
            actual = call("GET", ROUTE, path)
            return actual if actual.get("body") == expected_body else None

        try:
            check(label, until(ready, f"reference catalog for {label}"), 200, expected_body)
        except RuntimeError as error:
            raise ValueError(f"{label}: expected {expected_body!r}, received {actual!r}") from error

    def updated(label, directory):
        deadline = time.monotonic() + 8
        for _ in range(48):
            event = stream.frame(deadline)
            if event is not None and event.get("location") == {"directory": str(directory)}:
                require(event["type"] == UPDATED and event["data"] == {} and "durable" not in event,
                        f"{label}: invalid reference event {event!r}")
                checks[label] = normalize({k: event[k] for k in ("type", "location", "data")}, {str(state): "<fixture>"})
                return
        raise ValueError(f"{label}: missing location reference update")

    with server(daemon, state, main, env) as (port, _, _), ExitStack() as stack:
        stream = Stream(stack, port, "reference updates", query=f"types={UPDATED}")
        check("authentication", call("GET", ROUTE, state / "absent", user=None), 401)
        check("unknown-location", call("GET", ROUTE, state / "absent"), 404)
        check("invalid-location", call("GET", ROUTE + "?location=invalid"), 400,
              {"_tag": "InvalidRequestError", "message": 'Expected object\n  at ["location"]', "kind": "Query"})
        catalog("configured-order", main, expected)
        updated("configured-event", main)
        catalog("neighbor-scope", neighbor, common)
        for item, content in zip(expected[-2:], ("main fixture\n", "feature fixture\n")):
            file = Path(item["path"]) / "fixture.txt"
            until(file.is_file, f"local Git materialization for {item['name']}")
            require(file.read_text() == content, f"Wrong ref at {file}")
            checks[item["name"] + "-materialized"] = content

        write_config(main / "opencode.json", {**configured, "override": "./reloaded"})
        expected[len(common) - 1] = local("override", main / "reloaded")
        catalog("watched-config", main, expected)
        updated("watched-event", main)
        plugin_config = [*common, local("replace-me", plugin / "old")]
        catalog("plugin-transform", plugin, [local("plugin", plugin / "provided", description="Initial"), *plugin_config])
        rpc = "/api/rpc/opcode42-reference-fixture/"
        check("reload-rpc", call("POST", rpc + "refresh", plugin, {"input": {}}), 200, {"output": {}})
        catalog("plugin-reloaded", plugin, [local("plugin", plugin / "provided", description="Reloaded"), *plugin_config])
        check("dispose-rpc", call("POST", rpc + "dispose", plugin, {"input": {}}), 200, {"output": {}})
        catalog("plugin-disposed", plugin, plugin_config)

        package = mkdir(state / "stable-package")
        (package / "package.json").write_text((PLUGIN / "package.json").read_text())
        (package / "server.js").write_text(
            f'import original from {json.dumps((PLUGIN / "server.js").as_uri())};\n'
            'export default { ...original, id: "opcode42-reference-stable" };\n'
        )
        stable = {"package": str(package), "options": {
            "name": "stable", "rpcID": "opcode42-reference-stable", "path": str(plugin / "stable")}}

        def configure(local_path, target=None):
            plugins = [stable]
            if target is not None:
                plugins.append({"package": str(PLUGIN), "options": {"path": str(plugin / target)}})
            write_config(plugin / "opencode.json", {"replace-me": "./" + local_path}, plugins=plugins)
            return [*common, local("replace-me", plugin / local_path)]

        plugin_config = configure("watch-start", "revision-one")
        stable_row = local("stable", plugin / "stable", description="Initial")
        changed_row = local("plugin", plugin / "revision-one", description="Initial")
        catalog("plugin-watch-add", plugin, [stable_row, changed_row, *plugin_config])
        stable_rpc = "/api/rpc/opcode42-reference-stable/refresh"
        check("stable-rpc-refresh", call("POST", stable_rpc, plugin, {"input": {}}), 200, {"output": {}})
        stable_row["description"] = "Reloaded"
        plugin_config = configure("unrelated-edit", "revision-one")
        catalog("watch-unrelated-edit-preserves-state", plugin, [stable_row, changed_row, *plugin_config])
        plugin_config = configure("options-edit", "revision-two")
        changed_row = local("plugin", plugin / "revision-two", description="Initial")
        catalog("watch-replaces-changed-worker-only", plugin, [stable_row, changed_row, *plugin_config])
        plugin_config = configure("removed")
        catalog("watch-plugin-removed", plugin, [stable_row, *plugin_config])
        check("watch-removed-rpc", call("POST", rpc + "refresh", plugin, {"input": {}}), 400)
        plugin_config = configure("restored", "revision-three")
        changed_row = local("plugin", plugin / "revision-three", description="Initial")
        catalog("watch-plugin-restored", plugin, [stable_row, changed_row, *plugin_config])

        neighbor_plugin = {"package": str(PLUGIN), "options": {"path": str(neighbor / "provided")}}
        write_config(neighbor / "opencode.json", {}, plugins=[neighbor_plugin])
        catalog("watch-first-plugin-in-active-location", neighbor,
                [local("plugin", neighbor / "provided", description="Initial"), *common])
        write_config(neighbor / "opencode.json", {})
        catalog("watch-last-plugin-removed", neighbor, common)
        catalog("watch-other-location-unchanged", plugin, [stable_row, changed_row, *plugin_config])

    with server(daemon, state, main, env) as (port, _, _):
        catalog("restart", main, expected)
        for item in expected[-2:]:
            require((Path(item["path"]) / "fixture.txt").is_file(), f"Lost cached reference on restart: {item['name']}")


def exercise_guidance(daemon, state, checks, plugin_host):
    state.mkdir()
    env = isolated_environment(state / "home")
    if daemon.source == "candidate-executable":
        env["OPCODE42_V2_PLUGIN_HOST"] = str(plugin_host)
    workspace = state / "workspace"
    initialize_repository(workspace, env)
    config_path = workspace / "opencode.json"
    for name in ("guide", "support", "provided"):
        (workspace / name).mkdir()
    guide = {"path": "./guide", "description": "Fixture guide", "hidden": True}
    settings = {"Zoo": guide, "undocumented": "./support"}
    plugin = {"package": str(PLUGIN), "options": {"path": str(workspace / "provided")}}
    write_config(config_path, settings, plugins=[plugin])
    sid = "ses_reference_guidance_fixture"
    session = "/api/session/" + sid
    turns = []

    def call(method, route, body=None, status=200):
        response = probe(port, method, route, USER, body, password=PASSWORD)
        require(response["status"] == status, f"{route}: HTTP {response['status']} expected {status}: {response!r}")
        return response.get("body")

    def wait_for_catalog(expected):
        def summary():
            return {row["name"]: row["description"] for row in call("GET", ROUTE)["data"] if "description" in row}

        until(lambda: summary() == expected, f"reference guidance catalog {expected!r}")

    def notices():
        return [{key: item[key] for key in ("text", "description", "metadata")}
                for item in call("GET", session + "/message?order=asc")["data"]
                if GUIDANCE in item.get("metadata", {}).get("instructionSources", [])]

    def request_view():
        pattern = r"Project references provide[^\n]*\n<available_references>.*?</available_references>|<system-update>.*?</system-update>"
        return [[item["role"], block] for item in requests[-1]["messages"]
                for block in re.findall(pattern, message_text(item), re.S) if "reference" in block.lower()]

    def next_event(feed):
        deadline = time.monotonic() + 8
        while True:
            event = feed.frame(deadline)
            if event is not None:
                return event

    def turn(label, expected_rows=None, text_fragment=None):
        start = len(requests)
        prompt = "Automatic compaction seed. " if label == "cold" else ""
        call("POST", session + "/prompt", {"text": prompt + f"Reference guidance {label}."})
        call("POST", "/api/experimental/session/" + sid + "/wait", status=204)
        require(len(requests) == start + 1, f"{label}: expected one model request")
        history = notices()
        view = request_view()
        digest = None
        if expected_rows is not None:
            event = next_event(stream)
            rows = [dict(name=name, path=str(workspace / path), description=description)
                    for name, path, description in expected_rows]
            digest = sha256(json.dumps(rows, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()).hexdigest()
            delta = event["data"]["delta"]
            require(event["type"] == INSTRUCTIONS_UPDATED and event["durable"]["aggregateID"] == sid
                    and event["location"] == {"directory": str(workspace)} and delta.get(GUIDANCE) == (digest if rows else "removed"),
                    f"{label}: wrong guidance update {event!r}")
            if text_fragment is None:
                require(event.get("metadata") == {"instructions": {"initial": True}} and not history,
                        f"{label}: first observation must be a baseline")
            else:
                text = event["data"]["text"]
                require(text_fragment in text and history[-1] == {
                    "description": "Instructions updated: " + GUIDANCE, "text": text,
                    "metadata": {"notice": "instructions", "instructionSources": [GUIDANCE]},
                }, f"{label}: wrong guidance notice: {history!r}")
                escaped = text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
                require(["user", "<system-update>\n" + escaped + "\n</system-update>"] in view,
                        f"{label}: model omitted the notice")
        turns.append((view, history))
        checks["guidance-" + label] = normalize({"model": view, "history": history}, {str(state): "<fixture>"})
        return digest

    with provider(*(Event() for _ in range(4))) as (model, requests, _):
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(model)
        with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
            stream = Stream(stack, port, "reference instruction updates", query=f"types={INSTRUCTIONS_UPDATED}")
            call("POST", "/api/session", {"id": sid, "title": "Reference guidance fixture"})
            turn("cold", [("plugin", "provided", "Initial"), ("Zoo", "guide", "Fixture guide")])
            initial = turns[-1][0]
            require(len(initial) == 1 and initial[0][0] == "system" and "undocumented" not in initial[0][1]
                    and initial[0][1].index("<name>plugin</name>") < initial[0][1].index("<name>Zoo</name>"),
                    f"wrong initial guidance {initial!r}")
            settings = {"Zoo": {**guide, "description": "Guide & setup"},
                        "alpha": {"path": "./support", "description": "Support"}}
            write_config(config_path, settings, plugins=[plugin])
            wait_for_catalog({"alpha": "Support", "plugin": "Initial", "Zoo": "Guide & setup"})
            call("POST", session + "/generate", {"prompt": "Preview reference guidance."})
            preview = request_view()
            require(any("Guide &amp; setup" in block and "New project references" in block for _, block in preview)
                    and not notices(), "buffered generation failed to preview the unpublished guidance change")
            checks["guidance-preview"] = normalize(preview, {str(state): "<fixture>"})
            turn("added-and-changed", [("alpha", "support", "Support"), ("plugin", "provided", "Initial"),
                                       ("Zoo", "guide", "Guide & setup")], "Each entry replaces")
            call("POST", "/api/rpc/opcode42-reference-fixture/dispose", {"input": {}})
            write_config(config_path, {"alpha": settings["alpha"]})
            wait_for_catalog({"alpha": "Support"})
            turn("some-removed", [("alpha", "support", "Support")], "must not be used: plugin, Zoo.")

        with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
            stream = Stream(stack, port, "reference instruction updates after restart", query=f"types={INSTRUCTIONS_UPDATED}")
            turn("unchanged-after-restart")
            require(turns[-1] == turns[-2], "restart changed the model's guidance or repeated a notice")
            write_config(config_path, {})
            wait_for_catalog({})
            turn("all-removed", [], "Do not use previously listed references.")
            write_config(config_path, {"Zoo": guide})
            wait_for_catalog({"Zoo": "Fixture guide"})
            digest = turn("restored", [("Zoo", "guide", "Fixture guide")], "<available_references>")
            fork_stream = Stream(stack, port, "forked reference instructions", query="types=session.forked")
            child = call("POST", session + "/fork", {})["data"]["id"]
            fork = next_event(fork_stream)
            require(fork["durable"]["aggregateID"] == child and fork["data"]["instructions"].get(GUIDANCE) == digest,
                    f"fork lost the observed guidance hash: {fork!r}")
            call("POST", "/api/session/" + child + "/generate", {"prompt": "Preview references in the fork."})
            view = request_view()
            require(view and view[0][0] == "system" and "<name>Zoo</name>" in view[0][1] and "<name>plugin</name>" not in view[0][1]
                    and view[1:] == turns[-1][0][1:], f"wrong fork baseline or inherited notices {view!r}")
            checks["guidance-fork"] = normalize(view, {str(state): "<fixture>"})
            call("POST", session + "/compact", {})
            call("POST", "/api/experimental/session/" + sid + "/wait", status=204)
            records = call("GET", session + "/message?order=asc")["data"]
            require(any(row["type"] == "compaction" and row.get("status") == "completed" for row in records),
                    "manual compaction did not complete")
            turn("after-compaction")
            require(turns[-1][0] and turns[-1][0][0] == view[0], "compaction lost the current reference baseline")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--candidate-config", type=Path, required=True)
    parser.add_argument("--plugin-host", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    report, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-reference-pair-") as directory:
        root = Path(directory).resolve()
        for label, binary, settings in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            daemon = select_daemon(binary, settings, root)
            state = root / label
            state.mkdir()
            report[label] = daemon.evidence()
            try:
                exercise(daemon, state, report[label], args.plugin_host.resolve())
                exercise_guidance(daemon, state / "guidance", report[label]["checks"], args.plugin_host.resolve())
            except (OSError, ValueError, RuntimeError, KeyError) as error:
                failures.append(f"{label}: {error}")
    if not failures:
        left, right = (report[label]["checks"] for label in ("oracle", "candidate"))
        failures.extend(label for label in sorted(left.keys() | right.keys()) if left.get(label) != right.get(label))
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**report, "failures": failures}, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 references passed {len(left)} paired checks. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
