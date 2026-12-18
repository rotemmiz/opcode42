#!/usr/bin/env python3
"""Generate the release operation ledger and event type inventory from pinned V2."""

import argparse
import csv
import hashlib
import io
import json
from pathlib import Path

ROOT = Path(__file__).resolve().parent
VERSION = "v2.4.5"
METHODS = {"get", "post", "put", "patch", "delete", "head", "options", "trace"}
GROUPS = {
    "Core": "config debug event flag location server",
    "Sessions": "form permission session",
    "Storage": "migration",
    "Workspace": "fs project reference vcs worktree",
    "Terminal": "persistentPty pty shell",
    "Providers": "credential generate integration model provider usage voice",
    "Tools": "agent command mcp skill websearch",
    "Plugins": "plugin rpc",
    "Extended services": "artifacts automation blob browser job machine media push space",
}
OWNERS = {group: team for team, groups in GROUPS.items() for group in groups.split()}

# These runners compare the Go listener with the release. A listed operation
# has live candidate coverage and may still have open release cases.
CANDIDATE_FIXTURES = {
    "../../android/e2e/v2_fixture.py": (
        "agent.list command.list experimental.session.export fs.find model.list model.default provider.list "
        "session.command session.diff session.revert.clear session.revert.commit session.revert.stage"
    ),
    "../../tools/tui-shots/capture-native-v2.py": "worktree.create worktree.list",
    "v2_bootstrap_fixture.py": "server.info location.get",
    "v2_heap_dump_fixture.py": "debug.heapDump",
    "v2_pairing_fixture.py": "server.pair server.connect",
    "capture_android_push.py": (
        "experimental.push.get experimental.push.device.register experimental.push.device.update "
        "experimental.push.device.remove experimental.push.device.session.set experimental.push.device.session.remove "
        "experimental.push.session.set experimental.push.session.remove experimental.push.settings.set"
    ),
    "v2_decision_fixture.py": (
        "form.list session.form.list session.form.create session.form.get session.form.cancel session.form.reply "
        "permission.request.list permission.saved.list permission.saved.update permission.saved.remove "
        "session.permission.list session.permission.create session.permission.get session.permission.reply"
    ),
    "v2_project_catalog_fixture.py": "project.list project.update",
    "v2_worktree_fixture.py": "worktree.create worktree.list worktree.remove worktree.refresh",
    "v2_filesystem_reads_fixture.py": "fs.list fs.read",
    "v2_filesystem_changes_fixture.py": "experimental.fs.watch experimental.fs.unwatch experimental.fs.write",
    "v2_vcs_metadata_fixture.py": "vcs.get vcs.base vcs.branch.list",
    "v2_vcs_init_fixture.py": "vcs.init",
    "v2_reference_fixture.py": "reference.list",
    "v2_vcs_changes_fixture.py": "vcs.status vcs.diff",
    "v2_pty_fixture.py": "pty.list pty.create pty.get pty.update pty.remove pty.connect.token pty.connect",
    "v2_persistent_pty_fixture.py": (
        "experimental.persistentPty.list experimental.persistentPty.create experimental.persistentPty.read "
        "experimental.persistentPty.get experimental.persistentPty.update experimental.persistentPty.remove "
        "experimental.persistentPty.snapshot experimental.persistentPty.connectToken "
        "experimental.persistentPty.handoff experimental.persistentPty.shutdown"
    ),
    "capture_v2_persistent_restart.py": "experimental.persistentPty.connect",
    "v2_session_shell_fixture.py": "session.shell session.environment",
    "v2_shell_fixture.py": "shell.list shell.create shell.get shell.remove shell.output",
    "v2_session_reads_fixture.py": "session.list session.get session.active",
    "v2_session_stats_fixture.py": "experimental.session.stats",
    "v2_session_log_fixture.py": "experimental.session.log",
    "v2_migration_fixture.py": "experimental.migration.v1.status",
    "v2_transcript_history_fixture.py": "session.message.list session.message.get session.context",
    "v2_session_write_fixture.py": (
        "session.create session.fork experimental.session.import session.switchAgent session.switchModel session.view"
    ),
    "v2_instruction_fixture.py": (
        "experimental.session.instructions.entry.list experimental.session.instructions.entry.put "
        "experimental.session.instructions.entry.remove session.generate session.compact session.background"
    ),
    "v2_plugin_fixture.py": "plugin.list plugin.gui rpc.call skill.list experimental.skill.file",
    "v2_plugin_registry_fixture.py": "plugin.check plugin.update",
    "v2_mcp_fixture.py": "mcp.list mcp.resource.catalog",
    "v2_machine_ticket_fixture.py": "experimental.machine.file.ticket",
    "v2_machine_link_fixture.py": (
        "experimental.machine.add experimental.machine.list experimental.machine.link "
        "experimental.machine.remove experimental.machine.file.read experimental.machine.file.list experimental.machine.update"
    ),
    "v2_client_mcp_fixture.py": "experimental.mcp.client experimental.mcp.client.token",
    "v2_browser_tunnel_fixture.py": "experimental.browser.tunnel",
    "v2_mcp_lifecycle_fixture.py": (
        "experimental.mcp.add experimental.mcp.remove experimental.mcp.connect experimental.mcp.disconnect "
        "skill.list experimental.skill.file"
    ),
    "v2_config_fixture.py": "config.get experimental.config.update experimental.flag.get",
    "v2_catalog_details_fixture.py": "config.shells agent.get provider.get skill.list experimental.skill.file",
    "v2_well_known_fixture.py": "experimental.integration.wellknown.add",
    "v2_websearch_fixture.py": "websearch.providers websearch.query",
    "v2_voice_fixture.py": "experimental.voice.models experimental.voice.session",
    "v2_job_fixture.py": "experimental.job.list experimental.job.cancel",
    "v2_session_image_fixture.py": "experimental.job.list experimental.job.cancel",
    "v2_session_video_fixture.py": "experimental.job.list experimental.job.cancel",
    "v2_codemode_job_fixture.py": "experimental.job.list experimental.job.cancel session.background",
    "capture_v2_automations.py": (
        "experimental.automation.list experimental.automation.get experimental.automation.pause "
        "experimental.automation.resume experimental.automation.delete experimental.automation.create "
        "experimental.automation.run"
    ),
    "v2_automation_prompt_fixture.py": "experimental.automation.create experimental.automation.run",
    "v2_credential_fixture.py": "credential.list credential.create credential.update credential.activate credential.remove",
    "v2_usage_fixture.py": "experimental.usage.limits integration.oauth.connect integration.oauth.status",
    "v2_artifact_fixture.py": (
        "experimental.artifacts.providers experimental.artifacts.list experimental.artifacts.create "
        "experimental.artifacts.get experimental.artifacts.update experimental.artifacts.delete experimental.artifacts.view"
    ),
    "v2_integration_fixture.py": (
        "integration.list integration.get integration.connect.key integration.connect.external "
        "integration.command.connect integration.command.cancel integration.command.status "
        "integration.oauth.connect integration.oauth.cancel integration.oauth.status integration.oauth.complete"
    ),
    "v2_generate_text_fixture.py": "experimental.generate.text experimental.generate.textLegacy",
    "v2_generate_decisions_fixture.py": "experimental.generate.decisions",
    "v2_generate_image_fixture.py": "experimental.generate.image",
    "v2_generate_video_fixture.py": "experimental.generate.video.create experimental.generate.video.get",
    "v2_session_media_fixture.py": "experimental.media.get",
    "v2_blob_fixture.py": (
        "experimental.blob.list experimental.blob.create experimental.blob.get "
        "experimental.blob.update experimental.blob.remove experimental.blob.content"
    ),
    "v2_space_fixture.py": (
        "experimental.space.write experimental.space.sync experimental.space.reset "
        "experimental.space.subscribe experimental.space.unsubscribe"
    ),
    "v2_location_lifecycle_fixture.py": "debug.location.list debug.location.evict location.reload",
    "v2_event_bootstrap_fixture.py": "event.subscribe session.update session.remove",
    "v2_prompt_admission_fixture.py": (
        "session.prompt session.synthetic session.inbox.list session.inbox.update session.inbox.cancel "
        "session.interrupt experimental.session.wait experimental.session.skill session.move"
    ),
}


