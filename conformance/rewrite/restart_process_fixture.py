"""Supervise successive V2 daemons in one private restart fixture."""

from contextlib import contextmanager
import json
import os
import signal
import socket
import subprocess
import time

from released_process_fixture import isolated_environment
from released_server_transport_fixture import (
    loopback_arguments,
    require_identity,
    require_listener_closed,
    server_info,
)
from v2_fixture import initialize_workspace


LOOPBACK = "127.0.0.1"
READY_TIMEOUT = 15
EXIT_TIMEOUT = 5


def restart_environment(state, workspace, settings, model_config, password):
    """Initialize the home and repository once, then reuse the launch environment."""
    env = isolated_environment(state)
    password_env = settings["password_env"]
    if password_env in env or password_env == "OPENCODE_CONFIG_CONTENT":
        raise ValueError("The daemon password variable conflicts with the fixture environment")
    if model_config is not None:
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(model_config)
    initialize_workspace(workspace, env)
    return {**env, password_env: password}


def available_port():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
        listener.bind((LOOPBACK, 0))
        return listener.getsockname()[1]


def _wait_ready(process, address, password, version):
    deadline = time.monotonic() + READY_TIMEOUT
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise RuntimeError(f"Restart daemon exited during readiness (exit {process.returncode})")
        try:
            status, info = server_info(address, password=password)
        except RuntimeError:
            status = None
        if status in (None, 503):
            time.sleep(0.1)
            continue
        if status != 200:
            raise RuntimeError(f"Restart daemon Basic-authenticated readiness returned HTTP {status}")
        require_identity(info, process.pid, version, "Restart daemon /api/info")
        anonymous, _ = server_info(address)
        if anonymous != 401:
            raise RuntimeError(f"Restart daemon anonymous readiness returned HTTP {anonymous}")
        if process.poll() is not None:
            raise RuntimeError("Restart daemon exited after responding to readiness")
        return
    raise RuntimeError("Restart daemon did not become ready")


class _RestartProcess(subprocess.Popen):
    def __init__(self, binary, arguments, workspace, env, output, address):
        self.address = address
        self.term_sent = False
        super().__init__(
            [binary, *arguments], cwd=workspace, env=env, stdin=subprocess.DEVNULL,
            stdout=output, stderr=subprocess.STDOUT, start_new_session=True,
        )

    def signal_group(self, action):
        # A reaped leader's numeric process group is no longer ours to signal.
        if self.poll() is not None:
            return False
        try:
            os.killpg(self.pid, action)
        except ProcessLookupError:
            return False
        return True


def _wait_exit(process):
    try:
        return process.wait(timeout=EXIT_TIMEOUT)
    except subprocess.TimeoutExpired:
        raise RuntimeError("Restart daemon did not exit after SIGKILL") from None


def crash_server(process, port):
    """Kill the owned daemon group and confirm the exact port can be reused."""
    address = (LOOPBACK, port)
    if not isinstance(process, _RestartProcess) or process.address != address:
        raise ValueError("Crash requires the fixture process launched on this port")
    if not process.signal_group(signal.SIGKILL):
        raise RuntimeError("Restart daemon exited before the fixture sent SIGKILL")
    if _wait_exit(process) != -signal.SIGKILL:
        raise RuntimeError("Restart daemon did not exit from fixture SIGKILL")
    require_listener_closed(address)


@contextmanager
def restart_server(binary, settings, port, workspace, env, password, log, *, managed=False):
    """Launch on the same address with the caller's existing workspace and state."""
    if not 0 < port <= 65535:
        raise ValueError("Restart requires a fixed TCP port")
    address = (LOOPBACK, port)
    arguments = loopback_arguments(settings["arguments"], required_host=LOOPBACK)
    arguments[arguments.index("--port") + 1] = str(port)
    if managed:
        arguments.append("--service")
    require_listener_closed(address)
    with log.open("wb") as output:
        process = _RestartProcess(binary, arguments, workspace, env, output, address)
        try:
            _wait_ready(process, address, password, settings["version"])
            yield process
        finally:
            process.term_sent = process.signal_group(signal.SIGTERM)
            if process.term_sent:
                try:
                    process.wait(timeout=EXIT_TIMEOUT)
                except subprocess.TimeoutExpired:
                    process.signal_group(signal.SIGKILL)
                    _wait_exit(process)
            require_listener_closed(address)
