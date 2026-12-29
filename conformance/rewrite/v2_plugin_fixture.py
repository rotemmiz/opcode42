#!/usr/bin/env python3
"""Compare native V2 plugin activation, commands, skills, GUI bundles, and RPC with OpenCode 2.4.5."""

import argparse
from contextlib import ExitStack, closing
from http.client import HTTPConnection, HTTPException
import json
import os
from pathlib import Path
from shutil import copytree
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
from capture import PASSWORD, sha256
from capture_event_filters import event_path, read_event, subscribe
from capture_v2_persistent_restart import until
from capture_released_sdk_smoke import BUN_VERSION, PLUGIN, PLUGIN_ID, activate_fixture_plugin, initialize_workspace, server
from v2_bootstrap_fixture import HOST, credential, request as fixture_request
from v2_daemon import select_daemon
from v2_session_reads_fixture import difference, response
from v2_session_write_fixture import post
from v2_skill_prompt_fixture import normalize_prompt_receipt, skill_prompt_text


COMMAND = "fixture-extension"
RPC = f"/api/rpc/{PLUGIN_ID}"
CATALOG = "/api/plugin"
UPDATED = "plugin.updated"
ENQUEUED = "session.inbox.enqueued"
AUTHORIZATION = f"Basic {credential(password=PASSWORD)}"
SKILL_PLUGIN = Path(__file__).resolve().parent / "fixtures" / "plugin-skills"
SKILL_RPC = "/api/rpc/opcode42-skill-fixture"
SKILL_FILE = "/api/experimental/skill/virtual/file/SKILL.md"
GUI_PLUGIN = SKILL_PLUGIN.parent / "desktop-gui-rpc"
GUI_ID = "opcode42-desktop-gui-rpc-fixture"
GUI_BUNDLE = "gui-experimental.cjs"


def scoped(path, directory):
    return path + "?" + urlencode({"location[directory]": str(directory)})


def rpc_error(kind, message):
    return {"_tag": "RpcError", "type": "rpc." + kind, "message": message}


def invalid(message, kind="Payload"):
    return {"_tag": "InvalidRequestError", "message": message, "kind": kind}


