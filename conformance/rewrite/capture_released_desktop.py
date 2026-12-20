#!/usr/bin/env python3
"""Run the pinned Linux ARM64 OpenCode Desktop remote journey in offline Docker."""

import argparse
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
from capture import ROOT, sha256
from released_server_transport_fixture import loopback_arguments
from v2_daemon import ORACLE, candidate_settings

REPO = ROOT.parents[1]
WORKLOAD = REPO / "bench/workloads/streamed-text.v1.json"
GUI_PLUGIN = ROOT / "fixtures/desktop-gui-rpc"
CONTAINER_ASSETS = "/opt/desktop-fixture"
OWNER_LABEL = "dev.opcode42.desktop-fixture"
WORKSPACE_ASSETS = ("bun", "opencode-pty", "rg", "opcode42-plugin-host/worker.ts")
DEPENDENCIES = (
    "xvfb xauth x11-utils xdotool imagemagick python3 iproute2 procps fonts-dejavu dbus-x11 "
    "libgtk-3-0t64 libnotify4 libnss3 libxss1 libasound2t64 libxtst6 libgbm1 libdrm2 "
    "libsecret-1-0 xdg-utils openbox tesseract-ocr-eng tesseract-ocr"
)


def docker(*arguments, **kwargs):
    return subprocess.run(["docker", *arguments], check=True, **kwargs)


def remove_container(name, token, output):
    inspect = subprocess.run(
        ["docker", "inspect", "--type", "container", "--format",
         '{{ index .Config.Labels "' + OWNER_LABEL + '" }}', name],
        capture_output=True, text=True,
    )
    if inspect.returncode != 0:
        if "no such" in inspect.stderr.lower():
            return
        inspect.check_returncode()
    if inspect.stdout.strip() != token:
        raise RuntimeError("Refusing to remove a container without this fixture's ownership label")
    docker("rm", "-f", name, stdout=subprocess.DEVNULL)
    (output / "cleanup.txt").write_text("Removed the disposable Docker container.\n")


def candidate_path(path):
    path = path.resolve(strict=True)
    # Candidate binaries are copied into Ubuntu and never executed on the host.
    with path.open("rb") as binary:
        header = binary.read(20)
    if not header.startswith(b"\x7fELF\x02\x01") or header[18:20] != b"\xb7\x00":
        raise ValueError("The candidate must be a Linux ARM64 executable")
    return path


def pin_package(package):
    oracle = json.loads((ROOT / "oracles.json").read_text())[ORACLE]
    metadata = oracle["desktop_packages"]["linux-arm64"]
    if package.stat().st_size != metadata["size"] or sha256(package) != metadata["sha256"]:
        raise ValueError("The desktop package size or SHA-256 did not match the pinned release")
    return oracle, metadata


