#!/usr/bin/env python3
"""Run the V2 session and event pilot against the pinned release or a local candidate."""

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
from v2_daemon import Daemon, ORACLE, select_daemon


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("daemon_file", type=Path, help="local pinned release archive or explicit candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch a local candidate using this V2 launch JSON")
    parser.add_argument("output", type=Path)
    parser.add_argument("--workload", type=Path, default=ROOT / "bench/workloads/session-events-pilot.v1.json")
    parser.add_argument("--cgroup-parent", type=Path, help="optional writable delegated Linux cgroup v2 parent")
    args = parser.parse_args()

    oracle = json.loads((ROOT / "conformance/rewrite/oracles.json").read_bytes())[ORACLE]
    arch = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{arch}"
    archive = oracle["archives"].get(host)
    if not archive:
        parser.error(f"no OpenCode 2.4.5 archive pinned for {host}")

    with tempfile.TemporaryDirectory(prefix="opcode42-session-events-daemon-") as temp:
        directory = Path(temp)
        try:
            if args.candidate_config is None:
                binary = install_binary(args.daemon_file.resolve(strict=True), archive, directory)
                daemon = Daemon(binary, {**oracle["capture"], "version": ORACLE.removeprefix("v")}, "pinned-release")
            else:
                daemon = select_daemon(args.daemon_file, args.candidate_config, directory)
        except (OSError, ValueError) as error:
            parser.error(str(error))

        evidence = daemon.evidence()
        launch = {
            **evidence["daemon"],
            "binary_sha256": evidence["binary_sha256"],
            "password_env": daemon.settings["password_env"],
        }
        provenance = {
            "tag": oracle["tag"], "commit": oracle["commit"], "platform": host,
            "schema_sha256": oracle["openapi"]["sha256"],
        }
        if daemon.source == "pinned-release":
            provenance.update(archive_sha256=archive["sha256"], binary_sha256=launch["binary_sha256"])
        args.output.mkdir(parents=True, exist_ok=True)
        result = subprocess.run(
            ["go", "test", "-tags", "bench", "-run", "^TestV2SessionEventsPilot$", "-count=1", "-v", "./bench"],
            cwd=ROOT, env=dict(
                os.environ, OPCODE42_PILOT_BINARY=str(daemon.binary), OPCODE42_PILOT_OUTPUT=str(args.output.resolve()),
                OPCODE42_PILOT_WORKLOAD=str(args.workload.resolve(strict=True)),
                OPCODE42_PILOT_PROVENANCE=json.dumps(provenance),
                OPCODE42_PILOT_LAUNCH=json.dumps(launch),
                OPCODE42_PILOT_CGROUP_PARENT=str(args.cgroup_parent.absolute()) if args.cgroup_parent else "",
            ),
        )
        if not daemon.binary.is_file() or sha256(daemon.binary) != launch["binary_sha256"]:
            raise SystemExit("the daemon executable changed during the benchmark")
        result.check_returncode()


if __name__ == "__main__":
    main()
