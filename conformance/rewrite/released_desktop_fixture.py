"""Exercise the real packaged Electron renderer and two loopback daemons in Docker."""

import base64
from contextlib import ExitStack
import hashlib
import http.client
import json
from pathlib import Path
import re
import secrets
import socket
import stat
import struct
import subprocess
import threading
import time
from urllib.parse import urlencode

ASSETS = Path("/opt/desktop-fixture")
EVIDENCE = Path("/evidence")
APP = Path("/opt/OpenCode")
PACKAGE = ASSETS / "opencode.deb"
CLI = APP / "resources/opencode-cli"
DESKTOP_HOME = Path("/tmp/desktop-home")
DESKTOP_ROOT = Path("/tmp/desktop-state")
REMOTE_HOME = Path("/tmp/remote-home")
PROJECT = Path("/tmp/Opcode42-Remote-Control")
SESSION_TITLE = "Opcode42 Remote Fixture Seed"
SERVER_NAME = "Opcode42 Remote Control"
LOOPBACK = "127.0.0.1"
REMOTE_PORT, MODEL_PORT = 44971, 44972
GUI_SERVICE_PORT = 44973
DISPLAY = ":94"
GUI_PLUGIN = ASSETS / "desktop-gui-rpc"
GUI_PLUGIN_ID = "opcode42-desktop-gui-rpc-fixture"
REVIEW_FILE = "desktop-review.txt"
ORIGINAL_LINE = "Original desktop line"
UPDATED_LINE = "Changed desktop line"


