#!/usr/bin/env python3
"""Generate the release operation ledger from the pinned V2 OpenAPI document."""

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


def generate():
    document, operations = operation_document()
    evidence = recorded_fixtures()
    out = io.StringIO(newline="")
    writer = csv.writer(out, delimiter="\t", lineterminator="\n")
    writer.writerow(["oracle", "operation_id", "method", "path", "owner", "scope",
                     "declared_responses", "declared_auth", "oracle_fixtures", "opcode_binding"])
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
            ",".join(sorted(evidence.get(name, ()))), "v2-listener-pending",
        ])
    return out.getvalue()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="verify the checked-in ledger")
    args = parser.parse_args()
    output = ROOT / "operations.tsv"
    ledger = generate()
    if not args.check:
        output.write_text(ledger)
    elif not output.is_file() or output.read_text() != ledger:
        parser.exit(1, "operations.tsv is stale. Run python3 conformance/rewrite/generate.py\n")


if __name__ == "__main__":
    main()
