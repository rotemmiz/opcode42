"""Run one offline repair case in a fresh, constrained Python container."""

from __future__ import annotations

from contextlib import contextmanager
from dataclasses import dataclass
import json
import math
import os
import platform
import re
import secrets
import selectors
import signal
import subprocess
import threading
import time


IMAGE = "docker.io/library/python@sha256:c5ba3deef00c7758561a0f03c26f44f10589263d40e732b8748e0d1f38f6dd89"
CASE_TIMEOUT = 10
CONTROL_TIMEOUT = 15
OUTPUT_LIMIT = 64 * 1024
INPUT_LIMIT = 256 * 1024
OWNER_LABEL = "io.opcode42.model-repair-owner"

ADAPTER = r"""
import json
import os
import sys

request = json.load(sys.stdin)
result_fd = os.dup(sys.stdout.fileno())
os.dup2(sys.stderr.fileno(), sys.stdout.fileno())
namespace = {"__name__": "candidate"}
exec(compile(request["source"], "<candidate>", "exec"), namespace)
function = namespace[request["function"]]
if not callable(function):
    raise TypeError("Candidate entry point is not callable")
try:
    value = function(*request["args"])
except Exception as error:
    reply = {"error": type(error).__name__}
else:
    if type(value) not in (str, int, float, bool, type(None)):
        raise TypeError("Candidate result is not a JSON scalar")
    reply = {"return": value}
with os.fdopen(result_fd, "w", encoding="utf-8") as result:
    result.write(json.dumps(reply, allow_nan=False))
"""


@dataclass(frozen=True)
class CaseRun:
    status: str
    result: dict | None = None


def runtime_platform():
    machine = platform.machine().lower()
    architecture = {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}.get(machine)
    if architecture is None:
        raise RuntimeError(f"Unsupported container architecture: {machine}")
    return f"linux/{architecture}"


def docker_invocation(endpoint):
    if endpoint is None:
        return ["docker"], None
    excluded = {"DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"}
    env = {name: value for name, value in os.environ.items() if name not in excluded}
    return ["docker", "--host", endpoint], env


def docker_control(*args, endpoint=None):
    command, env = docker_invocation(endpoint)
    try:
        return subprocess.run([*command, *args], env=env, stdin=subprocess.DEVNULL, capture_output=True,
                              timeout=CONTROL_TIMEOUT, check=False)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise RuntimeError(f"Docker {args[0]} could not complete") from error


def local_docker_endpoint():
    endpoint = os.environ.get("DOCKER_HOST") if not os.environ.get("DOCKER_CONTEXT") else None
    if not endpoint:
        current = docker_control("context", "inspect", "--format={{.Endpoints.docker.Host}}")
        if current.returncode:
            raise RuntimeError("Docker could not read the current local context")
        endpoint = os.fsdecode(current.stdout).strip()
    if not endpoint.startswith("unix:///"):
        raise RuntimeError("The repair grader requires a local Docker Unix socket")
    return endpoint


def inspect_container(identifier, endpoint):
    inspected = docker_control("inspect", "--type=container", identifier, endpoint=endpoint)
    if inspected.returncode:
        if b"No such object:" in inspected.stderr or b"No such container:" in inspected.stderr:
            return None
        raise RuntimeError("Docker could not inspect the repair container")
    try:
        container, = json.loads(inspected.stdout)
        return container
    except (ValueError, TypeError) as error:
        raise RuntimeError("Docker returned an invalid repair container inspection") from error


def clean_container(identifier, name, owner, endpoint):
    if identifier is None:
        # A create timeout can leave a container even though the CLI did not return its ID.
        container = inspect_container(name, endpoint)
        if container is None or (container["Config"]["Labels"] or {}).get(OWNER_LABEL) != owner:
            return
        identifier = container["Id"]
    removed = docker_control("rm", "--force", identifier, endpoint=endpoint)
    if removed.returncode and inspect_container(identifier, endpoint) is not None:
        raise RuntimeError("Docker could not remove the owned repair container")