def run(*args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def verify(condition, message):
    if not condition:
        raise RuntimeError(message)


def wait_for(probe, message, timeout=20):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = probe()
        if result:
            return result
        time.sleep(0.25)
    raise RuntimeError(message)


def sha256(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def request(port, method, path, password=None, body=None):
    headers = {}
    if password is not None:
        token = base64.b64encode(f"opencode:{password}".encode()).decode()
        headers["Authorization"] = f"Basic {token}"
    if body is not None:
        headers["Content-Type"] = "application/json"
        body = json.dumps(body).encode()
    connection = http.client.HTTPConnection(LOOPBACK, port, timeout=2)
    try:
        connection.request(method, path, body, headers)
        response = connection.getresponse()
        return response.status, json.loads(response.read(1 << 20))
    finally:
        connection.close()


def data(port, method, path, password, body=None):
    status, result = request(port, method, path, password, body)
    verify(status == 200, f"{method} {path} returned HTTP {status}, expected 200")
    return result


def readiness(port, password):
    try:
        status, details = request(port, "GET", "/api/info", password)
        return details if status == 200 else None
    except (OSError, http.client.HTTPException):
        return None


def url(port):
    return f"http://{LOOPBACK}:{port}"


def check_daemon(details, process_id, version, port):
    verify((details["pid"], details["version"]) == (process_id, version),
           f"Daemon on port {port} did not report the expected PID and version")
    verify(url(port) in details["urls"], f"Daemon on port {port} did not advertise its loopback URL")
    listeners = run("ss", "-H", "-lnt", capture_output=True, text=True).stdout.splitlines()
    bound = [row.split()[3] for row in listeners if row.split()[3].endswith(f":{port}")]
    verify(bound == [f"{LOOPBACK}:{port}"], f"Daemon on port {port} did not bind exclusively to IPv4 loopback")
    return {"port": port, "pid": process_id, "version": version}


def environment(home, user):
    return {
        "PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": str(home), "USER": user, "LOGNAME": user,
        "LANG": "C.UTF-8", "NO_PROXY": f"{LOOPBACK},localhost",
        "OPENCODE_DISABLE_AUTOUPDATE": "true", "OPENCODE_DISABLE_MODELS_FETCH": "true",
        "OPENCODE_DISABLE_ADS": "true",
        **{f"XDG_{part.upper()}_HOME": str(home / part) for part in ("config", "cache", "data", "state")},
    }


def terminate(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)


def start(stack, arguments, cwd, env, user, log_name):
    # Process output stays in the container because stock serve prints its disposal password.
    stream = stack.enter_context(Path("/tmp", log_name).open("wb"))
    process = subprocess.Popen(
        arguments, env=env, cwd=cwd, user=user, group=user, extra_groups=[],
        stdin=subprocess.DEVNULL, stdout=stream, stderr=subprocess.STDOUT,
    )
    stack.callback(terminate, process)
    return process


def install(config):
    interfaces = json.loads(run("ip", "-j", "address", capture_output=True).stdout)
    verify([entry["ifname"] for entry in interfaces] == ["lo"], "The container has a network interface besides loopback")
    pin = config["package"]
    verify(PACKAGE.stat().st_size == pin["size"] and sha256(PACKAGE) == pin["sha256"],
           "The desktop package changed during transfer into Docker")
    for field, expected in {
        "Package": "opencode", "Version": config["client_version"], "Architecture": "arm64",
    }.items():
        value = run("dpkg-deb", "-f", PACKAGE, field, capture_output=True, text=True).stdout.strip()
        verify(value == expected, f"Unexpected desktop package {field}")
    run("dpkg-deb", "-x", PACKAGE, "/")
    verify((CLI.parent / "opencode-cli.version").read_text().strip() == config["client_version"],
           "The packaged CLI version marker did not match the pin")
    for user, home in (("fixture", DESKTOP_HOME), ("remotefixture", REMOTE_HOME)):
        run("useradd", "-m", "-d", home, user)
    run("install", "-d", "-o", "fixture", "-g", "fixture", "-m", "700", DESKTOP_ROOT, DESKTOP_HOME / "runtime")
    run("install", "-d", "-o", "remotefixture", "-g", "remotefixture", "-m", "755", PROJECT)
    run("install", "-d", "-m", "1777", "/tmp/.X11-unix")


def load_sidecar_registration():
    record = DESKTOP_ROOT / "state/opencode/service.json"
    try:
        return json.loads(record.read_text())
    except (OSError, ValueError):
        return None


def registered_sidecar(binary_version, remote_pid=None, prestarted=None):
    registration = wait_for(load_sidecar_registration, "The native desktop did not register its bundled sidecar")
    verify(re.fullmatch(r"http://127\.0\.0\.1:\d+", registration["url"]), "The sidecar URL was not loopback")
    port = int(registration["url"].rpartition(":")[2])
    verify(port not in (REMOTE_PORT, MODEL_PORT), "The sidecar must have a separate listener")
    process_id = registration["pid"]
    verify(process_id != remote_pid, "The built-in and remote daemon PIDs matched")
    details = wait_for(lambda: readiness(port, registration["password"]), "The bundled sidecar did not become ready")
    evidence = check_daemon(details, process_id, binary_version, port)
    deployed = Path(run(
        "runuser", "-u", "fixture", "--", "readlink", "-f", f"/proc/{process_id}/exe",
        capture_output=True, text=True,
    ).stdout.strip())
    evidence["binary_sha256"] = sha256(deployed)
    if prestarted is None:
        verify(deployed.is_relative_to(DESKTOP_ROOT / "desktop/cli") and evidence["binary_sha256"] == sha256(CLI),
               "The sidecar did not run the CLI bundled with the pinned package")
        evidence["source"] = "desktop-bundled-cli"
    else:
        pid, executable = prestarted
        verify(process_id == pid and port == GUI_SERVICE_PORT and deployed == executable,
               "The desktop did not adopt the prestarted managed daemon")
        evidence["source"] = "prestarted-managed-service"
    return evidence, registration["password"]


def verify_packaged_renderer(version):
    pattern = rb"app starting\s*\{\s*version: '" + re.escape(version.encode()) + rb"',\s*packaged: true"
    def packaged_startup():
        return any(re.search(pattern, path.read_bytes()) for path in DESKTOP_ROOT.glob("desktop/logs/*/main.log"))

    wait_for(packaged_startup, "The native application log did not identify the packaged desktop version")
    def packaged_renderer():
        processes = subprocess.run(
            ["runuser", "-u", "fixture", "--", "pgrep", "-a", "-u", "fixture", "-x", "ai.opencode"],
            capture_output=True, text=True,
        ).stdout
        return any("--type=renderer" in line and f"--app-path={APP / 'resources/app.asar'}" in line
                   for line in processes.splitlines())

    wait_for(packaged_renderer, "The native renderer was not executing the released app.asar")



class NativeWindow:
    def __init__(self):
        self.env = {
            "PATH": "/usr/bin:/bin", "DISPLAY": DISPLAY, "XAUTHORITY": str(DESKTOP_HOME / ".Xauthority"),
        }
        self.window = wait_for(self.find, "The packaged OpenCode native window did not appear")
        geometry = self.command("xdotool", "getwindowgeometry", self.window, capture_output=True, text=True).stdout
        verify("Geometry: 1280x800" in geometry, "The stock X11 window is not 1280x800")
        self.command("xdotool", "windowfocus", "--sync", self.window)
        properties = self.command("xprop", "-id", self.window, "WM_CLASS", "_NET_WM_NAME",
                                  capture_output=True, text=True).stdout
        verify('WM_CLASS(STRING) = "ai.opencode.desktop", "ai.opencode.desktop"' in properties
               and '_NET_WM_NAME(UTF8_STRING) = "OpenCode"' in properties,
               "The native window did not have the packaged OpenCode identity")

    def command(self, *args, **kwargs):
        return run(*args, env=self.env, timeout=8, **kwargs)

    def find(self):
        result = subprocess.run(
            ["xdotool", "search", "--onlyvisible", "--class", "ai.opencode.desktop"],
            env=self.env, capture_output=True, text=True, timeout=5,
        )
        return next(iter(result.stdout.splitlines()), None)

    def click(self, x, y):
        self.command("xdotool", "mousemove", "--window", self.window, str(x), str(y), "click", "1")

    def key(self, key):
        self.command("xdotool", "key", "--clearmodifiers", key)

    def fill(self, x, y, value, replace=False):
        self.click(x, y)
        if replace:
            self.key("ctrl+a")
        try:
            self.command("xdotool", "type", "--clearmodifiers", value)
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
            raise RuntimeError("The X11 driver could not type into the fixture window") from None

    def observe(self, name, *expected, crop=None, psm="11"):
        image = EVIDENCE / f"{name}.png"
        print(f"Checking native renderer: {name}", flush=True)

        def normalize(text):
            return re.sub(r"[^a-z0-9]", "", text.casefold())

        def visible():
            self.command("import", "-window", self.window, image)
            region = ["-crop", crop, "+repage"] if crop else []
            transform = ["-resize", "300%", "-colorspace", "gray", "-contrast-stretch", "1%x1%"] if crop else ["-resize", "200%"]
            pixels = self.command("convert", image, *region, *transform, "png:-", capture_output=True).stdout
            recognized = self.command(
                "tesseract", "stdin", "stdout", "--psm", psm, input=pixels, stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
            ).stdout.decode()
            normalized = normalize(recognized)
            return all(normalize(text) in normalized for text in expected)

        wait_for(visible, f"Expected native renderer text was absent in {image.name}: {expected}")


def attach(window, password):
    window.observe("01-startup", "Default Project", "Ask anything")
    window.key("ctrl+comma")
    window.observe("02-settings", "Preferences", "Server")
    window.click(186, 520)
    window.observe("03-builtin-server", "Manage server connections", "Add server")
    window.click(1095, 101)
    window.observe("04-add-menu", "Add SSH server")
    window.click(1035, 135)
    window.observe("05-add-dialog", "Pairing link", "Use password")
    window.click(576, 470)
    window.observe("06-password-dialog", "Server address", "Use pairing link")
    window.fill(528, 298, url(REMOTE_PORT))
    window.fill(530, 378, SERVER_NAME)
    window.fill(510, 455, "deliberately-wrong")
    window.click(820, 576)
    window.observe("07-rejected-password", "Could not connect to server", crop="230x23+412+307", psm="7")
    window.fill(530, 469, password, replace=True)
    window.click(818, 588)
    window.observe("08-remote-added", SERVER_NAME, crop="720x90+424+265")
    window.click(196, 107)
    window.observe("09-back-to-composer", "Ask anything", "Default Project")
    window.click(340, 480)
    window.observe("10-project-picker", "Search projects", "Other projects", crop="680x155+300+101")
    window.click(425, 197)
    window.observe("11-other-projects", "Search other projects", crop="680x40+300+100")
    window.fill(465, 120, PROJECT.name)
    window.observe("11-remote-project", PROJECT.name, crop="680x38+300+140")
    window.click(515, 162)
    window.observe("12-workspace-selected", PROJECT.name, "Scripted", crop="900x130+199+365")
    window.click(106, 22)
    window.observe("13-session-search", SESSION_TITLE, SERVER_NAME, crop="680x78+300+101")
    window.click(501, 162)
    window.observe("14-session-opened", SESSION_TITLE, crop="1220x53+12+43")


class LoopbackPaths:
    request_line = re.compile(rb"^(GET|POST|PATCH|DELETE|OPTIONS|PUT) (/[^ ?\r\n]*)(?:\?[^ \r\n]*)? HTTP/1\.[01]\r\n")
    loopback = socket.inet_aton(LOOPBACK)

    def __init__(self, ports):
        self.ports = ports
        self.paths = []
        self.stop = threading.Event()
        self.error = None

    def __enter__(self):
        self.socket = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0800))
        self.socket.bind(("lo", 0x0800))
        self.socket.settimeout(0.25)
        self.thread = threading.Thread(target=self.capture, daemon=True)
        self.thread.start()
        return self.paths

    def __exit__(self, *_):
        self.stop.set()
        self.thread.join()
        self.socket.close()
        (EVIDENCE / "request-paths.json").write_text(json.dumps(self.paths, indent=2) + "\n")
        if self.error is not None:
            raise self.error

    def capture(self):
        try:
            while not self.stop.is_set():
                try:
                    packet, frame = self.socket.recvfrom(65536)
                except TimeoutError:
                    continue
                if len(packet) < 54 or frame[2] == socket.PACKET_OUTGOING:
                    continue
                ip = packet[14:]
                if ip[9] != 6 or ip[12:16] != self.loopback or ip[16:20] != self.loopback:
                    continue
                tcp = ip[(ip[0] & 0x0F) * 4:]
                if len(tcp) < 20:
                    continue
                port = struct.unpack("!H", tcp[2:4])[0]
                if port not in self.ports:
                    continue
                request_line = self.request_line.match(tcp[(tcp[12] >> 4) * 4:])
                if request_line:
                    method, path = (value.decode("ascii", "replace") for value in request_line.groups())
                    if path.startswith(("/api/", "/v1/")):
                        self.paths.append({"port": port, "method": method, "path": path})
        except OSError as error:
            self.error = error