def check_skill_plugin(port, directory, neighbor, environment, check):
    initialize_workspace(directory, environment)
    (directory / "opencode.json").write_text(json.dumps({"plugins": [{"package": str(SKILL_PLUGIN)}]}))
    for ident in ("removed", "shared"):
        manifest = directory / ".opencode" / "skills" / ident / "SKILL.md"
        manifest.parent.mkdir(parents=True, exist_ok=True)
        manifest.write_text(f"Disk {ident}\n")

    def get(endpoint, scope=directory, method="GET"):
        return fixture_request(port, scoped(endpoint, scope), AUTHORIZATION, method=method)

    def ready(phase, names, revision=None):
        deadline = time.monotonic() + 10
        while True:
            listing = get("/api/skill")
            rows = listing["body"]["data"]
            if [row["id"] for row in rows] == names or time.monotonic() >= deadline:
                break
            time.sleep(0.08)
        check("skill-order-" + phase, [row["id"] for row in rows], names)
        check("skill-location-" + phase, listing["body"]["location"], {"directory": str(directory)})
        by_id = {row["id"]: row for row in rows}
        check("skill-local-overrides-plugin-" + phase, by_id.get("shared"), {
            "id": "shared", "name": "shared", "content": "Disk shared\n",
            "path": str(directory / ".opencode/skills/shared/SKILL.md"),
        })
        check("skill-report-autoinvoke-" + phase, by_id.get("report", {}).get("autoinvoke"),
              True if revision is not None else None)
        if revision is not None:
            check("skill-virtual-" + phase, by_id.get("virtual"), {
                "id": "virtual", "name": "Plugin skill", "description": "Registered by the portable fixture",
                "autoinvoke": False, "path": "skill://virtual/SKILL.md", "content": f"Plugin revision {revision}\n",
            })
            check("skill-file-" + phase, get(SKILL_FILE), {
                "status": 200, "media_type": "application/octet-stream", "body": f"Plugin revision {revision}\n",
            })

    active = ["report", "virtual", "shared", "browser", "removed"]
    disposed = ["opencode", "report", "browser", "removed", "shared"]
    missing = response({"_tag": "SkillNotFoundError", "skill": "virtual", "message": "Skill not found: virtual"}, 404)
    cold = response({"location": {"directory": str(directory)}, "data": []})
    session = "ses_cold_plugin_skill"
    created = post(port, "/api/session", {"id": session, "location": {"directory": str(directory)}}, AUTHORIZATION)
    check("skill-cold-prompt-session", created.get("body", {}).get("data", {}).get("id"), session)
    submitted = {"id": "msg_cold_plugin_skill", "text": "Apply the plugin skill", "resume": False, "skills": [{"id": "virtual"}]}
    receipt = post(port, f"/api/session/{session}/prompt", submitted, AUTHORIZATION)
    check("skill-cold-prompt", normalize_prompt_receipt(receipt), response({"data": {
        "id": submitted["id"], "sessionID": session, "type": "user", "delivery": "steer",
        "payload": {"text": submitted["text"], "skills": [{
            "id": "virtual", "name": "Plugin skill",
            "text": skill_prompt_text("Plugin skill", "Plugin revision 1", "skill://virtual"),
        }]},
    }}))
    check("skill-evict-after-first-prompt", get("/api/debug/location", method="DELETE"), {"status": 204, "media_type": None})
    check("skill-cold", get("/api/skill"), cold)
    ready("active", active, revision=1)
    check("skill-neighbor-manifest", get(SKILL_FILE, neighbor), missing)
    check("skill-reload-rpc", post(port, scoped(SKILL_RPC + "/refresh", directory), {"input": {}}, AUTHORIZATION),
          response({"output": {"names": active}}))
    ready("reloaded", active, revision=2)
    check("skill-dispose-rpc", post(port, scoped(SKILL_RPC + "/dispose", directory), {"input": {}}, AUTHORIZATION),
          response({"output": {"names": disposed}}))
    ready("disposed", disposed)
    check("skill-disposed-file", get(SKILL_FILE), missing)
    check("skill-evict", get("/api/debug/location", method="DELETE"), {"status": 204, "media_type": None})
    check("skill-cold-after-eviction", get("/api/skill"), cold)
    ready("reactivated", active, revision=1)


