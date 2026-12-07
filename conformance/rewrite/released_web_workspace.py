"""Seed the released browser workspace and check state after the UI journey."""

import subprocess
from urllib.parse import urlencode

from capture import probe
from v2_fixture import USER, request

TITLE = "Released browser review fixture"
TRACKED = "review-fixture.txt"
UNTRACKED = "review-untracked.txt"
ORIGINAL = "Original review body"
UPDATED = "Updated review marker λ"
ADDED = "Untracked review marker"


def seed_workspace(port, directory, environment, password):
    tracked = directory / TRACKED
    tracked.write_text(ORIGINAL + "\n")
    git = ["git", "-c", "user.name=Opcode Fixture", "-c", "user.email=fixture@example.invalid"]
    subprocess.run([*git, "add", TRACKED], cwd=directory, env=environment, check=True)
    subprocess.run([*git, "commit", "-qm", "review baseline"], cwd=directory, env=environment, check=True)
    head = subprocess.check_output([*git, "rev-parse", "HEAD"], cwd=directory, env=environment, text=True).strip()
    tracked.write_text(UPDATED + "\n")
    (directory / UNTRACKED).write_text(ADDED + "\n")
    session = request(port, "POST", "/api/session", {
        "title": TITLE, "location": {"directory": str(directory)},
    }, password=password)["data"]
    return {"session": session["id"], "title": TITLE, "directory": str(directory), "head": head,
            "tracked": TRACKED, "untracked": UNTRACKED,
            "original": ORIGINAL, "updated": UPDATED, "added": ADDED}


def verify_workspace(port, directory, environment, password, fixture, terminal_id):
    scope = urlencode({"location[directory]": str(directory), "mode": "working", "untracked": "folders"})
    diff = request(port, "GET", f"/api/vcs/diff?{scope}", password=password)
    files = {row["file"]: row for row in diff["data"]}
    if diff["location"]["directory"] != str(directory) or set(files) != {TRACKED, UNTRACKED}:
        raise RuntimeError("The readback was not scoped to the two expected worktree changes")
    tracked, untracked = files[TRACKED], files[UNTRACKED]
    if (tracked["status"], tracked["additions"], tracked["deletions"]) != ("modified", 1, 1):
        raise RuntimeError("The tracked patch changed its expected status or line counts")
    if (untracked["status"], untracked["additions"], untracked["deletions"]) != ("added", 1, 0):
        raise RuntimeError("The untracked patch changed its expected status or line counts")
    if not {f"-{ORIGINAL}", f"+{UPDATED}"} <= set(tracked["patch"].splitlines()):
        raise RuntimeError("The exact old and new tracked lines were absent from the wire patch")
    if f"+{ADDED}" not in untracked["patch"].splitlines():
        raise RuntimeError("The exact untracked line was absent from the wire patch")

    status = subprocess.check_output(["git", "status", "--porcelain"], cwd=directory, env=environment, text=True)
    head = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=directory, env=environment, text=True).strip()
    if status.splitlines() != [f" M {TRACKED}", f"?? {UNTRACKED}"] or head != fixture["head"]:
        raise RuntimeError("Browser review changed the fixture worktree or commit")
    if (directory / TRACKED).read_text() != UPDATED + "\n" or (directory / UNTRACKED).read_text() != ADDED + "\n":
        raise RuntimeError("Browser review changed fixture file contents")
    ptys = request(port, "GET", f"/api/experimental/session/{fixture['session']}/terminal",
                   password=password)["data"]
    if ptys:
        raise RuntimeError("The persistent terminal remained attached to its session after browser close")
    removed = probe(port, "GET", f"/api/experimental/persistent-pty/{terminal_id}", USER, password=password)
    if removed["status"] != 404 or removed.get("body", {}).get("_tag") != "PtyNotFoundError":
        raise RuntimeError("The removed persistent terminal ID still resolved")
    return {"tracked": {"file": TRACKED, "removed": ORIGINAL, "added": UPDATED},
            "untracked": {"file": UNTRACKED, "added": ADDED}, "worktree_unchanged": True,
            "remaining_session_terminals": len(ptys), "removed_terminal_status": removed["status"]}
