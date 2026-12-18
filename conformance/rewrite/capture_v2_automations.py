#!/usr/bin/env python3
"""Verify unattended OpenCode V2 shell automations on a private listener."""

import argparse
import base64
from dataclasses import dataclass
from datetime import datetime, timezone
import errno
import http.client
import json
import os
from pathlib import Path
import secrets
import signal
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from automation_oracle_checks import check_fired, check_row, normalize_row
from capture import ROOT, probe, sha256
from capture_v2_crash_restart import require, stop
from v2_daemon import ORACLE, select_daemon

sys.path.insert(0, str(ROOT.parents[1] / "android" / "e2e"))
from restart_process_fixture import available_port, restart_environment, restart_server
from v2_fixture import initialize_workspace

BASE = "/api/experimental/automation"
EXPECTED = ROOT / "fixtures/v2-automations-v2.4.5.json"
EVERY = {"type": "every", "every": "1 hour", "tz": "UTC"}
MANUAL_MARKER = "opcode42-manual-fixture"
TIMED_MARKER = "opcode42-overdue-fixture"


@dataclass(frozen=True)
class Automation:
    label: str
    scope: str
    workspace: Path
    owner: dict
    spec: dict
    id: str

    @property
    def path(self):
        return BASE + "/" + quote(self.id, safe="")

    def check(self, row, *, status, count):
        check_row(row, row_id=self.id, owner=self.owner, workspace=self.workspace, spec=self.spec,
                  status=status, run_count=count)
        return row

    def normalize(self, row):
        owner_label = self.owner["id"].removeprefix("ses_automation_")
        return normalize_row(row, self.label, owner_label, scope=self.scope)


class OracleHTTP:
    def __init__(self, port, password):
        self.port = port
        self.password = password
        self.phase = "initial"
        self.probes = []
        self.ids = {}

    def call(self, case, operation, method, route=BASE, body=None, *, status=200, auth=True, observe=True):
        result = probe(self.port, method, route, "opencode" if auth else None, body, password=self.password)
        required_media = None if status == 204 else "application/json"
        require(result["status"] == status and result["media_type"] == required_media,
                f"{case}: wanted HTTP {status} {required_media}, got {result['status']} {result['media_type']}: {result.get('body')!r}")
        data = result.get("body")
        if observe:
            entry = {"phase": self.phase, "case": case, "operation_id": operation,
                     "method": method, "status": status, "media_type": result["media_type"]}
            if status >= 400:
                entry["error"] = self.normalize_error(data)
            self.probes.append(entry)
        if status == 200:
            require(isinstance(data, dict) and set(data) == {"data"}, f"{case}: expected a V2 data envelope")
            return data["data"]
        return data

    def normalize_error(self, value):
        if isinstance(value, dict):
            return {key: self.normalize_error(item) for key, item in value.items()}
        if isinstance(value, str):
            for identifier, marker in self.ids.items():
                value = value.replace(identifier, marker)
        return value

    def automation(self, case, operation, method, route=BASE, body=None, **options):
        return self.call(case, "experimental.automation." + operation, method, route, body, **options)

    def session(self, name, workspace, effect="allow"):
        session_id = "ses_automation_" + name
        session = self.call("session-" + name, "session.create", "POST", "/api/session", {
            "id": session_id, "title": "Automation fixture " + name, "location": {"directory": str(workspace)},
            "permissions": [{"action": "shell", "resource": "*", "effect": effect}],
        })
        require(session["id"] == session_id and session.get("projectID") and session["location"]["directory"] == str(workspace),
                "Session response did not preserve the requested owner or workspace")
        return session

    def create(self, label, scope, workspace, owner, spec):
        row = self.automation("create-" + label, "create", "POST", body=spec)
        check_row(row, row_id=None, owner=owner, workspace=workspace, spec=spec, status="active", run_count=0)
        require(row["id"] not in self.ids, "Two creations returned the same automation ID")
        self.ids[row["id"]] = f"<automation:{label}>"
        return Automation(label, scope, workspace, owner, spec, row["id"]), row

    def list(self, case, expected_ids, *, session=None, directory=None):
        query = {key: value for key, value in (("sessionID", session), ("directory", directory)) if value is not None}
        route = BASE + ("?" + urlencode(query) if query else "")
        rows = self.automation(case, "list", "GET", route)
        require(isinstance(rows, list) and sorted(row["id"] for row in rows) == sorted(expected_ids),
                f"{case}: returned the wrong or duplicate automation IDs")
        return rows

    def wait_fired(self, job, case, *, timeout=18):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            row = self.automation(case, "get", "GET", job.path, observe=False)
            if row.get("lastOutcome") == "fired":
                self.probes.append({"phase": self.phase, "case": case,
                                    "operation_id": "experimental.automation.get", "method": "GET",
                                    "status": 200, "media_type": "application/json"})
                return row
            require(row.get("lastOutcome") is None, f"{case}: the unattended shell finished unsuccessfully")
            time.sleep(0.08)
        raise RuntimeError(f"{case}: the automation did not fire within its deadline")