def verify_routing(paths, session_path, sidecar_port, workspace=None):
    prompts = [item["port"] for item in paths if item["method"] == "POST"
               and item["path"] == session_path + "/prompt"]
    completions = [item for item in paths if item == {
        "port": MODEL_PORT, "method": "POST", "path": "/v1/chat/completions",
    }]
    sidecar_writes = [item for item in paths if item["port"] == sidecar_port
                      and item["method"] in ("POST", "PATCH", "DELETE", "PUT")]
    verify(prompts == [REMOTE_PORT], "Expected exactly one prompt request to the remote server")
    verify(len(completions) == 1, "Expected exactly one request to the loopback scripted provider")
    verify(not sidecar_writes, "The built-in sidecar received a mutation during the remote turn")
    if workspace:
        terminal = workspace["terminal"]["id"]
        pty = "/api/experimental/persistent-pty/" + terminal
        owner = "/api/experimental" + session_path.removeprefix("/api") + "/terminal"
        for method, path in (("POST", owner), ("POST", pty + "/connect-token"), ("GET", pty + "/connect")):
            verify({"port": REMOTE_PORT, "method": method, "path": path} in paths,
                   f"Desktop did not send {method} {path} to the remote server")
        diff = {"port": REMOTE_PORT, "method": "GET", "path": "/api/vcs/diff"}
        verify(paths.count(diff) >= 2, "Expected a Desktop diff request and an independent remote read")


