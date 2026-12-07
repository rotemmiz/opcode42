#!/usr/bin/env python3
"""Run V2 session and event or lifecycle workloads against the pinned release or a candidate."""

import argparse
import json
import os
from pathlib import Path
import platform
import shutil
import signal
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
sys.dont_write_bytecode = True
sys.path.insert(0, str(ROOT / "conformance" / "rewrite"))
from capture import install_binary, sha256
from v2_daemon import Daemon, ORACLE, select_daemon


def stage_soak_plugin(directory):
    bun = shutil.which("bun")
    if not bun or subprocess.check_output([bun, "--version"], text=True).strip() != "1.4.4":
        raise ValueError("The soak plugin requires Bun 1.4.4 on PATH")
    source = ROOT / "packages/opcode42-plugin-host/v2-probe"
    stage = directory / "soak-plugin"
    stage.mkdir()
    for name in ("package.json", "bun.lock"):
        shutil.copyfile(source / name, stage / name)
    plugin = stage / "fixtures/worktree"
    shutil.copytree(source / "fixtures/worktree", plugin)
    if sha256(plugin / "index.ts") != "693883a6d4b8bf9a28bfdec9e016012822b60c8bcbe27ec716aecf4e8aecd8c3":
        raise ValueError("The unchanged worktree plugin differs from its pinned digest")
    home = stage / "home"
    home.mkdir()
    subprocess.run(
        [bun, "install", "--frozen-lockfile", "--ignore-scripts", "--registry", "https://registry.npmjs.org"],
        cwd=stage, env={"PATH": os.environ["PATH"], "HOME": str(home)}, check=True,
    )
    return plugin, {"source_sha256": sha256(plugin / "index.ts"),
                    "lock_sha256": sha256(stage / "bun.lock"), "bun": "1.4.4"}


def run_long_workload(directory, env, test):
    suite = directory / "v2-benchmark.test"
    subprocess.run(["go", "test", "-tags", "bench", "-c", "-o", suite, "./bench"], cwd=ROOT, check=True)

    def stop(signum, _frame):
        raise SystemExit(128 + signum)

    previous = signal.signal(signal.SIGTERM, stop)
    try:
        with subprocess.Popen(
            [suite, "-test.run", test, "-test.v", "-test.timeout", "4h"],
            env=env, cwd=ROOT / "bench", start_new_session=True,
        ) as process:
            try:
                return process.wait()
            finally:
                if process.poll() is None:
                    process.terminate()
                    try:
                        process.wait(timeout=55)
                    except subprocess.TimeoutExpired:
                        process.kill()
                        process.wait()
    finally:
        signal.signal(signal.SIGTERM, previous)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("daemon_file", type=Path, help="local pinned release archive or explicit candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch a local candidate using this V2 launch JSON")
    parser.add_argument("output", type=Path)
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--soak", action="store_true", help="run the daemon lifecycle soak instead of the short pilot")
    modes.add_argument("--full-install-components", action="store_true",
                       help="measure unchanged plugins, local MCP, and both PTY modes at 1, 5, and 20 locations")
    parser.add_argument("--workload", type=Path, help="override the workload manifest")
    parser.add_argument("--cgroup-parent", type=Path, help="optional writable delegated Linux cgroup v2 parent")
    args = parser.parse_args()
    if args.full_install_components and args.workload:
        parser.error("--workload applies to the session/event pilot or soak")
    default = "session-events-soak.v1.json" if args.soak else "session-events-pilot.v1.json"
    workload = (args.workload or ROOT / "bench/workloads" / default).resolve(strict=True)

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
            plugin, plugin_provenance = stage_soak_plugin(directory) if args.soak or args.full_install_components else (None, None)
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
        if plugin_provenance is not None:
            provenance["worktree_plugin"] = plugin_provenance
        args.output.mkdir(parents=True, exist_ok=True)
        env = dict(
            os.environ, OPCODE42_PILOT_BINARY=str(daemon.binary), OPCODE42_PILOT_OUTPUT=str(args.output.resolve()),
            OPCODE42_PILOT_WORKLOAD=str(workload), OPCODE42_PILOT_SOAK_PLUGIN=str(plugin) if plugin else "",
            OPCODE42_PILOT_PROVENANCE=json.dumps(provenance), OPCODE42_PILOT_LAUNCH=json.dumps(launch),
            OPCODE42_PILOT_CGROUP_PARENT=str(args.cgroup_parent.absolute()) if args.cgroup_parent else "",
        )
        if args.soak:
            status = run_long_workload(directory, env, "^TestV2LifecycleSoak$")
        elif args.full_install_components:
            env.update(
                OPCODE42_PILOT_FULL_INSTALL="1", OPCODE42_PILOT_FIXTURE_PYTHON=str(Path(sys.executable).resolve()),
                OPCODE42_PILOT_MCP_FIXTURE=str(ROOT / "bench/fixtures/full-install/mcp_echo.py"),
                OPCODE42_PILOT_FIXTURE_EXTENSION=str(ROOT / "tools/tui-shots/fixture-v2-extension"),
            )
            status = run_long_workload(directory, env, "^TestV2FullInstallComponents$")
        else:
            status = subprocess.run(
                ["go", "test", "-tags", "bench", "-run", "^TestV2SessionEventsPilot$", "-count=1", "-v", "./bench"],
                cwd=ROOT, env=env,
            ).returncode
        if not daemon.binary.is_file() or sha256(daemon.binary) != launch["binary_sha256"]:
            raise SystemExit("the daemon executable changed during the benchmark")
        if status:
            raise SystemExit(status)


if __name__ == "__main__":
    main()