def shell_spec(owner, trigger, title, filename, marker):
    # All commands and names are fixture constants. The shell runs only in the disposable workspace.
    return {"sessionID": owner["id"], "name": title, "trigger": trigger,
            "action": {"type": "shell", "command": f"printf '%s\\n' '{marker}' >> '{filename}'; printf '%s\\n' '{marker}'"}}


def now_ms():
    return time.time_ns() // 1_000_000


def closed_cleanly(process):
    return process.term_sent and process.returncode in (0, -signal.SIGTERM, 128 + signal.SIGTERM)


def initial_phase(api, primary, secondary, observed):
    operator = api.session("operator", primary)
    outsider = api.session("other", secondary)
    require(operator["projectID"] != outsider["projectID"], "Fixture repositories share a project ID")
    for effect in ("deny", "ask"):
        protected = api.session(effect, primary, effect)
        spec = shell_spec(protected, EVERY, "Protected " + effect, effect + ".txt", "must-not-run")
        api.automation("unattended-" + effect, "create", "POST", body=spec, status=403)
        require(not (primary / (effect + ".txt")).exists(), "A rejected shell wrote to its workspace")

    api.automation("missing-auth", "list", "GET", auth=False, status=401)
    repeating_spec = shell_spec(operator, EVERY, "Manual repeating automation", "manual.txt", MANUAL_MARKER)
    release = primary / "manual.release"
    os.mkfifo(release)
    repeating_spec["action"]["command"] = (
        "cat < manual.release > /dev/null && " + repeating_spec["action"]["command"]
    )
    manual, created = api.create("manual", "primary", primary, operator, repeating_spec)
    outside_spec = shell_spec(outsider, EVERY, "Other project's timer", "other.txt", "must-stay-idle")
    outside, outside_created = api.create("outside", "secondary", secondary, outsider, outside_spec)
    [owned_row] = api.list("own-session", [manual.id], session=operator["id"])
    require(owned_row == created, "Session listing changed the created row")
    api.list("own-directory", [manual.id], directory=primary)
    api.list("other-directory", [outside.id], directory=secondary)
    api.list("filters-intersect", [], session=operator["id"], directory=secondary)
    api.list("all-enabled", [manual.id, outside.id])

    paused = manual.check(api.automation("pause", "pause", "POST", manual.path + "/pause"),
                          status="paused", count=0)
    api.automation("paused-run", "run", "POST", manual.path + "/run", status=400)
    require(not (primary / "manual.txt").exists(), "A paused automation wrote its marker")
    resumed = manual.check(api.automation("resume", "resume", "POST", manual.path + "/resume"),
                           status="active", count=0)
    admitted = manual.check(api.automation("run-now", "run", "POST", manual.path + "/run"),
                            status="active", count=1)
    require(not (primary / "manual.txt").exists(), "The shell wrote before its admission was acknowledged")
    deadline = time.monotonic() + 3
    while True:
        try:
            with os.fdopen(os.open(release, os.O_WRONLY | os.O_NONBLOCK), "w") as gate:
                gate.write("release\n")
            break
        except OSError as error:
            if error.errno != errno.ENXIO or time.monotonic() >= deadline:
                raise
            time.sleep(0.05)
    fired = manual.check(api.wait_fired(manual, "manual-result"), status="active", count=1)
    check_fired(fired, primary, "manual.txt", MANUAL_MARKER)
    due = created["nextDueAt"]
    require(all(row["nextDueAt"] == due for row in (paused, resumed, admitted, fired)),
            "Pausing, resuming, or running now changed the timer due time")
    require(due == created["time"]["created"] + 3_600_000 and fired["lastRunAt"] < due,
            "The repeating automation ran on its scheduled slot rather than explicit admission")
    require(all(row["time"]["created"] == created["time"]["created"] for row in (paused, resumed, admitted, fired)),
            "A lifecycle transition changed the automation creation time")
    require(admitted["lastRunAt"] == fired["lastRunAt"], "Manual admission and completion identify different runs")
    require("lastOutcome" not in admitted and "lastOutput" not in admitted,
            "Manual admission already returned terminal outcome fields")
    for label, row in (("manual_created", created), ("manual_paused", paused),
                       ("manual_resumed", resumed), ("manual_admitted", admitted), ("manual_fired", fired)):
        observed[label] = manual.normalize(row)
    observed["outside_created"] = outside.normalize(outside_created)

    due_ms = now_ms() + 8_000
    due_at = datetime.fromtimestamp(due_ms / 1000, timezone.utc).isoformat(timespec="milliseconds")
    timed_spec = shell_spec(operator, {"type": "at", "at": due_at, "tz": "UTC"},
                            "One-shot timer due during restart", "timed.txt", TIMED_MARKER)
    timed, pending = api.create("timed", "primary", primary, operator, timed_spec)
    require(pending["nextDueAt"] == due_ms and not (primary / "timed.txt").exists(),
            "The one-shot automation started early or returned a different scheduled time")
    observed["timed_pending"] = timed.normalize(pending)
    return manual, fired, outside, outside_created, timed, due_ms


