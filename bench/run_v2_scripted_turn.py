#!/usr/bin/env python3
"""Measure the same scripted V2 workload on the pinned release and a candidate."""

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
from capture import sha256
from v2_daemon import ORACLE, select_daemon


def launch_record(daemon):
    evidence = daemon.evidence()
    return {
        **evidence["daemon"],
        "binary_sha256": evidence["binary_sha256"],
        "password_env": daemon.settings["password_env"],
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 reference archive")
    parser.add_argument("output", type=Path, help="directory for logs, request traces, and reports")
    parser.add_argument("--candidate", type=Path, help="local V2 candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for --candidate")
    parser.add_argument("--workload", type=Path, default=ROOT / "bench/workloads/streamed-text.v1.json")
    parser.add_argument("--pairs", type=int, default=1, help="fresh runs of each selected daemon")
    parser.add_argument("--turns", type=int, default=12, help="measured turns in each fresh run")
    parser.add_argument("--without-browser", action="store_true", help="exclude the built-in Browser plugin from both daemons")
    parser.add_argument("--cgroup-parent", type=Path, help="optional writable delegated Linux cgroup v2 parent")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    if args.pairs < 1 or args.turns < 1:
        parser.error("pairs and turns must be positive")

    oracle = json.loads((ROOT / "conformance/rewrite/oracles.json").read_bytes())[ORACLE]
    arch = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{arch}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no OpenCode archive pinned for {host}")

    with tempfile.TemporaryDirectory(prefix="opcode42-scripted-lanes-") as temporary:
        state = Path(temporary)
        try:
            archive_digest = sha256(args.archive)
            if archive_digest != metadata["sha256"]:
                parser.error("reference requires the checksum-pinned release archive")
            reference = select_daemon(args.archive, None, state)
            daemons = [reference]
            if args.candidate is not None:
                daemons.append(select_daemon(args.candidate, args.candidate_config, state))
            workload = args.workload.resolve(strict=True)
        except (OSError, ValueError) as error:
            parser.error(str(error))
        targets = [{"binary": str(daemon.binary), "launch": launch_record(daemon)} for daemon in daemons]

        settings = state / "options.json"
        settings.write_text(json.dumps({
            "targets": targets, "workload": str(workload), "turns": args.turns, "pairs": args.pairs,
            "without_browser": args.without_browser,
            "cgroup_parent": str(args.cgroup_parent.resolve()) if args.cgroup_parent else "",
            "oracle": {
                "tag": oracle["tag"], "commit": oracle["commit"], "platform": host,
                "schema_sha256": oracle["openapi"]["sha256"], "archive_sha256": archive_digest,
                "binary_sha256": targets[0]["launch"]["binary_sha256"],
            },
        }))
        args.output.mkdir(parents=True, exist_ok=True)
        run = subprocess.run(
            ["go", "test", "-tags", "bench", "-run", "^TestV2ScriptedTurn$", "-count=1", "-v", "-timeout", "1h", "./bench"],
            cwd=ROOT, env=dict(os.environ, OPCODE42_SCRIPTED_TURN_OPTIONS=str(settings),
                               OPCODE42_SCRIPTED_TURN_OUTPUT=str(args.output.resolve())),
        )
        for daemon, target in zip(daemons, targets):
            if not daemon.binary.is_file() or sha256(daemon.binary) != target["launch"]["binary_sha256"]:
                raise SystemExit("a measured daemon executable changed during the run")
        run.check_returncode()


if __name__ == "__main__":
    main()