def verify_history(session_path, password, prompt, workload):
    def completed_history():
        messages = data(REMOTE_PORT, "GET", session_path + "/message", password)["data"]
        return messages if any(entry["type"] == "idle" for entry in messages) else None

    messages = wait_for(completed_history, "The remote turn did not become idle")
    turn = [entry for entry in messages if entry["type"] in ("user", "assistant", "idle")]
    verify(sorted(entry["type"] for entry in turn) == ["assistant", "idle", "user"],
           "Expected one persisted user message, reply, and idle record")
    user, = (entry for entry in turn if entry["type"] == "user")
    reply, = (entry for entry in turn if entry["type"] == "assistant")
    idle, = (entry for entry in turn if entry["type"] == "idle")
    script = workload["script"]
    reply_text = "".join(part["text"] for part in reply["content"] if part["type"] == "text")
    verify(user["text"] == prompt and not user.get("files") and reply_text == workload["expected_reply"],
           "The persisted user or assistant text differed from the scripted turn")
    verify((reply["model"]["providerID"], reply["model"]["id"]) == (workload["provider_id"], script["model"])
           and reply["finish"] == script["finish_reason"] and idle["outcome"] == "succeeded" and reply["cost"] == 0,
           "The persisted model, finish, outcome, or cost differed from the scripted turn")
    tokens = {key: reply["tokens"][key] for key in ("input", "output")}
    verify(tokens == {"input": script["input_tokens"], "output": script["output_tokens"]},
           "The persisted token usage differed from the scripted turn")
    return {"prompt": prompt, "reply": reply_text, "model": reply["model"], "finish": reply["finish"],
            "outcome": idle["outcome"], "tokens": tokens, "cost": reply["cost"]}


