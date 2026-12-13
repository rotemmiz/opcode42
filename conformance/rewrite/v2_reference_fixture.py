#!/usr/bin/env python3
"""Pair V2 reference configuration, Git materialization, and plugin transforms."""

import argparse
from contextlib import ExitStack
import json
from pathlib import Path
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import PASSWORD, USER, git, server
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream


ROUTE = "/api/reference"
UPDATED = "reference.updated"
PLUGIN = Path(__file__).resolve().parent / "fixtures" / "plugin-reference"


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

    def write_config(path, references, **more):
        staged = path.with_suffix(".staged")
        staged.write_text(json.dumps({"references": references, **more}))
        staged.replace(path)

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

    with server(daemon, state, main, env) as (port, _, _):
        catalog("restart", main, expected)
        for item in expected[-2:]:
            require((Path(item["path"]) / "fixture.txt").is_file(), f"Lost cached reference on restart: {item['name']}")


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