def attach_case(identifier, payload, endpoint):
    command, env = docker_invocation(endpoint)
    try:
        process = subprocess.Popen([*command, "start", "--attach", "--interactive", identifier], env=env,
                                   stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    except OSError as error:
        raise RuntimeError("Docker could not start the repair container attachment") from error

    deadline = time.monotonic() + CASE_TIMEOUT
    streams = {process.stdout: bytearray(), process.stderr: bytearray()}
    unsent = memoryview(payload)
    try:
        with selectors.DefaultSelector() as selector:
            for stream in (process.stdin, *streams):
                os.set_blocking(stream.fileno(), False)
                selector.register(stream, selectors.EVENT_WRITE if stream is process.stdin else selectors.EVENT_READ)
            while selector.get_map():
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return "timeout", None, b""
                for key, _ in selector.select(remaining):
                    stream = key.fileobj
                    if stream is process.stdin:
                        try:
                            unsent = unsent[os.write(key.fd, unsent[:8192]):]
                        except BlockingIOError:
                            continue
                        except BrokenPipeError:
                            pass
                        else:
                            if unsent:
                                continue
                    else:
                        try:
                            chunk = os.read(key.fd, min(8192, OUTPUT_LIMIT + 1 - len(streams[stream])))
                        except BlockingIOError:
                            continue
                        if chunk:
                            streams[stream].extend(chunk)
                            if len(streams[stream]) > OUTPUT_LIMIT:
                                return "output-limit", None, b""
                            continue
                    selector.unregister(stream)
                    stream.close()
        try:
            code = process.wait(timeout=max(0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired:
            return "timeout", None, b""
        return None, code, bytes(streams[process.stdout])
    except OSError as error:
        raise RuntimeError("Docker repair container attachment failed") from error
    finally:
        if process.poll() is None:
            process.kill()
            try:
                process.wait(timeout=CONTROL_TIMEOUT)
            except subprocess.TimeoutExpired as error:
                raise RuntimeError("Docker repair attachment process did not exit") from error
        for stream in (process.stdin, *streams):
            stream.close()


def decode_result(data):
    def one_field(pairs):
        if len(pairs) != 1:
            raise ValueError("expected exactly one result field")
        return dict(pairs)

    try:
        reply = json.loads(data.decode("utf-8"), object_pairs_hook=one_field)
    except (UnicodeError, ValueError, RecursionError):
        return CaseRun("invalid-output")
    if isinstance(reply, dict) and "return" in reply:
        value = reply["return"]
        if type(value) in (str, int, bool, type(None)) or (type(value) is float and math.isfinite(value)):
            return CaseRun("ok", reply)
    elif isinstance(reply, dict) and "error" in reply:
        if isinstance(reply["error"], str) and reply["error"].isidentifier():
            return CaseRun("ok", reply)
    return CaseRun("invalid-output")


@contextmanager
def unwind_on_termination():
    # The caller may already have its own process-wide cancellation handler.
    if threading.current_thread() is not threading.main_thread() or signal.getsignal(signal.SIGTERM) != signal.SIG_DFL:
        yield
        return

    def terminate(signum, _frame):
        signal.signal(signum, signal.SIG_IGN)
        raise SystemExit(128 + signum)

    signal.signal(signal.SIGTERM, terminate)
    try:
        yield
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_DFL)


def run_case(source, function, args):
    payload = json.dumps({"source": source, "function": function, "args": args}, allow_nan=False).encode()
    if len(payload) > INPUT_LIMIT:
        return CaseRun("input-limit")
    with unwind_on_termination():
        return run_payload(payload)


def run_payload(payload):
    target_platform = runtime_platform()
    endpoint = local_docker_endpoint()
    owner = secrets.token_hex(16)
    name = f"opcode42-model-repair-{owner}"
    identifier = None
    try:
        created = docker_control(
            "create", "--name", name, "--label", f"{OWNER_LABEL}={owner}",
            "--pull=never", "--platform", target_platform, "--interactive",
            "--network=none", "--read-only", "--user=65534:65534", "--cap-drop=ALL",
            "--security-opt=no-new-privileges:true", "--cpus=1", "--memory=96m", "--memory-swap=96m",
            "--pids-limit=16", "--log-driver=none", "--entrypoint=/usr/local/bin/python",
            IMAGE, "-I", "-B", "-c", ADAPTER, endpoint=endpoint,
        )
        candidate = created.stdout.strip()
        if created.returncode or re.fullmatch(rb"[0-9a-f]{64}", candidate) is None:
            raise RuntimeError("Docker could not create the repair container from the pinned local image")
        identifier = candidate.decode("ascii")
        status, attached_code, stdout = attach_case(identifier, payload, endpoint)
        inspected = inspect_container(identifier, endpoint)
        if inspected is None:
            raise RuntimeError("Docker lost the repair container before exit inspection")
        state = inspected["State"]
        if state["OOMKilled"]:
            return CaseRun("oom")
        if status is not None:
            return CaseRun(status)
        if state["Status"] != "exited" or state.get("Error"):
            raise RuntimeError("Docker did not report a completed repair container execution")
        if state["ExitCode"] != 0:
            return CaseRun("exit-nonzero")
        if attached_code != 0:
            raise RuntimeError("Docker lost the completed repair container attachment")
        return decode_result(stdout)
    finally:
        clean_container(identifier, name, owner, endpoint)
