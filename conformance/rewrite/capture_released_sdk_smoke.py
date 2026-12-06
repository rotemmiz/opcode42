#!/usr/bin/env python3
"""Exercise the unmodified published Promise and Effect SDK against the pinned server."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
from capture import PASSWORD, ROOT, install_binary, probe, sha256
from capture_tui_bootstrap import ORACLE, TEXTS, seed_transcript, server

SDK_VERSION = "2.4.5"
BUN_VERSION = "1.4.4"
PACKAGES = {
    "@opencode/client": SDK_VERSION,
    "@opencode/protocol": SDK_VERSION,
    "@opencode/schema": SDK_VERSION,
    "effect": "4.1.0",
}


def tree_sha256(root):
    digest = hashlib.sha256()
    for path in sorted(path for path in root.rglob("*") if path.is_file()):
        digest.update(path.relative_to(root).as_posix().encode() + b"\0" + bytes.fromhex(sha256(path)))
    return digest.hexdigest()


def installed_packages(node_modules):
    packages = {}
    for name, version in PACKAGES.items():
        root = (node_modules / name).resolve()
        manifest = json.loads((root / "package.json").read_bytes())
        if (manifest["name"], manifest["version"]) != (name, version):
            raise ValueError(f"expected installed {name}@{version}")
        packages[name] = {"version": version, "installed_tree_sha256": tree_sha256(root)}
    return packages


def request(port, method, route, body=None):
    response = probe(port, method, route, "opencode", body)
    if response["status"] != 200 or response["media_type"] != "application/json":
        raise RuntimeError(f"{method} {route}: {response}")
    return response["body"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 archive")
    parser.add_argument("output", type=Path, help="directory for JSON evidence")
    parser.add_argument("--node-modules", required=True, type=Path, help="preinstalled released SDK and dependencies")
    parser.add_argument("--bun", type=Path, default=shutil.which("bun"), help="Bun 1.4.4 executable")
    args = parser.parse_args()
    if args.bun is None:
        parser.error("Bun 1.4.4 is required")
    modules, bun = args.node_modules.resolve(), args.bun.resolve()
    packages = installed_packages(modules)
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    machine = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    if host not in oracle["archives"]:
        parser.error(f"no OpenCode release archive pinned for {host}")
    with tempfile.TemporaryDirectory(prefix="opcode42-released-sdk-") as temporary:
        state = Path(temporary).resolve()
        home = state / "client-home"
        home.mkdir()
        environment = {"HOME": str(home), "PATH": os.environ["PATH"], "OPENCODE_PASSWORD": PASSWORD,
                       **{f"XDG_{key}_HOME": str(home / key.lower()) for key in ("CONFIG", "DATA", "STATE", "CACHE")}}
        bun_version = subprocess.check_output([bun, "--version"], env=environment, text=True).strip()
        if bun_version != BUN_VERSION:
            parser.error(f"expected Bun {BUN_VERSION}, got {bun_version}")
        (state / "node_modules").symlink_to(modules, target_is_directory=True)
        script = shutil.copyfile(ROOT / "released_sdk_smoke.mjs", state / "released_sdk_smoke.mjs")
        binary = install_binary(args.archive, oracle["archives"][host], state)
        with server(binary, oracle["capture"], state / "daemon", output / "opencode.log",
                    "SDK smoke λ") as (port, directory, _):
            info = request(port, "GET", "/api/info")
            location = request(port, "GET", "/api/location")
            seed = seed_transcript(location["project"]["id"], str(directory))
            request(port, "POST", "/api/experimental/session/import", seed)
            fixture = state / "fixture.json"
            fixture.write_text(json.dumps({
                "baseUrl": f"http://127.0.0.1:{port}", "pid": info["pid"], "version": SDK_VERSION,
                "directory": str(directory), "sessionID": seed["info"]["id"], "title": seed["info"]["title"],
                "messages": [{"id": row["id"], "type": row["type"], "text": text}
                             for row, text in zip(seed["messages"], TEXTS)],
            }))
            result = subprocess.check_output([bun, "run", "--no-install", script, fixture],
                                             cwd=state, env=environment, text=True, timeout=20)
        evidence = {
            "oracle": ORACLE, "binary_sha256": sha256(binary), "packages": packages,
            "runtime": {"bun": bun_version, "sha256": sha256(bun)}, **json.loads(result),
        }
        lock = modules.parent / "bun.lock"
        if lock.is_file():
            evidence["source_lock_sha256"] = sha256(lock)
        (output / "evidence.json").write_text(json.dumps(evidence, indent=2) + "\n")
    print(output / "evidence.json")


if __name__ == "__main__":
    main()
