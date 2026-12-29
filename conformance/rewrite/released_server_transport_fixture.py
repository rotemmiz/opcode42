"""Verify the V2 daemon's stdio lease and managed service discovery."""

import base64
import http.client
import ipaddress
import json
from pathlib import Path
import secrets
import signal
import socket
import stat
import subprocess
import tempfile
from urllib.parse import urlsplit

from released_process_fixture import ProcessOutput, fixture_process, isolated_environment
from v2_daemon import ORACLE


INFO_PATH = "/api/info"


def json_object(raw, label):
    try:
        value = json.loads(raw)
    except (TypeError, ValueError):
        raise RuntimeError(f"{label} did not provide a JSON object") from None
    if not isinstance(value, dict):
        raise RuntimeError(f"{label} did not provide a JSON object")
    return value


def loopback_address(url):
    if not isinstance(url, str):
        raise RuntimeError("Server did not advertise a plain HTTP loopback URL")
    try:
        parsed = urlsplit(url)
        address = ipaddress.ip_address(parsed.hostname or "")
        port = parsed.port
    except ValueError:
        raise RuntimeError("Server did not advertise a plain HTTP loopback URL") from None
    host = f"[{address}]" if address.version == 6 else str(address)
    if not address.is_loopback or not port or url != f"http://{host}:{port}":
        raise RuntimeError("Server did not advertise a plain HTTP loopback URL")
    return str(address), port


def server_info(address, *, password=None):
    headers = {}
    if password is not None:
        authorization = base64.b64encode(f"opencode:{password}".encode()).decode()
        headers["Authorization"] = f"Basic {authorization}"
    connection = http.client.HTTPConnection(*address, timeout=5)
    try:
        connection.request("GET", INFO_PATH, headers=headers)
        response = connection.getresponse()
        if response.status == 200:
            if response.headers.get_content_type() != "application/json":
                raise RuntimeError("Authenticated /api/info did not return JSON")
            return response.status, json_object(response.read(1 << 20), INFO_PATH)
        return response.status, None
    except (OSError, http.client.HTTPException):
        raise RuntimeError("Could not read /api/info from the launched server") from None
    finally:
        connection.close()


def require_identity(info, pid, version, label):
    if info.get("pid") != pid or info.get("version") != version:
        raise RuntimeError(f"{label} did not identify the launched PID and configured version")


def verify_http(address, password, pid, version):
    anonymous, _ = server_info(address)
    authenticated, info = server_info(address, password=password)
    if (anonymous, authenticated) != (401, 200):
        raise RuntimeError(f"Unexpected /api/info statuses (anonymous {anonymous}, Basic {authenticated})")
    require_identity(info, pid, version, "Basic-authenticated /api/info")
    return {
        "anonymous_status": anonymous,
        "basic_status": authenticated,
        "matches_launched_pid": True,
        "version": version,
    }


def run_cli(binary, args, workspace, env, stderr_path, label):
    with fixture_process(binary, args, workspace, env, stderr_path) as process:
        try:
            stdout, _ = process.communicate(timeout=10)
        except subprocess.TimeoutExpired:
            raise RuntimeError(f"Released CLI timed out during {label}") from None
        if process.returncode != 0:
            raise RuntimeError(f"Released CLI failed during {label} (exit {process.returncode})")
        return stdout


def require_listener_closed(address):
    try:
        with socket.create_connection(address, timeout=1):
            raise RuntimeError("Server HTTP listener remained open after exit")
    except ConnectionRefusedError:
        return
    except OSError:
        raise RuntimeError("Could not confirm that the server HTTP listener closed") from None


def verify_stdio(process, reader, released_binary, workspace, environment, private_logs, password, version):
    ready = json_object(reader.line(), "Stdio ready line")
    if set(ready) != {"url"}:
        raise RuntimeError("Expected the first stdio line to contain only the ready URL")
    url = ready["url"]
    address = loopback_address(url)
    http = verify_http(address, password, process.pid, version)
    info = run_cli(
        released_binary, ["api", "--server", url, "GET", INFO_PATH], workspace,
        {**environment, "OPENCODE_PASSWORD": password}, private_logs / "stdio-cli.stderr.log",
        "explicit --server attachment",
    )
    require_identity(json_object(info, "Released CLI attachment"), process.pid, version, "Released CLI")

    try:
        process.stdin.write(b"fixture lease remains open\n")
        process.stdin.flush()
    except BrokenPipeError:
        raise RuntimeError("Stdio server closed its stdin lease before EOF") from None
    verify_http(address, password, process.pid, version)
    process.stdin.close()
    if process.wait(timeout=10) != 0:
        raise RuntimeError("Stdio server did not exit successfully after stdin EOF")
    if reader.line() is not None:
        raise RuntimeError("Stdio server wrote additional lines after its ready URL")
    require_listener_closed(address)
    return {
        "ready_record_keys": ["url"],
        "one_stdout_line": True,
        "http_info": http,
        "released_cli_attach": True,
        "listening_with_stdin_open": True,
        "exit_on_stdin_eof": True,
        "listener_closed": True,
    }


