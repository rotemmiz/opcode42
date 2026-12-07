"""Resolve the pinned V2 reference or an explicit local candidate executable."""

from dataclasses import dataclass
import json
import os
from pathlib import Path
import platform
import re

from capture import ROOT, install_binary, sha256


ORACLE = "v2.4.5"


@dataclass(frozen=True)
class Daemon:
    binary: Path
    settings: dict
    source: str

    def evidence(self):
        return {
            "oracle": ORACLE,
            "binary_sha256": sha256(self.binary),
            "daemon": {
                "source": self.source,
                "version": self.settings["version"],
                "arguments": self.settings["arguments"],
                "readiness": self.settings["readiness"],
            },
        }


def candidate_settings(config_file):
    config = json.loads(config_file.read_text())
    fields = {"version", "arguments", "password_env"}
    if not isinstance(config, dict) or set(config) != fields:
        raise ValueError("candidate config requires exactly version, arguments, and password_env")
    version, arguments, password_env = (config[field] for field in ("version", "arguments", "password_env"))
    if not isinstance(version, str) or not version.strip() or version != version.strip() or not version.isprintable():
        raise ValueError("candidate version must be a non-empty, single-line string")
    if (not isinstance(arguments, list)
            or not all(isinstance(arg, str) and "\0" not in arg for arg in arguments)
            or "<port>" not in arguments):
        raise ValueError("candidate arguments must be a list of strings containing a literal <port> argument")
    if not isinstance(password_env, str) or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", password_env):
        raise ValueError("candidate password_env must name an environment variable")
    return {**config, "readiness": "/api/info"}


def select_daemon(input_path, config_file, state):
    binary = input_path.resolve(strict=True)
    if config_file is not None:
        if not binary.is_file() or not os.access(binary, os.X_OK):
            raise ValueError("candidate input must be a local executable")
        return Daemon(binary, candidate_settings(config_file), "candidate-executable")

    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    machine = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        raise ValueError(f"no OpenCode archive pinned for {host}")
    expected_binary = metadata.get("binary_sha256")
    if not expected_binary or sha256(binary) != expected_binary:
        binary = install_binary(binary, metadata, state)
    return Daemon(binary, {**oracle["capture"], "version": ORACLE.removeprefix("v")}, "pinned-release")