def operation_document():
    manifest = json.loads((ROOT / "oracles.json").read_bytes())
    reference = manifest[VERSION]["openapi"]
    content = (ROOT / reference["path"]).read_bytes()
    if hashlib.sha256(content).hexdigest() != reference["sha256"]:
        raise ValueError(f"{reference['path']}: SHA-256 differs from oracles.json")
    document = json.loads(content)
    operations = [
        (path, method.upper(), operation)
        for path, methods in sorted(document["paths"].items())
        for method, operation in sorted(methods.items())
        if method in METHODS
    ]
    ids = {operation["operationId"] for _, _, operation in operations}
    if len(operations) != reference["operation_count"] or len(ids) != len(operations):
        raise ValueError("the pinned operation count or unique IDs do not match")
    return document, operations


def recorded_fixtures():
    evidence = {}
    for path in sorted((ROOT / "fixtures").glob("*.json")):
        capture = json.loads(path.read_bytes())
        if capture.get("oracle") != VERSION:
            continue
        for probe in capture.get("probes", []) + capture.get("http", []):
            operation = probe.get("operation_id", probe.get("operationID"))
            if operation:
                evidence.setdefault(operation, set()).add(path.relative_to(ROOT).as_posix())
    return evidence


def generate(document, operations):
    evidence = recorded_fixtures()
    candidate = {}
    known_ids = {operation["operationId"] for _, _, operation in operations}
    for fixture, names in CANDIDATE_FIXTURES.items():
        if not (ROOT / fixture).is_file():
            raise ValueError(f"missing candidate fixture: {fixture}")
        for name in names.split():
            if name not in known_ids:
                raise ValueError(f"{fixture}: unknown operation {name}")
            candidate.setdefault(name, set()).add(fixture)
    out = io.StringIO(newline="")
    writer = csv.writer(out, delimiter="\t", lineterminator="\n")
    writer.writerow(["oracle", "operation_id", "method", "path", "owner", "scope",
                     "declared_responses", "declared_auth", "oracle_fixtures", "candidate_fixtures", "opcode_binding"])
    for path, method, operation in operations:
        name = operation["operationId"]
        group = name.removeprefix("experimental.").split(".", 1)[0]
        if group not in OWNERS:
            raise ValueError(f"{name}: operation needs a package owner")
        security = operation.get("security", document.get("security", []))
        schemes = sorted({scheme for requirement in security for scheme in requirement})
        writer.writerow([
            VERSION, name, method, path, OWNERS[group],
            "experimental" if name.startswith("experimental.") else "standard",
            ",".join(sorted(operation["responses"])), ",".join(schemes),
            ",".join(sorted(evidence.get(name, ()))),
            ",".join(sorted(candidate.get(name, ()))),
            "v2-native-opt-in" if name in candidate else "v2-listener-pending",
        ])
    return out.getvalue()


def event_types(document):
    parameters = document["paths"]["/api/event"]["get"]["parameters"]
    schema, = (parameter["schema"] for parameter in parameters if parameter["name"] == "types")
    literals, rpc, array = schema["anyOf"]
    if array["items"]["anyOf"] != [literals, rpc] or rpc["pattern"] != r"^rpc\.[\s\S]*?$":
        raise ValueError("the pinned event filter schema changed")
    return json.dumps(literals["enum"], indent=2) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="verify the checked-in outputs")
    args = parser.parse_args()
    document, operations = operation_document()
    outputs = {
        ROOT / "operations.tsv": generate(document, operations),
        ROOT.parent.parent / "internal/serverv2/event_types.json": event_types(document),
    }
    for path, expected in outputs.items():
        if not args.check:
            path.write_text(expected)
        elif not path.is_file() or path.read_text() != expected:
            parser.exit(1, f"{path.name} is stale. Run python3 conformance/rewrite/generate.py\n")


if __name__ == "__main__":
    main()
