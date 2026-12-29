#!/usr/bin/env python3
"""Compare V2 Git status and diff with the pinned OpenCode release."""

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


DATE = "2020-01-02T03:04:05Z"
ROUTES = {"info": "/api/vcs", "status": "/api/vcs/status", "diff": "/api/vcs/diff"}


def prepare(base):
    env = isolated_environment(base / "home")
    env.update({
        "GIT_CONFIG_NOSYSTEM": "1", "GIT_AUTHOR_NAME": "Opcode Fixture", "GIT_COMMITTER_NAME": "Opcode Fixture",
        "GIT_AUTHOR_EMAIL": "fixture@example.invalid", "GIT_COMMITTER_EMAIL": "fixture@example.invalid",
        "GIT_AUTHOR_DATE": DATE, "GIT_COMMITTER_DATE": DATE,
    })
    main = base / "main project"
    main.mkdir()
    git(main, env, "init", "--quiet", "--object-format=sha1", "-b", "main")
    git(main, env, "config", "init.defaultBranch", "main")
    tracked = "".join(f"line {number:02d}\n" for number in range(1, 16))
    files = {
        "tracked.txt": tracked,
        "nested/inside.txt": "old inside\n",
        "delete.txt": "will go\nlast\n",
        "staged.txt": "original\n",
        "old name.txt": "same rename\n",
        ".gitignore": "*.tmp\n",
    }
    for name, content in files.items():
        path = main / name
        path.parent.mkdir(exist_ok=True, parents=True)
        path.write_text(content, encoding="utf-8")
    (main / "binary.dat").write_bytes(b"first\x00second")
    git(main, env, "add", "-A")
    git(main, env, "commit", "--quiet", "-m", "wire baseline")
    sha = git(main, env, "rev-parse", "HEAD")
    git(main, env, "branch", "basis", "main")
    git(main, env, "config", "remote.origin.url", str(base / "never-fetched"))
    git(main, env, "update-ref", "refs/remotes/origin/main", sha)
    git(main, env, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

    linked = base / "linked worktree λ"
    git(main, env, "worktree", "add", "--quiet", "-b", "topic/review", str(linked), "basis")
    (linked / "committed.txt").write_text("committed basis patch\n")
    git(linked, env, "add", "committed.txt")
    git(linked, env, "commit", "--quiet", "-m", "feature")
    (linked / "tracked.txt").write_text(tracked.replace("line 08", "changed line 08"))
    (linked / "nested/inside.txt").write_text("new inside\n")
    (linked / "delete.txt").unlink()
    (linked / "staged.txt").write_text("staged layer\n")
    git(linked, env, "add", "staged.txt")
    (linked / "staged.txt").write_text("staged layer\nunstaged layer\n")
    git(linked, env, "mv", "old name.txt", "new name.txt")
    (linked / "binary.dat").write_bytes(b"new\x00binary")
    (linked / "staged new.txt").write_text("new index\n")
    git(linked, env, "add", "staged new.txt")
    (linked / "fresh/deep").mkdir(parents=True)
    (linked / "fresh/deep/a.txt").write_text("untracked a\n")
    (linked / "fresh/deep/λ.txt").write_text("one\ntwo\n")
    (linked / "a0.untracked").write_text("a\nb\n")
    (linked / "B0.untracked").write_text("upper\n")
    (linked / "nested/new inside.txt").write_text("inside\n")
    (linked / "ignored.tmp").write_text("never reported")
    (linked / "weird\tname.txt").write_text("literal filename\n")
    (linked / "no-final-newline.txt").write_bytes(b"tail")
    (linked / "empty.txt").touch()

    detached = base / "detached"
    git(main, env, "worktree", "add", "--quiet", "--detach", str(detached), sha)
    unborn = base / "unborn"
    unborn.mkdir()
    git(unborn, env, "init", "--quiet", "--object-format=sha1", "-b", "main")
    (unborn / "pending.txt").write_text("unborn index\n")
    git(unborn, env, "add", "pending.txt")
    (unborn / "untracked").mkdir()
    (unborn / "untracked/new.txt").write_text("unborn worktree\n")
    plain = base / "plain"
    plain.mkdir()
    linked_alias = base / "alias"
    linked_alias.symlink_to(linked, target_is_directory=True)
    odd = base / "no-default"
    odd.mkdir()
    git(odd, env, "init", "--quiet", "--object-format=sha1", "-b", "special")
    (odd / "a").write_text("no main or master\n")
    git(odd, env, "add", "a")
    git(odd, env, "commit", "--quiet", "-m", "special root")

    budget = base / "patch budget"
    budget.mkdir()
    git(budget, env, "init", "--quiet", "--object-format=sha1", "-b", "main")
    (budget / "a-large.txt").write_text("before\n")
    (budget / "z-small.txt").write_text("old\n")
    git(budget, env, "add", "-A")
    git(budget, env, "commit", "--quiet", "-m", "budget baseline")
    (budget / "a-large.txt").write_bytes(b"x" * 10_000_000 + b"\n")
    (budget / "z-small.txt").write_text("new\n")
    return env, {
        "main": main, "linked": linked, "nested": linked / "nested", "unborn": unborn, "plain": plain,
        "detached": detached, "link alias": linked_alias, "no-default": odd, "budget": budget,
    }



def collect(daemon, state):
    env, locations = prepare(state)
    records = {}
    mappings = {str(state): "<fixture>", quote(str(state), safe=""): "<fixture>"}

    def observe(op, location=None, params=(), *, headers=None, user=USER):
        fields = ([(DIRECTORY, str(location))] if location is not None else []) + list(params)
        path = ROUTES[op] + ("?" + urlencode(fields) if fields else "")
        result = probe(port, "GET", path, user, password=PASSWORD, extra_headers=headers)
        body = result.get("body")
        if isinstance(body, dict) and body.get("_tag") == "UnknownError":
            reference = body.get("ref")
            if isinstance(reference, str) and re.fullmatch(r"err_[0-9a-f]{8}", reference):
                body["ref"] = "<error-reference>"
        return normalize({"path": path, "request_headers": headers, **result}, mappings)

    def record(label, op, *args, **kwargs):
        records[label] = observe(op, *args, **kwargs)

    def warm_git(name, location):
        deadline = time.monotonic() + 5
        while True:
            result = observe("info", location)
            body = result.get("body")
            data = body.get("data") if isinstance(body, dict) else None
            if result["status"] == 200 and isinstance(data, dict) and data.get("provider") == "git":
                return
            if time.monotonic() >= deadline:
                raise RuntimeError(f"Git provider did not warm for {name}: {result!r}")
            time.sleep(0.025)

    with server(daemon, state, locations["main"], env) as (port, pid, ready):
        if ready["status"] != 200 or not isinstance(ready.get("body"), dict):
            raise RuntimeError("The daemon did not return JSON HTTP 200 from discovery")
        require_identity(ready["body"], pid, daemon.settings["version"], "V2 Git changes discovery")

        for name, location in locations.items():
            if name != "plain":
                warm_git(name, location)
            record(f"{name} / status", "status", location)
            for mode in ("working", "branch", "committed"):
                if name != "budget" or mode == "working":
                    record(f"{name} / {mode}", "diff", location, [("mode", mode)])

        linked = locations["linked"]
        working = [("mode", "working")]
        for name, params in (
            ("mode missing", []), ("mode invalid", [("mode", "staged")]),
            ("mode duplicated", working + [("mode", "branch")]),
            ("base bad", [("mode", "branch"), ("base", "missing-ref")]),
            ("base empty", [("mode", "branch"), ("base", "")]),
            ("base ignored for working", working + [("base", "missing-ref")]),
            ("base basis", [("mode", "branch"), ("base", "basis")]),
            ("explicit base tip", [("mode", "committed"), ("base", "HEAD")]),
            ("base duplicate", working + [("base", "basis"), ("base", "main")]),
            ("context duplicate", working + [("context", "0"), ("context", "1")]),
            ("untracked duplicate", working + [("untracked", "files"), ("untracked", "folders")]),
            ("untracked unknown", working + [("untracked", "include")]),
        ):
            record(name, "diff", linked, params)
        for value in ("0", "1", "0x2", "", "wat", "-1", "1.5", "9007199254740992", "2147483648"):
            record(f"context {value!r}", "diff", linked, working + [("context", value)])
        for name, location in (
            ("linked", linked), ("nested", locations["nested"]),
            ("fresh", linked / "fresh"), ("deep", linked / "fresh/deep"),
        ):
            if name in ("fresh", "deep"):
                warm_git(name, location)
            for untracked in ("files", "folders"):
                record(f"{name} / untracked {untracked}", "diff", location, working + [("untracked", untracked)])
        missing = state / "missing"
        for name, location in (("missing", missing), ("regular file", locations["main"] / "tracked.txt")):
            record(f"{name} / status", "status", location)
            record(f"{name} / diff", "diff", location, working)
        record("missing location beats invalid mode", "diff", missing)
        record("no auth beats unknown location", "status", missing, user=None)
        record("no auth on diff", "diff", linked, working, user=None)
        warm_git("relative location", "nested")
        record("relative location", "status", "nested")
        record("header location", "status", headers={"X-Opencode-Directory": quote(str(locations["nested"]), safe="")})
        detached = locations["detached"]
        git(detached, env, "rm", "--quiet", "tracked.txt")
        (detached / "tracked.txt").write_text("recreated outside the index\n")
        record("staged deletion with recreated path / status", "status", detached)
        record("staged deletion with recreated path / diff", "diff", detached, working)
        budget = locations["budget"]
        git(budget, env, "config", "diff.noprefix", "true")
        (budget / "a-large.txt").write_text("new a\n")
        (budget / "z-small.txt").write_bytes(b"x" * 10_000_000 + b"\n")
        record("patch budget without prefixes", "diff", budget, working)
    return records


def check_oracle(records):
    failures = []

    def require(condition, label):
        if not condition:
            failures.append(f"{label}: unexpected pinned Git changes response")

    def rows(label):
        response = records[label]
        require(response["status"] == 200 and response["media_type"] == "application/json", label)
        return response["body"].get("data", [])

    def expect_error(label, status, body, **headers):
        response = records[label]
        actual = {key: value for key, value in response.items() if key not in {"path", "request_headers"}}
        require(actual == {"status": status, "media_type": "application/json", "body": body, **headers}, label)

    def empty_patch(file):
        separator = "=" * 67
        return f"Index: {file}\n{separator}\n--- {file}\t\n+++ {file}\t\n"

    working = {item["file"]: item for item in rows("linked / working")}
    status = {item["file"]: item for item in rows("linked / status")}
    require(status == {name: {key: value for key, value in item.items() if key != "patch"}
                       for name, item in working.items()}, "linked working status and diff")
    require("ignored.tmp" not in working and working.get("binary.dat", {}).get("additions") == 0
            and working.get("binary.dat", {}).get("deletions") == 0, "ignored and binary files")
    require(working.get("empty.txt") == {
        "file": "empty.txt", "patch": "diff --git a/empty.txt b/empty.txt\nnew file mode 100644\nindex 0000000..e69de29\n",
        "additions": 0, "deletions": 0, "status": "added",
    }, "empty untracked file patch")
    require(working.get("no-final-newline.txt", {}).get("patch", "").endswith(
        "+tail\n\\ No newline at end of file\n"), "untracked file without final newline")
    require([row["file"] for row in rows("nested / working")] == ["nested/inside.txt", "nested/new inside.txt"],
            "nested scope retains repository-relative paths")
    require([row["file"] for row in rows("unborn / branch")] == ["pending.txt", "untracked/new.txt"]
            and rows("unborn / committed") == [], "unborn branch and committed mode")
    require([row["file"] for row in rows("linked / committed")] == ["committed.txt"], "committed revision range")
    require([(row["file"], row["status"]) for row in rows("staged deletion with recreated path / diff")]
            == [("tracked.txt", "deleted")], "tracked diff wins for a recreated path")
    nested_untracked = ["fresh/deep/a.txt", "fresh/deep/λ.txt"]
    for label in ("fresh / untracked files", "deep / untracked files", "deep / untracked folders"):
        require([row["file"] for row in rows(label)] == nested_untracked, label)
    require(rows("fresh / untracked folders") == [
        {"file": "fresh/deep/", "patch": empty_patch("fresh/deep/"), "additions": 0, "deletions": 0, "status": "added"},
    ], "nested untracked folder projection")
    require(rows("budget / working") == [
        {"file": file, "patch": empty_patch(file), "additions": 1, "deletions": 1, "status": "modified"}
        for file in ("a-large.txt", "z-small.txt")
    ], "capped patch batch preserves both rows and their statistics")
    require([row["file"] for row in rows("patch budget without prefixes")] == ["a-large.txt", "z-small.txt"]
            and rows("patch budget without prefixes")[0]["patch"].startswith("diff --git a-large.txt a-large.txt\n")
            and rows("patch budget without prefixes")[1]["patch"] == empty_patch("z-small.txt"),
            "capped patch batch retains a complete patch without prefixes")

    for label, field, message in (
        ("mode missing", "mode", "Missing key"),
        ("mode invalid", "mode", "Expected Vcs.Mode"),
        ("untracked unknown", "untracked", "Expected Vcs.Untracked"),
        ("context '-1'", "context", "Expected a value greater than or equal to 0"),
        ("context '9007199254740992'", "context", "Expected an integer"),
    ):
        expect_error(label, 400, {"_tag": "InvalidRequestError", "kind": "Query", "message": f'{message}\n  at ["{field}"]'})
    for label, message in (
        ("base bad", "No merge base available for missing-ref"), ("no-default / committed", "No review base available"),
    ):
        expect_error(label, 503, {"_tag": "ServiceUnavailableError", "message": message, "service": "vcs"})
    expect_error("missing location beats invalid mode", 404, {
        "_tag": "LocationNotFoundError", "location": {"directory": "<fixture>/missing"},
        "message": "Location not found: <fixture>/missing",
    })
    expect_error("no auth beats unknown location", 401, UNAUTHORIZED, www_authenticate=CHALLENGE)
    expect_error("no auth on diff", 401, UNAUTHORIZED, www_authenticate=CHALLENGE)
    return failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True, help="pinned OpenCode executable or platform archive")
    parser.add_argument("--candidate", type=Path, help="native V2 executable")
    parser.add_argument("--candidate-config", type=Path, help="native daemon launch settings")
    parser.add_argument("--output", type=Path, required=True, help="write oracle and optional candidate observations")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be supplied together")
    inputs = [("oracle", "stock", args.oracle, None)]
    if args.candidate is not None:
        inputs.append(("candidate", "local", args.candidate, args.candidate_config))
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-vcs-changes-") as scratch:
        root = Path(scratch).resolve()
        for label, directory, binary, config in inputs:
            try:
                daemon = select_daemon(binary, config, root)
                results[label] = {**daemon.evidence(), "observations": collect(daemon, root / directory)}
            except (ValueError, RuntimeError, OSError, http.client.HTTPException, subprocess.CalledProcessError) as error:
                failures.append(f"{label}: {normalize(str(error), {str(root): '<fixture>'})}")
    if "oracle" in results:
        failures.extend(check_oracle(results["oracle"]["observations"]))
    if not failures and "candidate" in results:
        oracle, candidate = (results[label]["observations"] for label in ("oracle", "candidate"))
        for label in sorted(oracle.keys() | candidate.keys()):
            if oracle.get(label) != candidate.get(label):
                failures.append(f"{label}: oracle and candidate response differ")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    count = len(results["oracle"]["observations"])
    print(f"V2 Git changes passed {count} {'paired probes' if args.candidate else 'oracle probes'}. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