def run(args, oracle, package_pin, candidate, launch_settings, workspace_runtime):
    context = docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}", capture_output=True, text=True)
    from_context = context.stdout.strip()
    endpoint = from_context if os.environ.get("DOCKER_CONTEXT") else os.environ.get("DOCKER_HOST") or from_context
    if not endpoint.startswith("unix://"):
        raise RuntimeError("This fixture requires a local Docker Unix socket")
    platform = docker("version", "--format", "{{.Server.Os}}/{{.Server.Arch}}", capture_output=True, text=True).stdout
    if platform.strip() != "linux/arm64":
        raise RuntimeError("This fixture requires a Linux ARM64 Docker engine")

    token = secrets.token_hex(12)
    name = f"opcode42-desktop-{token}"
    args.output.mkdir(parents=True, exist_ok=True)
    output = Path(tempfile.mkdtemp(prefix="released-desktop-", dir=args.output.resolve()))
    print(f"Desktop evidence directory: {output}", flush=True)
    with tempfile.TemporaryDirectory(prefix="opcode42-desktop-assets-") as temporary:
        assets = Path(temporary)
        config = {"client_version": oracle["packages"]["version"], "package": package_pin}
        inputs = {args.package: "opencode.deb", assets / "config.json": "config.json",
                  ROOT / "released_desktop_fixture.py": "driver.py"}
        if args.gui_rpc:
            config["gui_plugin"] = {p.name: sha256(p) for p in sorted(GUI_PLUGIN.iterdir()) if p.is_file()}
            inputs[GUI_PLUGIN] = GUI_PLUGIN.name
            if candidate:
                config["gui_service"] = {**launch_settings, "binary_sha256": sha256(candidate)}
                inputs[candidate] = "candidate"
                if args.candidate_bun:
                    host = candidate.parent / "opcode42-plugin-host"
                    inputs.update({host: host.name, args.candidate_bun: "bun"})
                    config["gui_service"]["plugin_runtime"] = {
                        "bun_sha256": sha256(args.candidate_bun),
                        "worker_sha256": sha256(host / "worker.ts"),
                    }
        else:
            model = assets / "scripted-model"
            subprocess.run(
                ["go", "build", "-o", model, "./bench/cmd/scripted-model"],
                cwd=REPO, env={**os.environ, "GOOS": "linux", "GOARCH": "arm64", "CGO_ENABLED": "0"}, check=True,
            )
            config["server"] = {
                **launch_settings,
                "source": "candidate-executable" if candidate else "desktop-bundled-cli",
            }
            config["workload_sha256"] = sha256(WORKLOAD)
            inputs.update({model: "scripted-model", WORKLOAD: "workload.json"})
            if candidate:
                config["server"]["binary_sha256"] = sha256(candidate)
                inputs[candidate] = "candidate"
            if args.workspace:
                config["workspace"] = workspace_runtime
                if candidate:
                    for path in WORKSPACE_ASSETS:
                        name = path.partition("/")[0]
                        inputs[candidate.parent / name] = name
        (assets / "config.json").write_text(json.dumps(config))

        try:
            docker(
                "create", "--pull=never", "--name", name, "--label", f"{OWNER_LABEL}={token}",
                "--init", "--shm-size=512m", "--security-opt=no-new-privileges", "--platform", "linux/arm64",
                "ubuntu:24.04", "sleep", "infinity", capture_output=True, timeout=30,
            )
            docker("start", name, stdout=subprocess.DEVNULL, timeout=30)
            container = name
            with (assets / "dependencies.log").open("wb") as log:
                try:
                    docker(
                        "exec", container, "bash", "-ec",
                        f"apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "
                        f"--no-install-recommends {DEPENDENCIES}" + (" git" if args.workspace else ""),
                        stdout=log, stderr=subprocess.STDOUT, timeout=240,
                    )
                except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
                    (output / "dependencies.log").write_bytes((assets / "dependencies.log").read_bytes())
                    raise
            docker("network", "disconnect", "bridge", container)
            info, = json.loads(docker("inspect", container, capture_output=True, text=True).stdout)
            host = info["HostConfig"]
            if (info["Mounts"] or host["PortBindings"] or host["PublishAllPorts"] or host["Privileged"]
                    or info["NetworkSettings"]["Networks"]):
                raise RuntimeError("The test container was not isolated after dependency setup")
            isolation = {"mounts": [], "published_ports": {}, "privileged": False, "networks": {}}
            (output / "isolation.json").write_text(json.dumps(isolation, indent=2) + "\n")

            docker("exec", container, "mkdir", "-p", CONTAINER_ASSETS, "/evidence")
            for source, dest in inputs.items():
                docker("cp", str(source), f"{container}:{CONTAINER_ASSETS}/{dest}")
            try:
                docker("exec", container, "python3", "-B", f"{CONTAINER_ASSETS}/driver.py", timeout=180)
            finally:
                docker("cp", f"{container}:/evidence/.", str(output))
        finally:
            remove_container(name, token, output)
    return output / "evidence.json"


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("package", type=Path, help="checksum-pinned Linux ARM64 OpenCode Desktop .deb")
    parser.add_argument("output", type=Path, help="directory for fixture evidence")
    parser.add_argument("--candidate", type=Path, help="Linux ARM64 executable for the remote or managed V2 server")
    parser.add_argument("--candidate-config", type=Path, help="shared V2 launch JSON")
    parser.add_argument("--candidate-bun", type=Path,
                        help="Linux ARM64 Bun for a GUI candidate with a sibling opcode42-plugin-host directory")
    journey = parser.add_mutually_exclusive_group()
    journey.add_argument("--gui-rpc", action="store_true", help="verify the desktop's GUI and managed-daemon RPC")
    journey.add_argument("--workspace", action="store_true", help="also verify working-tree diff and session terminal")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    if args.candidate_bun and not (args.candidate and args.gui_rpc):
        parser.error("--candidate-bun requires --candidate and --gui-rpc")
    try:
        args.package = args.package.resolve(strict=True)
        oracle, pin = pin_package(args.package)
        candidate = candidate_path(args.candidate) if args.candidate else None
        workspace_runtime = {}
        if candidate and args.workspace:
            for name in WORKSPACE_ASSETS:
                workspace_runtime[name] = sha256(candidate.parent / name)
        configuration = (
            candidate_settings(args.candidate_config) if candidate else
            {**oracle["capture"], "version": oracle["packages"]["version"]}
        )
        configuration["arguments"] = loopback_arguments(configuration["arguments"], required_host="127.0.0.1")
    except (OSError, ValueError) as error:
        parser.error(str(error))
    signal.signal(signal.SIGTERM, stop)
    print(run(args, oracle, pin, candidate, configuration, workspace_runtime))


if __name__ == "__main__":
    main()