def after_restart(api, manual, fired, outside, outside_created, timed, due_ms, observed):
    api.phase = "reopened"
    require(api.automation("manual-after-restart", "get", "GET", manual.path) == fired,
            "The manually fired automation changed after restart")
    require(api.automation("outside-after-restart", "get", "GET", outside.path) == outside_created,
            "Restart changed another project's idle timer")
    completed = timed.check(api.wait_fired(timed, "scheduled-result"), status="done", count=1)
    check_fired(completed, timed.workspace, "timed.txt", TIMED_MARKER, expected_due=due_ms)
    check_fired(fired, manual.workspace, "manual.txt", MANUAL_MARKER)
    require(not (outside.workspace / "other.txt").exists(), "A timer ran in the unrelated workspace")
    observed["timed_fired"] = timed.normalize(completed)
    api.list("own-durable-timers", [manual.id, timed.id], session=timed.owner["id"])
    api.list("other-durable-timer", [outside.id], directory=outside.workspace)
    return completed


def after_disable(api, manual, fired, outside, timed, completed, observed):
    api.phase = "secondary-disabled"
    api.list("omit-disabled-workspace", [manual.id, timed.id])
    for label, query in (("directory", {"directory": outside.workspace}), ("sessionID", {"sessionID": outside.owner["id"]})):
        api.automation("disabled-list-" + label, "list", "GET", BASE + "?" + urlencode(query), status=403)
    api.automation("disabled-create", "create", "POST", body=outside.spec, status=403)
    api.automation("disabled-get", "get", "GET", outside.path, status=403)
    for action in ("pause", "resume", "run"):
        api.automation("disabled-" + action, action, "POST", outside.path + "/" + action, status=403)
    api.automation("disabled-delete", "delete", "DELETE", outside.path, status=403)
    require(not (outside.workspace / "other.txt").exists(), "A disabled automation ran in the other workspace")

    require(api.automation("scheduled-after-second-restart", "get", "GET", timed.path) == completed,
            "A second restart changed the completed one-shot outcome")
    check_fired(completed, timed.workspace, "timed.txt", TIMED_MARKER)
    check_fired(fired, manual.workspace, "manual.txt", MANUAL_MARKER)
    for job in (timed, manual):
        api.automation("delete-" + job.label, "delete", "DELETE", job.path, status=204)
        api.automation("deleted-" + job.label, "get", "GET", job.path, status=404)
    observed["final_primary_ids"] = api.list("primary-empty-after-delete", [], directory=manual.workspace)


def after_delete_restart(api, manual, fired, outside, timed, completed):
    api.phase = "deleted-reopened"
    for job in (timed, manual):
        api.automation("deleted-after-restart-" + job.label, "get", "GET", job.path, status=404)
    api.list("primary-empty-after-restart", [], directory=manual.workspace)
    api.list("all-empty-after-restart", [])
    api.automation("disabled-after-restart", "list", "GET",
                   BASE + "?" + urlencode({"directory": outside.workspace}), status=403)
    check_fired(completed, timed.workspace, "timed.txt", TIMED_MARKER)
    check_fired(fired, manual.workspace, "manual.txt", MANUAL_MARKER)
    require(not (outside.workspace / "other.txt").exists(), "The disabled timer wrote to its workspace")
    for effect in ("deny", "ask"):
        require(not (manual.workspace / (effect + ".txt")).exists(),
                "A rejected shell wrote to its workspace after restart")


