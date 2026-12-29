#!/usr/bin/env python3
"""Compare V2 Git metadata with the pinned OpenCode release."""

import argparse
import http.client
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from capture import normalize, probe
from released_process_fixture import isolated_environment
from released_server_transport_fixture import require_identity
from v2_bootstrap_fixture import CHALLENGE, DIRECTORY, PASSWORD, UNAUTHORIZED, USER, git, server
from v2_daemon import select_daemon


ROUTES = {"info": "/api/vcs", "base": "/api/vcs/base", "branches": "/api/vcs/branch"}
DATE = "2020-01-02T03:04:05Z"
MAIN_BRANCH = {"current": "main", "default": "main"}
LINKED_BRANCH = {"current": "Topic/review", "default": "main"}
GIT_INFO = {
    "main": MAIN_BRANCH, "linked": LINKED_BRANCH, "nested": LINKED_BRANCH, "unborn": {"current": "main"},
    "detached": {"default": "main"}, "link alias": LINKED_BRANCH, "no-default": {"current": "special"},
}
EMPTY_INFO = {"branch": {}}
CHOOSE_BASE = {"_tag": "ServiceUnavailableError", "service": "vcs", "message": "Choose a review base"}
FILE_ERROR = {
    "_tag": "UnknownError", "message": "Server failed to handle the request. Check server logs for details.",
    "ref": "<error-reference>",
}