def check_gui_plugins(port, directory, neighbor, environment, check, *, reopen_source_watch):
    initialize_workspace(directory, environment)
    package = copytree(GUI_PLUGIN, directory.parent / "GUI package λ")
    only = directory.parent / "GUI-only package"
    only.mkdir()
    only_id = "opcode42-gui-only-fixture"
    (only / "package.json").write_text(json.dumps({
        "name": only_id, "exports": {"./gui-experimental": "./widget.cjs"},
    }))
    file = package / GUI_BUNDLE
    original = file.read_text()
    server_file = package / "server.js"
    dependency = package / "marker.js"
    dependency.write_text('export const marker = "DESKTOP42";\n')
    server_file.write_text('import { marker } from "./marker.js";\n'
                           + server_file.read_text().replace('marker: "DESKTOP42"', "marker"))
    (only / "widget.cjs").write_text(original)
    options = {"label": "Desktop λ", "settings": {"enabled": True}}
    config = directory / "opencode.json"
    config.write_text(json.dumps({"plugins": [{"package": str(package), "options": options}, str(only)]}))
    config_digest = sha256(config)

    def replace(path, text):
        replacement = path.with_suffix(".tmp")
        replacement.write_text(text)
        replacement.replace(path)

    def bundle(plugin=GUI_ID, scope=directory, auth=AUTHORIZATION):
        path = scoped("/api/plugin/gui", scope) + "&" + urlencode({"id": plugin})
        return fixture_request(port, path, auth)

    def missing(ident):
        return response({"_tag": "PluginNotFoundError", "pluginID": ident,
                         "message": f"No active plugin with a ./gui-experimental bundle: {ident}"}, 404)

    unauthorized = bundle(auth=None)
    check("gui-authentication", (unauthorized["status"], unauthorized["body"]), (401, {
        "_tag": "UnauthorizedError", "message": "Authentication required",
    }))
    check("gui-required-id", fixture_request(port, scoped("/api/plugin/gui", directory), AUTHORIZATION),
          response(invalid('Missing key\n  at ["id"]', "Query"), 400))
    check("gui-cold-scope", bundle(), missing(GUI_ID))
    activate_fixture_plugin(port, directory)
    check("gui-neighbor-scope", bundle(scope=neighbor), missing(GUI_ID))
    check("gui-server-only-missing", bundle(PLUGIN_ID), missing(PLUGIN_ID))
    listing = fixture_request(port, scoped(CATALOG, directory), AUTHORIZATION)["body"]["data"]
    check("gui-catalog-features", {row["id"]: row["features"] for row in listing
                                  if row.get("id") in (GUI_ID, only_id)},
          {GUI_ID: {"server": True, "gui": True}, only_id: {"gui": True}})

    def match(label, reply, code, expected_options):
        body = reply.get("body", {})
        actual = body.get("data", {})
        revision = actual.get("revision")
        check(label, (reply["status"], reply["media_type"], body.get("location"),
                      actual.get("code") == code, actual.get("options"), isinstance(revision, str) and bool(revision)),
              (200, "application/json", {"directory": str(directory)}, True, expected_options, True))
        return revision

    previous = match("gui-exact-bundle-options", bundle(), original, options)
    match("gui-only-package", bundle(only_id), original, {})
    match("gui-repeat", bundle(), original, options)
    check("gui-repeat-revision", bundle()["body"]["data"]["revision"] == previous, True)
    rpc = scoped(f"/api/rpc/{GUI_ID}/record", directory)
    check("gui-server-rpc", post(port, rpc, {"input": {}}, AUTHORIZATION),
          response({"output": {"marker": "DESKTOP42", "count": 1}}))
    updated_code = original + "\n// Fixture bundle revision λ\n"
    with ExitStack() as stack:
        stream, _ = subscribe(stack, port, event_path(urlencode({"types": UPDATED})))
        replace(file, updated_code)
        event = read_event(stream)
        check("gui-reload-event", (event["type"], event.get("location"), "durable" in event),
              (UPDATED, {"directory": str(directory)}, False))
    def reloaded_bundle():
        reply = bundle()
        data = reply.get("body", {}).get("data", {})
        if data.get("code") == updated_code and data.get("revision") != previous:
            return reply

    reloaded = until(reloaded_bundle, "new GUI bundle revision", timeout=5)
    revision = match("gui-reloaded-bundle", reloaded, updated_code, options)
    check("gui-revision-changed", revision != previous, True)
    check("gui-rpc-after-bundle-reload", post(port, rpc, {"input": {}}, AUTHORIZATION),
          response({"output": {"marker": "DESKTOP42", "count": 2}}))

    def failed_source():
        rows = fixture_request(port, scoped(CATALOG, directory), AUTHORIZATION)["body"]["data"]
        return next((row for row in rows if row["source"].get("path") == str(package)
                     and row["state"]["status"] == "failed"), None)

    replace(dependency, 'throw new Error("fixture dependency rejected"); export const marker = "";\n')
    failed = until(failed_source, "plugin dependency failure", timeout=8)
    check("source-failed-import", (failed.get("id"), failed["features"], bool(failed["state"].get("error"))),
          (None, {"server": True}, True))
    check("source-last-good-rpc", post(port, rpc, {"input": {}}, AUTHORIZATION),
          response({"output": {"marker": "DESKTOP42", "count": 3}}))

    def wait_marker(marker):
        def observed():
            reply = post(port, rpc, {"input": {}}, AUTHORIZATION)
            if reply.get("body", {}).get("output", {}).get("marker") == marker:
                return reply

        return until(observed, "plugin RPC marker " + marker, timeout=8)["status"]

    replace(dependency, 'export const marker = "DESKTOP43";\n')
    check("source-repaired-rpc", wait_marker("DESKTOP43"), 200)
    check("source-failure-cleared",
          until(lambda: failed_source() is None, "cleared dependency failure", timeout=8), True)

    incoming = copytree(package, package.with_name("GUI incoming"))
    (incoming / dependency.name).write_text('export const marker = "DESKTOP44";\n')
    package.rename(package.with_name("GUI retired"))
    incoming.rename(package)
    check("source-directory-replaced", wait_marker("DESKTOP44"), 200)

    def check_second_edit(label):
        replace(dependency, 'export const marker = "DESKTOP45";\n')
        check(label, wait_marker("DESKTOP45"), 200)

    if not reopen_source_watch:
        check_second_edit("source-directory-watch-rearmed")

    check("gui-eviction", fixture_request(port, scoped("/api/debug/location", directory), AUTHORIZATION, method="DELETE"),
          {"status": 204, "media_type": None})
    check("gui-evicted-scope", bundle(), missing(GUI_ID))
    activate_fixture_plugin(port, directory)
    if reopen_source_watch:
        check_second_edit("source-directory-edit-after-reopen")
    match("gui-reopened-scope", bundle(), updated_code, options)
    check("source-config-untouched", sha256(config) == config_digest, True)