def exercise(daemon, state, report, password):
    port = available_port()
    primary = state / "workspace primary λ"
    secondary = state / "workspace secondary"
    env = restart_environment(state / "home", primary, daemon.settings, None, password)
    initialize_workspace(secondary, env)
    for workspace in (primary, secondary):
        (workspace / "opencode.json").write_text('{"automations": true}\n')
    api = OracleHTTP(port, password)
    observed = report["rows"] = {}
    report["probes"] = api.probes

    def launch(phase):
        return restart_server(daemon.binary, daemon.settings, port, primary, env, password, state / f"{phase}.log")

    with launch("initial") as first:
        values = initial_phase(api, primary, secondary, observed)
    manual, fired, outside, outside_created, timed, due_ms = values
    stopped_ms = now_ms()
    require(closed_cleanly(first) and stopped_ms < due_ms and not (primary / "timed.txt").exists(),
            "The first listener did not shut down cleanly before the one-shot was due")
    report["schedule"] = {"initial_pid": first.pid, "stopped_before_due_ms": stopped_ms, "due_ms": due_ms}
    wait = (due_ms - now_ms() + 100) / 1000
    time.sleep(max(0, wait))
    restart_ms = now_ms()
    require(restart_ms >= due_ms and not (primary / "timed.txt").exists(),
            "The overdue shell wrote while the listener was down")
    report["schedule"]["restart_requested_ms"] = restart_ms

    with launch("reopened") as second:
        require(second.pid != first.pid, "Restart returned the original listener PID")
        completed = after_restart(api, *values, observed)
    require(completed["lastRunAt"] >= restart_ms, "The persisted run predates the replacement process")
    require(closed_cleanly(second), "The replacement listener did not shut down cleanly")
    report["schedule"].update(reopened_pid=second.pid, fired_ms=completed["lastRunAt"])

    (secondary / "opencode.json").write_text('{"automations": false}\n')
    with launch("secondary-disabled") as third:
        require(third.pid not in (first.pid, second.pid), "Expected a third listener process")
        after_disable(api, manual, fired, outside, timed, completed, observed)
    require(closed_cleanly(third), "The third listener did not shut down cleanly")
    report["schedule"]["verified_pid"] = third.pid

    with launch("deleted-reopened") as fourth:
        require(fourth.pid not in (first.pid, second.pid, third.pid), "Expected a fourth listener process")
        after_delete_restart(api, manual, fired, outside, timed, completed)
    require(closed_cleanly(fourth), "The fourth listener did not shut down cleanly")
    report["schedule"]["deletion_verified_pid"] = fourth.pid
    report["contract"] = {
        "session_and_directory_filters_intersect": True,
        "unattended_deny_and_ask_created_no_marker": True,
        "manual_run_kept_timer_due_and_wrote_once": True,
        "overdue_one_shot_ran_once_after_clean_restart": True,
        "disabled_directory_blocks_all_management_and_omits_rows": True,
        "completed_outcome_and_deletion_persisted": True,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("release_or_candidate", type=Path)
    parser.add_argument("output", type=Path)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--candidate-config", type=Path, help="shared V2 candidate launch JSON")
    mode.add_argument("--record", action="store_true", help="write a normalized stock observation")
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, stop)
    args.output.mkdir(parents=True, exist_ok=True)
    output = Path(tempfile.mkdtemp(prefix="v2-automations-", dir=args.output.resolve()))
    with tempfile.TemporaryDirectory(prefix="oc42-auto-") as temporary:
        state = Path(temporary).resolve()
        daemon = select_daemon(args.release_or_candidate, args.candidate_config, state)
        report = daemon.evidence()
        if daemon.source == "pinned-release":
            report["reference_input_sha256"] = sha256(args.release_or_candidate)
        password = secrets.token_urlsafe(24)
        basic = base64.b64encode(f"opencode:{password}".encode()).decode()

        def redact(content):
            return content.replace(password, "<fixture-password>").replace(basic, "<fixture-auth>").replace(str(state), "/fixture")

        try:
            exercise(daemon, state, report, password)
            observed = {key: report[key] for key in ("oracle", "probes", "rows", "contract")}
            contract = redact(json.dumps(observed, indent=2))
            if args.record:
                (output / "contract.json").write_text(contract + "\n")
            else:
                require(json.loads(contract) == json.loads(EXPECTED.read_text()),
                        f"Unattended automation behavior differs from the pinned {ORACLE} contract")
        except (RuntimeError, OSError, ValueError, KeyError, TypeError, http.client.HTTPException) as error:
            report["error"] = redact(str(error))
            raise SystemExit(f"Automation fixture failed: {report['error']}. Evidence: {output}") from None
        finally:
            (output / "evidence.json").write_text(redact(json.dumps(report, indent=2)) + "\n")
    print(output / "evidence.json")


if __name__ == "__main__":
    main()
