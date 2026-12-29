#!/usr/bin/env python3
"""Compare native V2 project discovery and persistence with the pinned OpenCode release."""

import argparse
from contextlib import ExitStack
from copy import deepcopy
import hashlib
import json
from pathlib import Path
import re
import sys
import tempfile
import time

sys.dont_write_bytecode = True
from capture import normalize, probe
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import (
    CHALLENGE, DIRECTORY, LOCATION, PASSWORD, UNAUTHORIZED, USER, credential, git, initialize_repository, location_body, prepare,
    query, request, server,
)
from v2_daemon import select_daemon
from v2_event_bootstrap_fixture import Stream


PROJECT = "/api/project"
SUCCESS = {"status": 200, "media_type": "application/json"}
UNAUTHENTICATED = {
    "status": 401, "media_type": "application/json", "www_authenticate": CHALLENGE,
    "body": UNAUTHORIZED, "wire_body": json.dumps(UNAUTHORIZED, separators=(",", ":")),
}
INVALID_ARCHIVED = {
    "status": 400, "media_type": "application/json",
    "body": {
        "_tag": "InvalidRequestError", "message": 'Expected "true" | "false"\n  at ["archived"]', "kind": "Query",
    },
}


class ContractMismatch(ValueError):
    pass


def collect(daemon, state):
    env = isolated_environment(state)
    workspace, linked, nested, _, plain, _, root_id = prepare(state, env)
    nested_workspace = state / "independent Git workspace"
    initialize_repository(nested_workspace, env)
    git(nested_workspace, env, "commit", "--quiet", "--amend", "--allow-empty", "-m", "Independent project")
    nested_workspace_id = git(nested_workspace, env, "rev-parse", "HEAD")
    nested_workspace_child = nested_workspace / "subdirectory"
    nested_workspace_child.mkdir()
    alternate = state / "first clone"
    other_clone = state / "other clone"
    origin = "git-fixture.invalid/team/catalog"
    for checkout, url in ((alternate, f"https://{origin}.git"), (other_clone, f"ssh://git@{origin}.git")):
        git(state, env, "clone", "--quiet", "--local", str(workspace), str(checkout))
        git(checkout, env, "remote", "set-url", "origin", url)
    clone_id = hashlib.sha1(f"git-remote:{origin}".encode()).hexdigest()
    plain_id = hashlib.sha1(f"directory:{plain.resolve()}".encode()).hexdigest()
    auth = f"Basic {credential()}"
    mappings = {str(state): "<fixture>", plain_id: "<markerless-project-id>"}
    records = {}
    expected_projects = {}
    fixture_started = time.time_ns() // 1_000_000

    def record(label, path, authorization=auth, method="GET"):
        actual = request(port, path, authorization, method=method)
        evidence = normalize(actual, mappings)
        if path.startswith(PROJECT) and isinstance(evidence.get("body"), list):
            for row in evidence["body"]:
                if isinstance(row, dict) and isinstance(row.get("time"), dict) and "active" in row["time"]:
                    row["time"]["active"] = "<timestamp>"
        records[label] = evidence
        return actual

    def require(label, actual, expected):
        if actual != expected:
            raise ContractMismatch(f"{label}: expected {normalize(expected, mappings)!r}, got {records[label]!r}")

    def check(label, expected, path=PROJECT, authorization=auth, method="GET"):
        require(label, record(label, path, authorization, method), expected)

    def open_location(label, directory, project_id, checkout, canonical):
        path = LOCATION if directory is None else query(LOCATION, [(DIRECTORY, directory)])
        check(label, {**SUCCESS, "body": location_body(directory or workspace, project_id, checkout, canonical)}, path)

    def catalog(label, path=PROJECT, changed=None, canonical=None, vcs=None):
        actual = record(label, path)
        expected = deepcopy(expected_projects)
        if changed is not None:
            body = actual.get("body")
            row = next(
                (item for item in body if isinstance(item, dict) and item.get("id") == changed), None,
            ) if isinstance(body, list) else None
            times = row.get("time") if row else None
            now = time.time_ns() // 1_000_000
            if (not isinstance(times, dict) or set(times) != {"created", "updated", "active"}
                    or any(type(timestamp) is not int or not fixture_started <= timestamp <= now
                           for timestamp in times.values())
                    or not times["created"] <= times["updated"] <= times["active"]):
                raise ContractMismatch(f"{label}: invalid or missing timestamps for project {changed}: {times!r}")
            if changed not in expected:
                if times["created"] != times["updated"]:
                    raise ContractMismatch(
                        f"{label}: newly discovered project differs in created and updated time: {times!r}",
                    )
                expected[changed] = {
                    "id": changed, "canonical": str(canonical), "time": times, "sandboxes": [],
                }
                if vcs:
                    expected[changed]["vcs"] = vcs
            else:
                previous = expected[changed]
                prior = previous["time"]
                replacing = str(canonical) != previous["canonical"]
                updated = times["updated"] > prior["updated"] if replacing else times["updated"] == prior["updated"]
                if times["created"] != prior["created"] or not updated or times["active"] <= prior["active"]:
                    raise ContractMismatch(f"{label}: unexpected timestamp transition from {prior!r} to {times!r}")
                previous["canonical"] = str(canonical)
                previous["time"] = times
        ordered = sorted(expected.values(), key=lambda row: (-row["time"]["active"], row["id"]))
        require(label, actual, {**SUCCESS, "body": ordered})
        expected_projects.update(expected)

    def readiness(label, pid, ready):
        if ready["status"] != 200 or not isinstance(ready.get("body"), dict) or ready["body"].get("pid") != pid:
            raise ContractMismatch(f"{label}: discovery did not confirm the launched process: {ready!r}")

    def patch(label, payload, *, updated=None, error=None, project_id=plain_id, user=USER):
        actual = probe(port, "PATCH", f"{PROJECT}/{project_id}", user, payload, password=PASSWORD)
        records[label] = normalize(actual, mappings)
        if error is not None:
            require(label, actual, error)
            return None
        body = actual.get("body", {})
        expected = deepcopy(expected_projects[project_id])
        stamps = body.get("time", {})
        prior = expected["time"]
        if set(stamps) != set(prior) or stamps["created"] != prior["created"] or stamps["active"] != prior["active"] or stamps["updated"] < prior["updated"]:
            raise ContractMismatch(f"{label}: invalid update timestamps {stamps!r}")
        expected["time"] = stamps
        for key, value in updated.items():
            if value is None:
                expected.pop(key, None)
            else:
                expected[key] = value
        require(label, actual, {**SUCCESS, "body": expected})
        records[label]["body"]["time"]["active"] = "<timestamp>"
        expected_projects[project_id] = expected
        return body

    def update_settings():
        missing = "missing-project"
        patch("update-authentication", {"name": None}, user=None,
              error={key: value for key, value in UNAUTHENTICATED.items() if key != "wire_body"})
        patch("update-missing-project", {}, project_id=missing, error={"status": 404, "media_type": "application/json", "body": {
            "_tag": "ProjectNotFoundError", "projectID": missing, "message": f"Project not found: {missing}",
        }})
        patch("update-null-name", {"name": None}, error={"status": 400, "media_type": "application/json", "body": {
            "_tag": "InvalidRequestError", "message": 'Expected string\n  at ["name"]', "kind": "Payload",
        }})
        invalid = probe(port, "PATCH", f"{PROJECT}/{plain_id}", USER, {"canonical": "relative"}, password=PASSWORD)
        ref = invalid.get("body", {}).get("ref", "")
        if invalid.get("status") != 500 or not re.fullmatch(r"err_[0-9a-f]{8}", ref):
            raise ContractMismatch(f"update-relative-canonical: unexpected response {invalid!r}")
        invalid["body"]["ref"] = "<error-reference>"
        records["update-relative-canonical"] = invalid
        canonical = state / "new canonical"
        canonical.mkdir()
        settings = {"canonical": str(canonical), "name": " Updated project ",
                    "icon": {"override": "fixture", "color": "#114477"}, "commands": {"start": "printf fixture"}}
        with ExitStack() as stack:
            stream = Stream(stack, port, "project update", query="types=project.updated")
            saved = patch("update-settings", {**settings, "icon": {**settings["icon"], "url": "fixture.png"},
                                               "unknown": True}, updated=settings)
            deadline = time.monotonic() + 8
            while True:
                event = stream.frame(deadline)
                if event and event.get("data", {}).get("name") == settings["name"]:
                    break
            if event["type"] != "project.updated" or set(event) != {"id", "type", "created", "data"} or event["data"] != saved:
                raise ContractMismatch(f"update-settings event: {event!r}")
            evidence = normalize({"type": event["type"], "data": event["data"]}, mappings)
            evidence["data"]["time"]["active"] = "<timestamp>"
            records["update-settings-event"] = evidence
        patch("update-icon-color-only", {"icon": {"color": "#331100"}},
              updated={"icon": {"override": "fixture", "color": "#331100"}})
        patch("update-clear-fields", {"name": "", "icon": {"override": "", "color": ""}, "commands": {"start": ""}},
              updated={"name": None, "icon": None, "commands": None})
        patch("update-restore-fields", settings, updated=settings)
        catalog("catalog-sees-updated-settings")

    try:
        with server(daemon, state, workspace, env) as (port, pid, ready):
            readiness("initial startup", pid, ready)
            catalog("catalog-initially-empty")
            check("catalog-unauthenticated", UNAUTHENTICATED, authorization=None)
            check("catalog-auth-before-query-validation", UNAUTHENTICATED, f"{PROJECT}?archived=wrong", None)
            check("location-unauthenticated", UNAUTHENTICATED, LOCATION, None)
            catalog("catalog-empty-after-denied-location")
            missing = state / "missing directory"
            check("location-missing", {
                "status": 404, "media_type": "application/json", "body": {
                    "_tag": "LocationNotFoundError", "location": {"directory": str(missing)},
                    "message": f"Location not found: {missing}",
                },
            }, query(LOCATION, [(DIRECTORY, missing)]))
            catalog("catalog-empty-after-missing-location")

            open_location("location-default-git", None, root_id, workspace, workspace)
            catalog("catalog-after-default-git", changed=root_id, canonical=workspace, vcs="git")
            open_location("location-markerless", plain, plain_id, plain, plain)
            catalog("catalog-after-markerless", changed=plain_id, canonical=plain)
            # Ensure unchanged activity can be distinguished from a same-millisecond write.
            time.sleep(0.003)
            open_location("location-markerless-repeated", plain, plain_id, plain, plain)
            catalog("catalog-after-repeat")
            open_location("location-nested", nested, root_id, workspace, workspace)
            catalog("catalog-after-nested")
            open_location("location-linked-worktree", linked, root_id, linked, workspace)
            catalog("catalog-after-linked-worktree")

            open_location(
                "location-independent-git-child", nested_workspace_child, nested_workspace_id,
                nested_workspace, nested_workspace,
            )
            catalog(
                "catalog-after-independent-git-child", changed=nested_workspace_id, canonical=nested_workspace, vcs="git",
            )
            open_location("location-first-origin-clone", alternate, clone_id, alternate, alternate)
            catalog("catalog-after-first-origin-clone", changed=clone_id, canonical=alternate, vcs="git")
            open_location("location-second-origin-clone", other_clone, clone_id, other_clone, other_clone)
            catalog("catalog-retains-first-canonical")
            alternate.rename(state / "moved first clone")

        with server(daemon, state, workspace, env) as (port, pid, ready):
            readiness("first restart", pid, ready)
            catalog("catalog-restored-after-restart")
            open_location(
                "location-second-origin-clone-after-restart", other_clone, clone_id, other_clone, other_clone,
            )
            catalog("catalog-replaces-missing-canonical", changed=clone_id, canonical=other_clone)
            open_location("location-linked-worktree-after-restart", linked, root_id, linked, workspace)
            catalog("catalog-reactivates-original-git", changed=root_id, canonical=workspace)
            open_location("location-markerless-after-restart", plain, plain_id, plain, plain)
            catalog("catalog-reactivates-markerless", changed=plain_id, canonical=plain)
            catalog("catalog-archived-false", f"{PROJECT}?archived=false")
            catalog("catalog-archived-true", f"{PROJECT}?archived=true")
            catalog("catalog-unknown-query-ignored", f"{PROJECT}?unknown=value")
            for label, value in (
                ("empty", ""), ("wrong", "yes"), ("uppercase", "TRUE"), ("number", "0"),
                ("duplicate", "false&archived=true"),
            ):
                check(f"catalog-invalid-archived-{label}", INVALID_ARCHIVED, f"{PROJECT}?archived={value}")
            catalog("catalog-trailing-slash", f"{PROJECT}/")
            check("catalog-head", SUCCESS, method="HEAD")
            check("catalog-post-absent", {"status": 404, "media_type": None}, method="POST")
            update_settings()

        with server(daemon, state, workspace, env) as (port, pid, ready):
            readiness("second restart", pid, ready)
            catalog("catalog-restores-canonical-and-activity")
    except (ValueError, OSError) as error:
        return records, [str(error)]
    return records, []


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path, help="pinned OpenCode executable or platform archive")
    parser.add_argument("--candidate", required=True, type=Path, help="native V2 executable")
    parser.add_argument("--candidate-config", required=True, type=Path, help="candidate daemon settings JSON")
    parser.add_argument("--output", required=True, type=Path, help="write normalized observations and failures")
    args = parser.parse_args()
    results = {}
    failures = []

    with tempfile.TemporaryDirectory(prefix="opcode42-v2-project-catalog-") as tmp:
        root = Path(tmp).resolve()
        for label, daemon in (
            ("oracle", select_daemon(args.oracle, None, root)),
            ("candidate", select_daemon(args.candidate, args.candidate_config, root)),
        ):
            records, problems = collect(daemon, root / label)
            results[label] = {**daemon.evidence(), "observations": records}
            failures.extend(f"{label} {problem}" for problem in problems)

    if not failures:
        left = results["oracle"]["observations"]
        right = results["candidate"]["observations"]
        for label in sorted(set(left) | set(right)):
            if left.get(label) != right.get(label):
                failures.append(f"{label}: oracle {left.get(label)!r}, candidate {right.get(label)!r}")

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, "failures": failures}, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 project catalog passed {len(left)} paired probes. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