def seed_review():
    git = ["runuser", "-u", "remotefixture", "--", "git", "-C", PROJECT]
    run(*git, "init", "-q", "-b", "main")
    document = PROJECT / REVIEW_FILE
    document.write_text(ORIGINAL_LINE + "\n")
    run(*git, "add", REVIEW_FILE)
    run(*git, "-c", "user.name=Opcode Fixture", "-c", "user.email=fixture@example.invalid",
        "commit", "-qm", "Desktop review base")
    document.write_text(UPDATED_LINE + "\n")


def verify_workspace(window, session, password):
    diff_query = urlencode({"location[directory]": str(PROJECT), "mode": "working"})
    files = data(REMOTE_PORT, "GET", "/api/vcs/diff?" + diff_query, password)["data"]
    verify(len(files) == 1 and files[0]["file"] == REVIEW_FILE and
           f"-{ORIGINAL_LINE}" in files[0]["patch"] and f"+{UPDATED_LINE}" in files[0]["patch"],
           "The remote working-tree diff did not contain the seeded change")
    window.key("ctrl+alt+r")
    window.observe("16-working-tree-diff", REVIEW_FILE, ORIGINAL_LINE, UPDATED_LINE)

    route = f"/api/experimental/session/{session}/terminal"

    def terminals():
        return data(REMOTE_PORT, "GET", route, password)["data"]

    verify(not terminals(), "The fixture session already has a terminal")
    window.key("ctrl+alt+t")
    rows = wait_for(terminals, "The Desktop did not create a remote session terminal")
    verify(len(rows) == 1 and rows[0]["sessionID"] == session and rows[0]["cwd"] == str(PROJECT),
           "The Desktop terminal opened outside the selected session or workspace")
    terminal = rows[0]["id"]
    window.observe("17-terminal-open", "remotefixture", PROJECT.name, crop="760x45+475+94")
    window.click(870, 115)
    receipt = PROJECT / ".git" / "desktop-terminal-receipt"
    command = (r"""printf '%s\n' "$PWD" > .git/desktop-terminal-receipt; """
               r"printf '%s %s %s\n' Terminal Output Verified")
    window.command("xdotool", "type", "--clearmodifiers", command)
    window.key("Return")
    wait_for(lambda: receipt.is_file() and receipt.read_text().strip() == str(PROJECT),
             "The Desktop terminal did not execute in the selected workspace")
    output = "Terminal Output Verified"
    window.observe("18-terminal-output", output)
    snapshot = data(REMOTE_PORT, "GET", f"/api/experimental/persistent-pty/{terminal}/snapshot", password)["data"]
    verify(output in snapshot["text"], "The output was absent from the remote terminal snapshot")
    return {"terminal": {"id": terminal, "cwd": str(PROJECT), "output": output},
            "diff": {"file": REVIEW_FILE, "before": ORIGINAL_LINE, "after": UPDATED_LINE}}