def verify_service(process, reader, released_binary, workspace, environment, private_logs, version):
    prefix = b"server listening on "
    ready = reader.line()
    if ready is None or not ready.startswith(prefix):
        raise RuntimeError("Expected the service listener ready line")
    registration = Path(environment["XDG_STATE_HOME"]) / "opencode" / "service.json"
    try:
        metadata = registration.lstat()
        if not stat.S_ISREG(metadata.st_mode) or stat.S_IMODE(metadata.st_mode) != 0o600:
            raise RuntimeError("Expected a regular service registration file with permissions 0600")
        service = json_object(registration.read_bytes(), "Service registration")
    except OSError:
        raise RuntimeError("Could not read the private service registration file") from None
    keys = {"id", "version", "url", "pid", "password"}
    if set(service) != keys or not all(
        isinstance(service[key], str) and service[key] for key in ("id", "password")
    ):
        raise RuntimeError("Service registration did not contain the expected fields")
    require_identity(service, process.pid, version, "Service registration")
    url, password = service["url"], service["password"]
    address = loopback_address(url)
    if ready != prefix + url.encode():
        raise RuntimeError("Service ready URL disagreed with the registration file")
    http = verify_http(address, password, process.pid, version)
    status = run_cli(
        released_binary, ["service", "status"], workspace, environment,
        private_logs / "service-cli.stderr.log", "managed service discovery",
    )
    if status.strip() != url.encode():
        raise RuntimeError("Released CLI did not discover the registered service")
    process.terminate()
    if process.wait(timeout=10) not in (0, 128 + signal.SIGTERM, -signal.SIGTERM):
        raise RuntimeError("Managed service did not shut down normally after SIGTERM")
    if registration.exists() or registration.is_symlink():
        raise RuntimeError("Service registration remained after SIGTERM")
    require_listener_closed(address)
    return {
        "registration": {
            "path": "opencode/service.json",
            "permissions": "0600",
            "keys": sorted(keys),
            "matches_launched_pid": True,
            "removed_after_sigterm": True,
        },
        "http_info": http,
        "released_cli_discovery": True,
        "listener_closed": True,
    }


def loopback_arguments(base, *, required_host=None):
    if any(arg == "--" or arg.partition("=")[0] in ("--stdio", "--service") for arg in base):
        raise ValueError("transport launch arguments must omit the mode and positional argument separator")
    ports = [i for i, arg in enumerate(base) if arg == "--port" or arg.startswith("--port=")]
    if (len(ports) != 1 or base[ports[0]] != "--port" or base[ports[0] + 1:ports[0] + 2] != ["<port>"]):
        raise ValueError("transport launch requires one --port followed by <port>")

    hosts = []
    for index, arg in enumerate(base):
        if arg == "--hostname":
            hosts.append(base[index + 1] if index + 1 < len(base) else "")
        elif arg.startswith("--hostname="):
            hosts.append(arg.partition("=")[2])
    if hosts:
        try:
            loopback = len(hosts) == 1 and ipaddress.ip_address(hosts[0]).is_loopback
        except ValueError:
            loopback = False
        if not loopback:
            raise ValueError("transport launch requires one loopback --hostname")
        if required_host is not None and hosts[0] != required_host:
            raise ValueError(f"this fixture requires --hostname {required_host}")
    arguments = list(base)
    if not hosts:
        arguments.extend(["--hostname", required_host or "127.0.0.1"])
    return arguments


def transport_arguments(base, mode):
    arguments = loopback_arguments(base)
    arguments[arguments.index("--port") + 1] = "0"
    return [*arguments, f"--{mode}"]


def verify_server_transport(mode, daemon, released_binary):
    if mode not in ("stdio", "service"):
        raise ValueError("Expected stdio or service transport")
    arguments = transport_arguments(daemon.settings["arguments"], mode)
    version = daemon.settings["version"]
    with tempfile.TemporaryDirectory(prefix=f"opcode42-released-{mode}-") as temporary:
        root = Path(temporary).resolve()
        workspace = root / "workspace"
        workspace.mkdir()
        environment = isolated_environment(root / "home")
        launch_environment = environment.copy()
        if mode == "stdio":
            password_env = daemon.settings["password_env"]
            if password_env in environment:
                raise ValueError(f"password_env must not replace the fixture environment: {password_env}")
            password = secrets.token_urlsafe(32)
            launch_environment[password_env] = password
        with fixture_process(daemon.binary, arguments, workspace, launch_environment,
                             root / f"{mode}.stderr.log") as process:
            reader = ProcessOutput(process.stdout)
            if mode == "stdio":
                return verify_stdio(process, reader, released_binary, workspace, environment, root, password, version)
            try:
                return verify_service(process, reader, released_binary, workspace, environment, root, ORACLE.removeprefix("v"))
            finally:
                if process.poll() is None:
                    process.terminate()
