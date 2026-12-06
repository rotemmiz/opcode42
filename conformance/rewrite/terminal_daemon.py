"""Select the pinned release or an explicit local daemon for terminal acceptance."""

from dataclasses import dataclass
import json
import os
from pathlib import Path
import platform
import re

from capture import ROOT, install_binary, sha256
from capture_tui_bootstrap import ORACLE


@dataclass(frozen=True)
class Daemon:
    binary: Path
    settings: dict
    source: str

    @property
    def badge(self):
        # server() verifies this exact version through authenticated /api/info.
        return terminal_badge(self.settings)

    def evidence(self, tui):
        return {
            "oracle": ORACLE,
            "binary_sha256": sha256(self.binary),
            "executable_sha256": sha256(tui),
            "daemon": {
                "source": self.source,
                "version": self.settings["version"],
                "arguments": self.settings["arguments"],
                "readiness": self.settings["readiness"],
            },
        }


def terminal_badge(settings):
    return f"V2 · {settings['version']}"


def candidate_settings(config_file):
    config = json.loads(config_file.read_text())
    fields = {"version", "arguments", "password_env"}
    if not isinstance(config, dict) or set(config) != fields:
        raise ValueError("candidate config requires exactly version, arguments, and password_env")
    version, arguments, password_env = (config[field] for field in ("version", "arguments", "password_env"))
    if not isinstance(version, str) or not version.strip() or version != version.strip() or not version.isprintable():
        raise ValueError("candidate version must be a non-empty, single-line string")
    if (not isinstance(arguments, list) or not all(isinstance(arg, str) and "\0" not in arg for arg in arguments)
            or "<port>" not in arguments):
        raise ValueError("candidate arguments must be a list of strings containing a literal <port> argument")
    if not isinstance(password_env, str) or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", password_env):
        raise ValueError("candidate password_env must name an environment variable")
    return {**config, "readiness": "/api/info"}


def select_daemon(archive, config_file, state):
    if config_file is not None:
        binary = archive.resolve()
        if not binary.is_file() or not os.access(binary, os.X_OK):
            raise ValueError("candidate input must be a local executable")
        return Daemon(binary, candidate_settings(config_file), "candidate-executable")

    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    machine = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{machine}"
    if host not in oracle["archives"]:
        raise ValueError(f"no OpenCode archive pinned for {host}")
    binary = install_binary(archive, oracle["archives"][host], state)
    return Daemon(binary, {**oracle["capture"], "version": ORACLE.removeprefix("v")}, "pinned-release")