def scripted_model_config(workload):
    return {
        "model": f'{workload["provider_id"]}/{workload["script"]["model"]}',
        "providers": {
            workload["provider_id"]: {
                "package": "@opencode/ai/providers/openai-compatible",
                "settings": {"baseURL": url(MODEL_PORT) + "/v1", "apiKey": "loopback-fixture"},
                "models": {workload["script"]["model"]: {
                    "name": "Scripted",
                    "capabilities": {"tools": True, "input": ["text"], "output": ["text"]},
                    "limit": {"context": 32768, "output": 4096},
                }},
            },
        },
    }


def remote_server(stack, config, password, workload):
    remote = config["server"]
    env = environment(REMOTE_HOME, "remotefixture")
    env["OPENCODE_CONFIG_CONTENT"] = json.dumps(scripted_model_config(workload))
    verify(remote["password_env"] not in env, "The password variable conflicts with the fixture environment")
    env[remote["password_env"]] = password
    executable = ASSETS / "candidate" if remote["source"] == "candidate-executable" else CLI
    digest = sha256(executable)
    verify(digest == remote.get("binary_sha256", sha256(CLI)), "The remote daemon binary changed in transit")
    runtime = config.get("workspace", {})
    for name, expected in runtime.items():
        verify(sha256(ASSETS / name) == expected, f"The candidate runtime asset {name} changed in transit")
    executable.chmod(0o755)
    args = [str(REMOTE_PORT) if arg == "<port>" else arg for arg in remote["arguments"]]
    model = start(stack, [ASSETS / "scripted-model", "--port", str(MODEL_PORT), "--workload", ASSETS / "workload.json"],
                  PROJECT, environment(REMOTE_HOME, "remotefixture"), "remotefixture", "desktop-fixture-model.log")
    wait_for(lambda: b"/v1" in Path("/tmp/desktop-fixture-model.log").read_bytes(),
             "The scripted model did not start")
    verify(model.poll() is None, "The scripted model exited unexpectedly")
    process = start(stack, [executable, *args], PROJECT, env, "remotefixture", "desktop-fixture-remote.log")
    details = wait_for(lambda: readiness(REMOTE_PORT, password), "The remote daemon did not become ready")
    evidence = check_daemon(details, process.pid, remote["version"], REMOTE_PORT)
    verify(request(REMOTE_PORT, "GET", remote["readiness"])[0] == 401
           and request(REMOTE_PORT, "GET", remote["readiness"], "deliberately-wrong")[0] == 401,
           "The remote endpoint did not reject anonymous and incorrect credentials")
    evidence.update(source=remote["source"], binary_sha256=digest)
    if runtime:
        evidence["runtime"] = runtime
    return evidence


def desktop(stack, gui=False):
    environment_vars = {
        **environment(DESKTOP_HOME, "fixture"),
        "XDG_RUNTIME_DIR": str(DESKTOP_HOME / "runtime"), "OPENCODE_DESKTOP_TEST_ROOT": str(DESKTOP_ROOT),
    }
    if gui:
        environment_vars["OPENCODE_CONFIG_CONTENT"] = json.dumps({"plugins": [str(GUI_PLUGIN)]})
    start(stack, [
        "dbus-run-session", "--", "xvfb-run", "-n", DISPLAY[1:], "-f", DESKTOP_HOME / ".Xauthority",
        "-s", "-screen 0 1440x1000x24 -nolisten tcp", "bash", "-c",
        f"openbox & exec {APP / 'ai.opencode'} --disable-gpu --no-sandbox",
    ], DESKTOP_HOME, environment_vars, "fixture", "desktop-fixture-native.log")
    return NativeWindow()


