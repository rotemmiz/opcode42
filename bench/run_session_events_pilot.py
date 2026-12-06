#!/usr/bin/env python3
"""Verify a local OpenCode 2.4.5 archive and run the session/event pilot."""

import argparse
import json
import os
from pathlib import Path
import platform
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
sys.dont_write_bytecode = True
sys.path.insert(0, str(ROOT / "conformance" / "rewrite"))
from capture import install_binary, sha256


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="local pinned release archive")
    parser.add_argument("output", type=Path)
    parser.add_argument("--workload", type=Path, default=ROOT / "bench/workloads/session-events-pilot.v1.json")
    parser.add_argument("--cgroup-parent", type=Path, help="optional writable delegated Linux cgroup v2 parent")
    args = parser.parse_args()

    oracle = json.loads((ROOT / "conformance/rewrite/oracles.json").read_bytes())["v2.4.5"]
    arch = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{arch}"
    archive = oracle["archives"].get(host)
    if not archive:
        parser.error(f"no OpenCode 2.4.5 archive pinned for {host}")

    with tempfile.TemporaryDirectory(prefix="opcode42-session-events-oracle-") as temp:
        binary = install_binary(args.archive.resolve(strict=True), archive, Path(temp))
        provenance = {
            "tag": oracle["tag"], "commit": oracle["commit"], "platform": host,
            "archive_sha256": archive["sha256"], "binary_sha256": sha256(binary),
            "schema_sha256": oracle["openapi"]["sha256"],
        }
        args.output.mkdir(parents=True, exist_ok=True)
        subprocess.run(
            ["go", "test", "-tags", "bench", "-run", "^TestV2SessionEventsPilot$", "-count=1", "-v", "./bench"],
            cwd=ROOT, check=True, env=dict(
                os.environ, OPCODE42_PILOT_BINARY=str(binary), OPCODE42_PILOT_OUTPUT=str(args.output.resolve()),
                OPCODE42_PILOT_WORKLOAD=str(args.workload.resolve(strict=True)),
                OPCODE42_PILOT_PROVENANCE=json.dumps(provenance),
                OPCODE42_PILOT_CGROUP_PARENT=str(args.cgroup_parent.absolute()) if args.cgroup_parent else "",
            ),
        )


if __name__ == "__main__":
    main()