def prepare(state):
    env = isolated_environment(state / "home")
    env.update({
        "GIT_CONFIG_NOSYSTEM": "1", "GIT_AUTHOR_NAME": "VCS Fixture", "GIT_COMMITTER_NAME": "VCS Fixture",
        "GIT_AUTHOR_EMAIL": "fixture@example.invalid", "GIT_COMMITTER_EMAIL": "fixture@example.invalid",
        "GIT_AUTHOR_DATE": DATE, "GIT_COMMITTER_DATE": DATE,
    })
    main = state / "main project"
    main.mkdir()
    git(main, env, "init", "--quiet", "--object-format=sha1", "-b", "main")
    git(main, env, "config", "init.defaultBranch", "main")
    (main / "tracked.txt").write_text("metadata fixture\n")
    git(main, env, "add", "tracked.txt")
    git(main, env, "commit", "--quiet", "-m", "wire baseline")
    sha = git(main, env, "rev-parse", "HEAD")
    git(main, env, "branch", "basis", "main")
    git(main, env, "branch", "Topic/Mixed", "main")
    git(main, env, "config", "remote.origin.url", str(state / "unused remote"))
    git(main, env, "update-ref", "refs/remotes/origin/main", sha)
    git(main, env, "update-ref", "refs/remotes/origin/topic/RemoteMixed", sha)
    git(main, env, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
    refs = "".join(f"create refs/heads/paging/{index:03d} {sha}\n" for index in range(110))
    subprocess.run(["git", "update-ref", "--stdin"], input=refs, text=True, cwd=main, env=env, check=True)

    linked = state / "linked worktree λ"
    git(main, env, "worktree", "add", "--quiet", "-b", "Topic/review", str(linked), "basis")
    git(linked, env, "commit", "--quiet", "--allow-empty", "-m", "feature")
    nested = linked / "nested"
    nested.mkdir()
    detached = state / "detached"
    git(main, env, "worktree", "add", "--quiet", "--detach", str(detached), sha)
    alias = state / "alias"
    alias.symlink_to(linked, target_is_directory=True)
    unborn = state / "unborn"
    unborn.mkdir()
    git(unborn, env, "init", "--quiet", "--object-format=sha1", "-b", "main")
    plain = state / "plain"
    plain.mkdir()
    no_default = state / "no-default"
    no_default.mkdir()
    git(no_default, env, "init", "--quiet", "--object-format=sha1", "-b", "special")
    git(no_default, env, "commit", "--quiet", "--allow-empty", "-m", "no main or master")
    return env, {
        "main": main, "linked": linked, "nested": nested, "unborn": unborn, "plain": plain,
        "detached": detached, "link alias": alias, "no-default": no_default,
    }


def collect(daemon, state):
    env, locations = prepare(state)
    records = {}
    mappings = {str(state): "<fixture>", quote(str(state), safe=""): "<fixture>"}

    def record(label, operation, location=None, params=(), *, headers=None, user=USER):
        path = ROUTES[operation]
        fields = ([(DIRECTORY, str(location))] if location is not None else []) + list(params)
        if fields:
            path += "?" + urlencode(fields)
        result = probe(port, "GET", path, user, password=PASSWORD, extra_headers=headers)
        body = result.get("body")
        if isinstance(body, dict) and body.get("_tag") == "UnknownError":
            reference = body.get("ref")
            if isinstance(reference, str) and re.fullmatch(r"err_[0-9a-f]{8}", reference):
                body["ref"] = "<error-reference>"
        records[label] = normalize({"path": path, "request_headers": headers, **result}, mappings)
        return result

    with server(daemon, state, locations["main"], env) as (port, pid, ready):
        if ready["status"] != 200 or not isinstance(ready.get("body"), dict):
            raise RuntimeError("The daemon did not return JSON HTTP 200 from discovery")
        require_identity(ready["body"], pid, daemon.settings["version"], "V2 metadata discovery")

        for name, location in locations.items():
            record(f"{name} / info", "info", location)
            label = f"{name} / warmed info"
            deadline = time.monotonic() + 3
            while True:
                observed = record(label, "info", location)
                body = observed.get("body")
                pending = isinstance(body, dict) and body.get("data") == EMPTY_INFO
                if (daemon.source != "pinned-release" or name not in GIT_INFO or not pending
                        or time.monotonic() >= deadline):
                    break
                time.sleep(0.025)
            record(f"{name} / base", "base", location)
            record(f"{name} / branches", "branches", location)

        linked = locations["linked"]
        for name, params in (
            ("implied limit", []), ("limit one", [("limit", "1")]), ("limit over cap", [("limit", "300")]),
            ("limit zero", [("limit", "0")]), ("limit decimal", [("limit", "1.0")]), ("limit hex", [("limit", "0x2")]),
            ("limit empty", [("limit", "")]), ("limit malformed", [("limit", "x")]),
            ("limit negative", [("limit", "-1")]), ("limit fractional", [("limit", "1.5")]),
            ("limit duplicate", [("limit", "1"), ("limit", "2")]),
            ("search unicode space case", [("search", " \u2002mIxEd ")]),
            ("search scoped slash", [("search", "topic/"), ("limit", "5")]),
            ("search duplicate", [("search", "topic"), ("search", "main")]),
            ("search no match", [("search", "does-not-exist")]),
            ("ignored cursor and offset", [("limit", "3"), ("cursor", "fake"), ("offset", "99")]),
        ):
            record(name, "branches", linked, params)

        missing = state / "missing"
        for location in (missing, locations["main"] / "tracked.txt"):
            for operation in ROUTES:
                record(f"{location.name} / {operation}", operation, location)
        record("default / info", "info")
        record("wrong header loses to query", "info", linked, headers={"X-Opencode-Directory": str(locations["plain"])})
        record("duplicate location picks first", "info", linked, [(DIRECTORY, str(locations["plain"]))])
        record("no-auth beats unknown location", "info", missing, user=None)

        record("quoted Unicode header", "info", headers={"X-Opencode-Directory": quote(str(linked), safe="")})

    return records


def check_oracle(records):
    failures = []

    def expect(label, status, body, **headers):
        observed = {key: value for key, value in records[label].items() if key not in {"path", "request_headers"}}
        if observed != {"status": status, "media_type": "application/json", "body": body, **headers}:
            failures.append(f"{label}: unexpected pinned observation {observed!r}")

    def data(label, directory, value):
        expect(label, 200, {"location": {"directory": f"<fixture>/{directory}"}, "data": value})

    directories = {
        "main": "main project", "linked": "linked worktree λ", "nested": "linked worktree λ/nested", "unborn": "unborn",
        "plain": "plain", "detached": "detached", "link alias": "alias", "no-default": "no-default",
    }
    for name, directory in directories.items():
        info = {"provider": "git", "branch": GIT_INFO[name]} if name in GIT_INFO else EMPTY_INFO
        data(f"{name} / warmed info", directory, info)
    data("main / base", directories["main"], {"name": "main", "ref": "refs/remotes/origin/main", "source": "default"})
    for name in ("linked", "nested", "link alias"):
        data(f"{name} / base", directories[name], {"name": "basis", "ref": "refs/heads/basis", "source": "reflog"})
    for name in ("unborn", "plain"):
        data(f"{name} / base", directories[name], None)
        data(f"{name} / branches", directories[name], [])
    for name in ("detached", "no-default"):
        expect(f"{name} / base", 503, CHOOSE_BASE)
    for operation in ROUTES:
        expect(f"missing / {operation}", 404, {
            "_tag": "LocationNotFoundError", "location": {"directory": "<fixture>/missing"},
            "message": "Location not found: <fixture>/missing",
        })
        expect(f"tracked.txt / {operation}", 500, FILE_ERROR)
    expect("no-auth beats unknown location", 401, UNAUTHORIZED, www_authenticate=CHALLENGE)
    common = ["Topic/Mixed", "Topic/review", "basis", "main", *(f"paging/{index:03d}" for index in range(110))]
    for label, branches in (
        ("implied limit", common[:50]), ("limit over cap", common[:100]), ("limit hex", common[:2]),
        ("limit decimal", common[:1]), ("ignored cursor and offset", common[:3]), ("search no match", []),
        ("search unicode space case", ["Topic/Mixed", "origin/topic/RemoteMixed"]),
        ("search scoped slash", ["Topic/Mixed", "Topic/review", "origin/topic/RemoteMixed"]),
    ):
        data(label, directories["linked"], branches)
    return failures


def compare(oracle, candidate):
    exact = 0
    differences = {}
    failures = []
    cold = {f"{name} / info": f"{name} / warmed info" for name in GIT_INFO}
    for label in sorted(oracle.keys() | candidate.keys()):
        left, right = oracle.get(label), candidate.get(label)
        if left == right:
            exact += 1
            continue
        if warm_label := cold.get(label):
            warm = oracle[warm_label]
            body = warm.get("body")
            if (warm == right == candidate.get(warm_label) and warm["status"] == 200
                    and isinstance(body, dict) and body.get("data") == {
                        "provider": "git", "branch": GIT_INFO[label.removesuffix(" / info")],
                    }
                    and left == {**warm, "body": {**body, "data": EMPTY_INFO}}):
                differences[label] = "The candidate serves the same Git metadata as the warmed oracle on its first read."
                continue
        failures.append(f"{label}: oracle={left!r}, candidate={right!r}")
    return exact, differences, failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True, help="pinned OpenCode executable or platform archive")
    parser.add_argument("--candidate", type=Path, required=True, help="native V2 executable")
    parser.add_argument("--candidate-config", type=Path, required=True, help="native daemon launch settings")
    parser.add_argument("--output", type=Path, required=True, help="write paired observations and failures")
    args = parser.parse_args()
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-vcs-metadata-") as scratch:
        root = Path(scratch).resolve()
        for label, binary, config in (("oracle", args.oracle, None), ("candidate", args.candidate, args.candidate_config)):
            try:
                daemon = select_daemon(binary, config, root)
                results[label] = {**daemon.evidence(), "observations": collect(daemon, root / label)}
            except (ValueError, RuntimeError, OSError, http.client.HTTPException, subprocess.CalledProcessError) as error:
                failures.append(f"{label}: {normalize(str(error), {str(root): '<fixture>'})}")

    exact, differences = 0, {}
    if not failures:
        oracle = results["oracle"]["observations"]
        candidate = results["candidate"]["observations"]
        failures.extend(check_oracle(oracle))
        exact, differences, mismatches = compare(oracle, candidate)
        failures.extend(mismatches)
    evidence = {**results, "exact_matches": exact, "timing_differences": differences, "failures": failures}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(evidence, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 Git metadata passed {exact + len(differences)} paired probes "
          f"({exact} exact, {len(differences)} timing). Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