def start_gui_service(stack, config, managed_version):
    executable = ASSETS / "candidate"
    verify(sha256(executable) == config["binary_sha256"], "The managed daemon changed during Docker transfer")
    executable.chmod(0o755)
    build = run("runuser", "-u", "fixture", "--", executable, "--version", capture_output=True, text=True).stdout
    verify(build.strip().removeprefix("opencode v") == config["version"], "Unexpected managed daemon executable version")
    env = {
        **environment(DESKTOP_HOME, "fixture"),
        "XDG_STATE_HOME": str(DESKTOP_ROOT / "state"),
        "OPENCODE_CONFIG_CONTENT": json.dumps({"plugins": [str(GUI_PLUGIN)]}),
    }
    if runtime := config.get("plugin_runtime"):
        bun = ASSETS / "bun"
        worker = ASSETS / "opcode42-plugin-host/worker.ts"
        verify(sha256(bun) == runtime["bun_sha256"] and sha256(worker) == runtime["worker_sha256"],
               "The managed plugin runtime changed during Docker transfer")
        bun.chmod(0o755)
        env["OPCODE42_V2_PLUGIN_RUNTIME"] = str(bun)
    verify(config["password_env"] not in env, "The password variable conflicts with the fixture environment")
    env[config["password_env"]] = secrets.token_hex(24)
    arguments = [str(GUI_SERVICE_PORT) if arg == "<port>" else arg for arg in config["arguments"]]
    process = start(stack, [executable, *arguments, "--service"], DESKTOP_HOME, env,
                    "fixture", "desktop-fixture-managed.log")
    registration = wait_for(load_sidecar_registration, "The managed daemon did not register itself")
    record = DESKTOP_ROOT / "state/opencode/service.json"
    metadata = record.lstat()
    verify(stat.S_ISREG(metadata.st_mode) and stat.S_IMODE(metadata.st_mode) == 0o600,
           "The managed daemon did not write a private service registration")
    verify(registration["pid"] == process.pid and registration["version"] == managed_version
           and registration["url"] == url(GUI_SERVICE_PORT), "Unexpected managed service registration")
    details = wait_for(lambda: readiness(GUI_SERVICE_PORT, registration["password"]),
                       "The managed daemon did not answer its authenticated readiness probe")
    check_daemon(details, process.pid, managed_version, GUI_SERVICE_PORT)
    verify(request(GUI_SERVICE_PORT, "GET", "/api/info")[0] == 401,
           "The managed daemon accepted anonymous discovery")
    return process.pid, executable


def verify_gui_rpc(stack, config):
    pin = config["gui_plugin"]
    verify({p.name: sha256(p) for p in GUI_PLUGIN.iterdir() if p.is_file()} == pin,
           "The GUI plugin changed during Docker transfer")
    service = config.get("gui_service")
    version = config["client_version"]
    prestarted = start_gui_service(stack, service, version) if service else None
    window = desktop(stack, gui=True)
    sidecar, password = registered_sidecar(version, prestarted=prestarted)
    if service:
        verify(sidecar["binary_sha256"] == service["binary_sha256"], "The desktop connected to a different executable")
        sidecar["build_version"] = service["version"]
    verify_packaged_renderer(config["client_version"])
    port = sidecar["port"]

    def gui_plugin():
        listing = data(port, "GET", "/api/plugin", password)
        for item in listing["data"]:
            if item.get("source") == {"type": "local", "path": str(GUI_PLUGIN)} and item["state"]["status"] == "failed":
                raise RuntimeError("The GUI plugin failed to activate: " + item["state"]["error"])
            if item.get("id") == GUI_PLUGIN_ID and item["state"]["status"] == "active":
                return item

    plugin = wait_for(gui_plugin, "The daemon did not report the active GUI plugin")
    verify(plugin["features"].get("gui") is True and plugin["features"].get("server") is True,
           "The daemon did not report GUI and server features")
    window.observe("gui-probe-ready", "GUI probe ready")
    route = "/api/plugin/gui?" + urlencode({"id": GUI_PLUGIN_ID})
    bundle = data(port, "GET", route, password)["data"]
    bundle_digest = hashlib.sha256(bundle["code"].encode()).hexdigest()
    verify(bundle_digest == pin["gui-experimental.cjs"] and bool(bundle["revision"]),
           "The built-in daemon served a different GUI bundle")

    rpc = f"/api/rpc/{GUI_PLUGIN_ID}"
    status = rpc + "/status"
    verify(data(port, "POST", status, password, {"input": {}}) == {"output": {"last": None}},
           "The GUI plugin already had a recorded invocation")
    with LoopbackPaths({port}) as paths:
        window.key("ctrl+alt+shift+y")
        window.observe("gui-rpc-confirmed", "GUI RPC confirmed", "DESKTOP42")
    invocation = {"port": port, "method": "POST", "path": rpc + "/record"}
    verify(paths.count(invocation) == 1, "The stock renderer did not send exactly one record RPC to the sidecar")
    expected = {"last": {"marker": "DESKTOP42", "count": 1}}
    receipt = data(port, "POST", status, password, {"input": {}})["output"]
    verify(receipt == expected, "The built-in daemon did not retain exactly one GUI invocation")
    return {
        "sidecar": sidecar, "plugin_id": GUI_PLUGIN_ID, "plugin_inputs": pin,
        "bundle_revision": bundle["revision"], "bundle_sha256": bundle_digest,
        "renderer_invocation": invocation, "receipt": receipt, "request_paths": "request-paths.json",
    }