def collect(daemon, state, report):
    records, events, normalized, failures = {}, [], {}, []
    report.update(http=records, events=events, normalized=normalized, expectation_failures=failures)

    def request(label, path, *, method="GET", body=None, wire=None, auth=AUTHORIZATION, expected=200):
        encoded = json.dumps(body, ensure_ascii=False) if body is not None else wire
        headers = {"Accept": "application/json"}
        if encoded is not None:
            headers["Content-Type"] = "application/json"
        if auth is not None:
            headers["Authorization"] = auth
        with closing(HTTPConnection(HOST, port, timeout=10)) as conn:
            conn.request(method, path, encoded.encode() if encoded is not None else None, headers)
            reply = conn.getresponse()
            raw = reply.read().decode()
            media = reply.headers.get_content_type() if reply.getheader("Content-Type") else None
            result = {"status": reply.status, "media_type": media}
            if raw:
                result["body"] = json.loads(raw) if media == "application/json" else raw
            if challenge := reply.getheader("WWW-Authenticate"):
                result["www_authenticate"] = challenge
        records[label] = {"request": {"method": method, "path": path, "body": encoded,
                                      "auth": "fixture" if auth == AUTHORIZATION else "wrong" if auth else "none"}, **result}
        if isinstance(expected, tuple):
            status, data = expected
            want = {"status": status, "media_type": None if status == 204 else "application/json"}
            if data is not None:
                want["body"] = data
            if status == 401:
                want["www_authenticate"] = 'Basic realm="Secure Area"'
            if result != want:
                failures.append(f"{label}: expected {want!r}, got {result!r}")
        elif reply.status != expected or media != "application/json" or "body" not in result:
            raise ValueError(f"{label}: expected HTTP {expected} application/json, got {result!r}")
        return result

    def check(label, actual, expected):
        normalized[label] = actual
        if (problem := difference(actual, expected)) is not None:
            failures.append(f"{label}: {problem}")

    def inventory(label, directory, *, active=False):
        body = request(label, scoped(CATALOG, directory))["body"]
        rows = body["data"]
        # Stock also loads bundled plugins. Compare the unchanged external plugin.
        if active:
            rows = [row for row in rows if row.get("id") == PLUGIN_ID]
        expected = [{"id": PLUGIN_ID, "source": {"type": "local", "path": str(PLUGIN)},
                     "state": {"status": "active"}, "features": {"server": True}}] if active else []
        check(label, {"location": body["location"]["directory"] == str(directory), "entries": rows},
              {"location": True, "entries": expected})

    def next_event(test):
        for _ in range(48):
            event = read_event(stream)
            events.append(event)
            if test(event):
                return event
        raise ValueError("timed out waiting for a plugin or prompt event")

    def default_invocation(label, directory, delivery):
        session_id = "ses_plugin_fixture_" + label
        session = f"/api/session/{session_id}"
        # An unavailable model keeps this focused on admission. The released SDK smoke covers a complete model turn.
        request("create-" + label, "/api/session", method="POST", body={
            "id": session_id, "title": label, "location": {"directory": str(directory)},
            "model": {"providerID": "unconfigured-fixture-provider", "id": "unconfigured-fixture-model"},
        })
        text = "Fixture marker " + label
        command = {"name": COMMAND, "text": text, **delivery}
        request("invoke-" + label, session + "/command", method="POST", body=command, expected=(204, None))
        event = next_event(lambda event: event["type"] == ENQUEUED and event["data"]["sessionID"] == session_id)
        check("admission-" + label, {
            "location": event["location"]["directory"] == str(directory),
            "aggregate": event["durable"]["aggregateID"] == session_id,
            "version": event["durable"]["version"], "item": event["data"]["item"],
        }, {"location": True, "aggregate": True, "version": 1,
            "item": {"type": "user", "delivery": "steer", "payload": {"text": "Portable extension transformed: " + text}}})
        return {"sessionID": session_id, "text": text}

    config = {"plugins": [{"package": str(PLUGIN)}]}
    with server(daemon.binary, daemon.settings, state, state.parent / (state.name + ".log"), "Plugin primary λ",
                model_config=config) as (port, primary, environment), ExitStack() as stack:
        alternate = primary.parent / "Plugin alternate λ"
        initialize_workspace(alternate, environment)
        missing = alternate / "missing plugin scope λ"
        missing_error = {"_tag": "LocationNotFoundError", "location": {"directory": str(missing)},
                         "message": f"Location not found: {missing}"}
        unauthorized = {"_tag": "UnauthorizedError", "message": "Authentication required"}
        stream, _ = subscribe(stack, port, event_path(urlencode([("types", UPDATED), ("types", ENQUEUED)])))

        request("auth-before-location", scoped(CATALOG, missing), auth=None, expected=(401, unauthorized))
        request("wrong-auth", scoped(CATALOG, primary), auth=f"Basic {credential(password='wrong')}", expected=(401, unauthorized))
        request("missing-catalog-scope", scoped(CATALOG, missing), expected=(404, missing_error))
        request("invalid-catalog-scope", CATALOG + "?location=relative",
                expected=(400, invalid('Expected object\n  at ["location"]', "Query")))
        request("missing-rpc-scope-before-payload", scoped(RPC + "/status", missing), method="POST",
                wire="{", expected=(404, missing_error))

        initial = {"output": {"command": COMMAND, "last": None}}
        projects = []
        for label, directory in (("primary", primary), ("alternate", alternate)):
            inventory(label + "-cold", directory)
            activate_fixture_plugin(port, directory)
            inventory(label + "-active", directory, active=True)
            command_list = request(label + "-commands", scoped("/api/command", directory))["body"]
            check(label + "-command-registered",
                  [row for row in command_list["data"] if row.get("name") == COMMAND],
                  [{"name": COMMAND, "description": "Run the portable fixture extension"}])
            event = next_event(lambda event: event["type"] == UPDATED and event["location"]["directory"] == str(directory))
            check(label + "-activation", {"data": event["data"], "volatile": "durable" not in event,
                                          "event_id": event["id"].startswith("evt_"), "clock": type(event.get("created")) is int},
                  {"data": {}, "volatile": True, "event_id": True, "clock": True})
            request(label + "-rpc-registered", scoped(RPC + "/status", directory), method="POST",
                    body={"input": {}}, expected=(200, initial))
            projects.append(request("project-" + label, scoped("/api/location", directory))["body"]["project"]["id"])
        check("distinct-projects", projects[0] != projects[1], True)
        for label, wire, want in (
            ("no-body", None, invalid("Expected Rpc.Input")),
            ("malformed", "{", invalid("Expected a valid JSON body")),
            ("nonobject", "null", invalid("Expected Rpc.Input")),
            ("omitted-input", "{}", rpc_error("invalid_input", "Expected object")),
            ("invalid-input", '{"input":null}', rpc_error("invalid_input", "Expected object")),
            ("extra-inner", '{"input":{"unexpected":true}}', rpc_error("invalid_input", 'Expected never\n  at ["unexpected"]')),
        ):
            request("rpc-" + label, scoped(RPC + "/status", primary), method="POST", wire=wire, expected=(400, want))
        request("rpc-extra-outer-ignored", scoped(RPC + "/status", primary), method="POST",
                body={"input": {}, "ignored": True}, expected=(200, initial))
        request("rpc-unknown-namespace", scoped("/api/rpc/undefined-fixture/status", primary), method="POST", body={"input": {}},
                expected=(400, rpc_error("unavailable", "RPC is unavailable: undefined-fixture")))
        request("rpc-unknown-method", scoped(RPC + "/missing", primary), method="POST", body={"input": {}},
                expected=(400, rpc_error("method_not_found", f"Unknown RPC method: {PLUGIN_ID}.missing")))

        default_invocation("omitted", primary, {})
        last = {**default_invocation("nullable", alternate, {"delivery": None}), "count": 2}
        for label, directory in (("primary", primary), ("alternate", alternate)):
            request(label + "-rpc-shared-marker", scoped(RPC + "/status", directory), method="POST",
                    body={"input": {}}, expected=(200, {"output": {"command": COMMAND, "last": last}}))

        request("evict-primary", scoped("/api/debug/location", primary), method="DELETE", expected=(204, None))
        inventory("primary-after-eviction", primary)
        inventory("alternate-after-eviction", alternate, active=True)
        activate_fixture_plugin(port, primary)
        request("primary-rpc-after-eviction", scoped(RPC + "/status", primary), method="POST",
                body={"input": {}}, expected=(200, {"output": {"command": COMMAND, "last": last}}))
        request("reload-plugin-locations", "/api/location/reload", method="POST", expected=(204, None))
        for label, directory in (("primary", primary), ("alternate", alternate)):
            activate_fixture_plugin(port, directory)
            request(label + "-rpc-after-reload", scoped(RPC + "/status", directory), method="POST",
                    body={"input": {}}, expected=(200, {"output": {"command": COMMAND, "last": last}}))
        check_skill_plugin(port, primary.parent / "Plugin skill λ", primary, environment, check)
        # Stock 2.4.5 retains the Linux watch on the renamed external package directory.
        # Reopening the location recreates its watch. Go requires automatic watch rearming.
        check_gui_plugins(port, primary.parent / "Plugin GUI λ", primary, environment, check,
                          reopen_source_watch=daemon.source == "pinned-release" and sys.platform == "linux")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", required=True, type=Path)
    parser.add_argument("--candidate", type=Path)
    parser.add_argument("--candidate-config", type=Path)
    parser.add_argument("--stock-control", action="store_true")
    parser.add_argument("--bun", type=Path, help=f"optional Bun {BUN_VERSION} executable; otherwise use PATH")
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    if args.stock_control:
        if args.candidate or args.candidate_config:
            parser.error("--stock-control cannot be combined with a candidate")
    elif not args.candidate or not args.candidate_config:
        parser.error("--candidate and --candidate-config are required without --stock-control")
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix="opcode42-v2-plugin-") as temporary:
        root = Path(temporary).resolve()
        if args.bun:
            bun = args.bun.resolve(strict=True)
            if subprocess.check_output([bun, "--version"], text=True).strip() != BUN_VERSION:
                parser.error(f"--bun requires Bun {BUN_VERSION}")
            bin_dir = root / "runtime"
            bin_dir.mkdir()
            (bin_dir / "bun").symlink_to(bun)
            os.environ["PATH"] = str(bin_dir) + os.pathsep + os.environ["PATH"]
        oracle = select_daemon(args.oracle, None, root)
        candidate = oracle if args.stock_control else select_daemon(args.candidate, args.candidate_config, root)
        for label, daemon in (("oracle", oracle), ("candidate", candidate)):
            report = results[label] = daemon.evidence()
            try:
                collect(daemon, root / label, report)
            except (OSError, ValueError, RuntimeError, KeyError, HTTPException) as error:
                failures.append(f"{label}: {error}")
            failures.extend(f"{label}: {problem}" for problem in report.get("expectation_failures", []))
    report = {**results, "fixture_sha256": {name: sha256(PLUGIN / name) for name in ("package.json", "server.js")},
              "skill_fixture_sha256": {name: sha256(SKILL_PLUGIN / name) for name in ("package.json", "server.js")},
              "gui_fixture_sha256": {path.name: sha256(path) for path in GUI_PLUGIN.iterdir() if path.is_file()},
              "comparison": "Checks typed HTTP responses, scoped plugin registration, command admission, and skill transforms. The skill check covers the built-in IDs and their order. Generated event fields and transcripts from full model turns are outside this comparison.",
              "failures": failures}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n")
    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    skill_checks = sum(name.startswith("skill-") for name in results["oracle"]["normalized"])
    gui_checks = sum(name.startswith("gui-") for name in results["oracle"]["normalized"])
    source_checks = sum(name.startswith("source-") for name in results["oracle"]["normalized"])
    print(f"Native plugin fixture passed {len(results['oracle']['http'])} paired HTTP probes, "
          f"{skill_checks} skill, {gui_checks} GUI, and {source_checks} source reload checks. Evidence: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
