#!/usr/bin/env python3
"""Compare native V2 Git worktree lifecycle with the pinned OpenCode release."""

import argparse
from contextlib import ExitStack
from http.client import HTTPException
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from urllib.parse import quote_plus, urlencode

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_event_filters import read_event, subscribe
from capture_tui_bootstrap import PASSWORD, server
from v2_bootstrap_fixture import CHALLENGE, DIRECTORY, UNAUTHORIZED, USER, git
from v2_daemon import select_daemon
from v2_fixture import initialize_workspace


WORKTREE = "/api/worktree"
REFRESH = WORKTREE + "/refresh"
UPDATED = "worktree.updated"
DELETED = "session.deleted"
BASE = "worktree fixture baseline\n"


def worktree_error(message, force_required=None):
    return {"_tag": "WorktreeError", "name": "WorktreeError",
            "data": {"message": message, "forceRequired": force_required}}


def missing_key(field):
    return {"_tag": "InvalidRequestError", "message": f'Missing key\n  at ["{field}"]', "kind": "Payload"}


def collect(daemon, state, observations, mappings):
    def prepare(primary, env):
        env.update({"GIT_CONFIG_NOSYSTEM": "1", "GIT_AUTHOR_NAME": "Worktree Fixture",
                    "GIT_AUTHOR_EMAIL": "fixture@example.invalid", "GIT_COMMITTER_NAME": "Worktree Fixture",
                    "GIT_COMMITTER_EMAIL": "fixture@example.invalid"})
        (primary / "tracked.txt").write_text(BASE)
        (primary / ".gitignore").write_text("ignored.txt\n")
        git(primary, env, "add", "--", "tracked.txt", ".gitignore")
        git(primary, env, "commit", "--quiet", "-m", "Tracked baseline")
        git(primary, env, "remote", "add", "origin", "https://example.invalid/worktree-fixture.git")
        return primary

    with server(daemon.binary, daemon.settings, state, state / "daemon.log", "Primary + λ",
                prepare=prepare) as (port, primary, env), ExitStack() as stack:
        alternate = state / "Second clone + λ"
        git(state, env, "clone", "--quiet", "--local", "--", str(primary), str(alternate))
        git(alternate, env, "remote", "set-url", "origin", "https://example.invalid/worktree-fixture.git")
        foreign = state / "Independent project"
        initialize_workspace(foreign, env)
        plain = state / "Markerless project"
        plain.mkdir()

        def request(label, method, path, status, payload=None, expected=None, user=USER, **headers):
            response = probe(port, method, path, user, payload, password=PASSWORD)
            observations[label] = {"method": method, "path": path, **response}
            if payload is not None:
                observations[label]["request"] = payload
            want = {"status": status, "media_type": None if status == 204 else "application/json", **headers}
            if status != 204:
                want["body"] = response.get("body") if expected is None else expected
            if response != want:
                raise ValueError(f"{label}: expected {want!r}, got {response!r}")
            return response.get("body")

        def location(label, directory, project_id=None):
            path = "/api/location?" + urlencode({DIRECTORY: str(directory)})
            body = request(label, "GET", path, 200)
            actual = body["project"]["id"]
            if project_id is not None and actual != project_id:
                raise ValueError(f"{label}: expected project {project_id!r}, got {actual!r}")
            return actual

        project = location("locate-primary", primary)
        mappings[project] = "<project-id>"
        location("locate-other-clone", alternate, project)
        foreign_id = location("locate-independent-project", foreign)
        mappings[foreign_id] = "<independent-id>"
        plain_id = location("locate-markerless-project", plain)
        mappings[plain_id] = "<markerless-id>"
        if len({project, foreign_id, plain_id}) != 3:
            raise ValueError("Independent fixture directories share a project ID")

        destination = state / "Worktrees + λ"
        project_path = WORKTREE + "?" + urlencode({"projectID": project})
        stream, _ = subscribe(stack, port, "/api/event?" + urlencode([("types", UPDATED), ("types", DELETED)]))
        marker = 0
        event_ids = set()

        def events(label, count):
            # Session deletion bounds each batch, including those that must stay silent.
            nonlocal marker
            marker += 1
            session = f"ses_worktree_fixture_marker_{marker}"
            marker_payload = {"id": session, "location": {"directory": str(primary)}}
            for method, path, payload, status in (
                ("POST", "/api/session", marker_payload, 200),
                ("DELETE", f"/api/session/{session}", None, 204),
            ):
                result = probe(port, method, path, USER, payload, password=PASSWORD)
                if result["status"] != status:
                    raise ValueError(f"{label}: event marker {method} failed: {result!r}")
            seen = []
            for _ in range(32):
                event = read_event(stream)
                if event.get("type") == DELETED and event["data"].get("sessionID") == session:
                    break
                if (set(event) != {"id", "created", "type", "data"} or
                        not isinstance(event["id"], str) or not event["id"] or event["id"] in event_ids or
                        type(event["created"]) is not int or event["created"] <= 0):
                    raise ValueError(f"{label}: invalid volatile worktree event {event!r}")
                event_ids.add(event["id"])
                seen.append({"type": event["type"], "data": event["data"]})
            else:
                raise ValueError(f"{label}: event marker was not observed")
            observations[f"events-{label}"] = seen
            expected = [{"type": UPDATED, "data": {"projectID": project}}] * count
            if seen != expected:
                raise ValueError(f"{label}: expected events {expected!r}, got {seen!r}")

        def create(name):
            directory = destination / name
            request(f"create-{name}", "POST", WORKTREE, 200, {
                "projectID": project, "from": str(primary), "directory": str(destination), "name": name,
            }, {"directory": str(directory)})
            return directory

        def remove(label, directory, status, expected=None, *, force=False, project_id=project, user=USER, **headers):
            return request(label, "DELETE", WORKTREE, status, {
                "projectID": project_id, "directory": str(directory), "force": force,
            }, expected, user, **headers)

        def inventory(label, *linked, tied=0):
            expected = [{"directory": str(directory), "strategy": "git"} for directory in linked]
            expected += [{"directory": str(alternate)}, {"directory": str(primary)}]
            body = request(label, "GET", project_path, 200, expected=None if tied else expected)
            if tied:
                def ordered(rows):
                    return sorted(rows[:tied], key=lambda row: row["directory"]) + rows[tied:]

                if ordered(body) != ordered(expected):
                    raise ValueError(f"{label}: expected checkout rows {expected!r}, got {body!r}")
                observations[label]["body"] = ordered(body)

        def state_of(label, root, directory, *, exists, registered, prunable=False, contents=None):
            # Compare exact paths using Git's NUL-delimited format.
            entries = git(root, env, "worktree", "list", "--porcelain", "-z").split("\x00\x00")
            record = next((entry for entry in entries if entry.split("\x00")[0] == f"worktree {directory}"), None)
            actual = {"directory_exists": directory.is_dir(), "registered": record is not None,
                      "prunable": record is not None and any(field.startswith("prunable") for field in record.split("\x00"))}
            if contents is not None:
                actual["files"] = {name: (directory / name).read_text() for name in contents}
            expected = {"directory_exists": exists, "registered": registered, "prunable": prunable}
            if contents is not None:
                expected["files"] = contents
            observations[f"state-{label}"] = actual
            if actual != expected:
                raise ValueError(f"{label}: expected {expected!r}, got {actual!r}")

        inventory("list-original-checkouts")
        clean, dirty, locked, missing = (create(name) for name in ("clean", "dirty", "locked", "missing"))
        git(primary, env, "worktree", "lock", "--reason", "fixture lock", str(locked))
        (clean / "ignored.txt").write_text("ignored file\n")
        dirty_files = {"tracked.txt": "local change\n", "untracked.txt": "new file\n"}
        for name, contents in dirty_files.items():
            (dirty / name).write_text(contents)
        shutil.rmtree(missing)
        events("create", 4)
        inventory("list-created-checkouts", missing, locked, dirty, clean)

        remove("remove-unauthenticated", clean, 401, UNAUTHORIZED, user=None, www_authenticate=CHALLENGE)
        request("remove-missing-force", "DELETE", WORKTREE, 400,
                {"projectID": project, "directory": str(clean)}, missing_key("force"))
        unknown = {"_tag": "ProjectNotFoundError", "projectID": "unknown", "message": "Project not found: unknown"}
        remove("remove-unknown-project", clean, 404, unknown, project_id="unknown")
        for name, directory in (("canonical", primary), ("other-clone", alternate), ("foreign", foreign)):
            remove(f"remove-{name}", directory, 400, worktree_error(f"Invalid worktree directory: {directory}"),
                   force=True)
        remove("remove-other-projects-worktree", clean, 400,
               worktree_error(f"Invalid worktree directory: {clean}"), force=True, project_id=foreign_id)
        remove("remove-saved-missing", missing, 400, worktree_error(f"Worktree directory unavailable: {missing}"),
               force=True)
        locked_error = worktree_error("fatal: cannot remove a locked working tree, lock reason: fixture lock\n"
                                     "use 'remove -f -f' to override or unlock first", False)
        remove("remove-locked", locked, 400, locked_error)
        remove("force-remove-locked", locked, 400, locked_error, force=True)
        remove("remove-dirty", dirty, 400, worktree_error(
            f"fatal: '{dirty}' contains modified or untracked files, use --force to delete it", True))
        events("refused-removals", 0)
        inventory("list-preserved-after-refusals", missing, locked, dirty, clean)
        state_of("dirty-preserved", primary, dirty, exists=True, registered=True, contents=dirty_files)
        state_of("locked-preserved", primary, locked, exists=True, registered=True)
        state_of("main-original-preserved", primary, primary, exists=True, registered=True,
                 contents={"tracked.txt": BASE})
        state_of("other-original-preserved", alternate, alternate, exists=True, registered=True,
                 contents={"tracked.txt": BASE})

        remove("remove-clean", Path("..") / clean.relative_to(state), 204)
        state_of("clean-removed", primary, clean, exists=False, registered=False)
        events("remove-clean", 1)
        remove("force-remove-dirty", dirty, 204, force=True)
        state_of("dirty-removed", primary, dirty, exists=False, registered=False)
        events("remove-dirty", 1)

        external = state / "External primary + λ"
        external_alternate = state / "External second clone + λ"
        git(primary, env, "worktree", "add", "--quiet", "--detach", str(external))
        git(alternate, env, "worktree", "add", "--quiet", "--detach", str(external_alternate))
        (external / "tracked.txt").write_text("preserve through refresh\n")
        remove("remove-undiscovered", external, 400, worktree_error(f"Invalid worktree directory: {external}"))
        inventory("list-before-refresh", missing, locked)
        request("refresh-unauthenticated", "POST", REFRESH, 401, {"projectID": project}, UNAUTHORIZED,
                user=None, www_authenticate=CHALLENGE)
        request("refresh-missing-project", "POST", REFRESH, 400, {}, missing_key("projectID"))
        request("refresh-unknown-project", "POST", REFRESH, 404, {"projectID": "unknown"}, unknown)
        request("refresh-markerless", "POST", REFRESH, 204, {"projectID": plain_id})
        events("refused-and-markerless-refreshes", 0)
        request("refresh-discover-and-prune", "POST", REFRESH, 204, {"projectID": project})
        events("refresh-changed", 1)
        # The two new rows share a refresh timestamp. The earlier rows still have a fixed order.
        inventory("list-after-refresh", external, external_alternate, locked, tied=2)
        state_of("external-preserved", primary, external, exists=True, registered=True,
                 contents={"tracked.txt": "preserve through refresh\n"})
        state_of("external-second-clone-discovered", alternate, external_alternate, exists=True, registered=True)
        state_of("missing-git-metadata-preserved", primary, missing, exists=False, registered=True, prunable=True)
        request("refresh-idempotent", "POST", REFRESH, 204, {"projectID": project})
        events("refresh-unchanged", 0)
        inventory("list-after-idempotent-refresh", external, external_alternate, locked, tied=2)
        remove("remove-linked-other-clone", external_alternate, 204)
        state_of("linked-other-clone-removed", alternate, external_alternate, exists=False, registered=False)
        events("remove-other-clone-linked", 1)
        inventory("list-after-removing-other-clone-linked", external, locked)

        def startup(label, script):
            body = request(label, "PATCH", f"/api/project/{project}", 200, {"commands": {"start": script}})
            if body.get("commands") != ({"start": script} if script else None):
                raise ValueError(f"{label}: persisted startup command: {body!r}")
            observations[label]["body"].pop("time")

        startup("configure-start", 'printf "%s\\n%s\\n%s\\n" "$PWD" "$OPENCODE_WORKTREE_BASE" "$OPENCODE_WORKTREE_PATH" > started.txt')
        started = create("startup-success")
        state_of("startup-success", primary, started, exists=True, registered=True,
                 contents={"started.txt": f"{started}\n{primary}\n{started}\n"})
        events("startup-success", 1)

        script = "printf partial > untracked.txt; printf 'fixture stderr\\n' >&2; exit 17"
        startup("configure-failing-start", script)
        failed = destination / "startup-failure"
        request("failing-start", "POST", WORKTREE, 400, {
            "projectID": project, "directory": str(destination), "name": failed.name,
        }, worktree_error(f"Command failed (exit 17): bash -lc {script}: fixture stderr"))
        state_of("startup-rolled-back", primary, failed, exists=False, registered=False)
        events("startup-rolled-back", 2)
        inventory("startup-failure-not-listed", started, external, locked)

        startup("clear-startup-command", "")
        cleared = create("startup-cleared")
        if (cleared / "started.txt").exists():
            raise ValueError("Clearing the command left it active")
        events("startup-cleared", 1)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path, help="pinned release executable or platform archive")
    parser.add_argument("--candidate", type=Path, help="native V2 executable")
    parser.add_argument("--candidate-config", type=Path, help="candidate daemon launch settings")
    parser.add_argument("--stock-control", action="store_true", help="compare two independent runs of the pinned release")
    parser.add_argument("--output", required=True, type=Path, help="write paired observations and failures")
    args = parser.parse_args()
    if args.stock_control:
        if args.candidate or args.candidate_config:
            parser.error("--stock-control cannot be combined with a candidate")
    elif not args.candidate or not args.candidate_config:
        parser.error("--candidate and --candidate-config are required without --stock-control")

    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-worktree-") as temporary:
        root = Path(temporary).resolve()
        oracle = select_daemon(args.oracle, None, root)
        candidate = oracle if args.stock_control else select_daemon(args.candidate, args.candidate_config, root)
        for label, daemon in (("oracle", oracle), ("candidate", candidate)):
            state = root / label
            mappings = {str(state): "<fixture>", quote_plus(str(state)): "<fixture>"}
            observations = {}
            try:
                collect(daemon, state, observations, mappings)
            except (RuntimeError, ValueError, OSError, KeyError, TypeError, HTTPException,
                    subprocess.CalledProcessError) as error:
                failures.append(f"{label}: {normalize(str(error), mappings)}")
            results[label] = {**daemon.evidence(), "observations": normalize(observations, mappings)}

    exact = 0
    if not failures:
        left, right = (results[label]["observations"] for label in ("oracle", "candidate"))
        for label in sorted(left.keys() | right.keys()):
            if left.get(label) == right.get(label):
                exact += 1
            else:
                failures.append(f"{label}: oracle={left.get(label)!r}, candidate={right.get(label)!r}")
    report = {**results, "stock_control": args.stock_control, "exact_matches": exact, "failures": failures}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print(f"V2 worktree fixture passed {exact} paired observations. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