def main():
    config = json.loads((ASSETS / "config.json").read_text())
    install(config)
    identity = {**config["package"], "version": config["client_version"], "packaged": True,
                "window_class": "ai.opencode.desktop", "renderer": "stock Electron / X11"}
    with ExitStack() as stack:
        if "gui_plugin" in config:
            report = {"desktop": identity, "gui_rpc": verify_gui_rpc(stack, config)}
            (EVIDENCE / "evidence.json").write_text(json.dumps(report, indent=2) + "\n")
            return
        workload_file = ASSETS / "workload.json"
        verify(sha256(workload_file) == config["workload_sha256"], "The scripted workload changed during Docker transfer")
        workload = json.loads(workload_file.read_text())
        password = secrets.token_hex(24)
        if "workspace" in config:
            seed_review()
        remote = remote_server(stack, config, password, workload)
        session = data(REMOTE_PORT, "POST", "/api/session", password, {
            "title": SESSION_TITLE, "location": {"directory": str(PROJECT)},
        })["data"]
        verify(re.fullmatch(r"ses_[A-Za-z0-9_-]+", session["id"]), "Unexpected ID returned for seeded remote session")
        session_path = "/api/session/" + session["id"]
        window = desktop(stack)
        sidecar, sidecar_password = registered_sidecar(config["client_version"], remote["pid"])
        wait_for(lambda: list(DESKTOP_ROOT.glob("desktop/logs/*/main.log")), "The packaged startup log was absent")
        verify_packaged_renderer(config["client_version"])
        sidecar_port = sidecar["port"]
        verify(request(sidecar_port, "GET", session_path, sidecar_password)[0] == 404,
               "The remote-only session already exists on the built-in sidecar")
        attach(window, password)
        prompt = workload["prompt_template"] % 1
        with LoopbackPaths({REMOTE_PORT, MODEL_PORT, sidecar_port}) as paths:
            window.fill(445, 717, prompt)
            window.click(978, 757)
            window.observe("15-turn-completed", SESSION_TITLE, workload["expected_reply"], crop="1100x300+10+43")
            history = verify_history(session_path, password, prompt, workload)
            workspace = verify_workspace(window, session["id"], password) if "workspace" in config else None
        verify_routing(paths, session_path, sidecar_port, workspace)
        current = data(REMOTE_PORT, "GET", session_path, password)["data"]
        verify(current["location"]["directory"] == str(PROJECT), "The remote session moved out of its workspace")
        status, error = request(sidecar_port, "GET", session_path, sidecar_password)
        verify(status == 404 and error.get("_tag") == "SessionNotFoundError",
               "The built-in sidecar returned unexpected state for the remote session after the desktop turn")
        report = {
            "desktop": identity,
            "remote": {**remote, "anonymous_status": 401, "wrong_password_status": 401,
                       "desktop_rejected_wrong_password": True},
            "sidecar": {**sidecar, "remote_session_status": status},
            "workspace": str(PROJECT), "session": session["id"], "workload_sha256": config["workload_sha256"],
            "history": history, "request_paths": "request-paths.json",
        }
        if workspace:
            report["workspace_checks"] = workspace
        (EVIDENCE / "evidence.json").write_text(json.dumps(report, indent=2) + "\n")


if __name__ == "__main__":
    main()
