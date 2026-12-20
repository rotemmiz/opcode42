#!/usr/bin/env python3
"""Start isolated V2 endpoints for the Android device journeys."""

import argparse
import contextlib
import hashlib
import http.client
from ipaddress import IPv4Address, IPv4Network
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "conformance" / "rewrite"))
from capture import PASSWORD, ROOT, probe, sha256
from v2_daemon import ORACLE, select_daemon


USER = "opencode"
LOOPBACK = "127.0.0.1"
LAN_NETWORKS = tuple(map(IPv4Network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")))
# Both endpoints reuse these identifiers to expose cross-server cache leaks.
SESSION_ID = "ses_android_v2_read"
PAGE_SIZE = 20
TIMESTAMP = 1730000000000
STREAM_DELAYS_MS = (350, 6_000, 6_000)
ACTIVE_FOLD_DELAYS_MS = (350, 12_000, 12_000)
CATALOG_DELAYS_MS = (350, 1_500, 1_500)
CATALOG_SESSION_ID = "ses_android_v2_catalog"
CATALOG_SESSION_TITLE = "Android V2 catalog picker"
CATALOG_MODEL_ID = "catalog-scripted"
CATALOG_VARIANT = "catalog-fast"
CATALOG_AGENT_ID = "catalog-builder"


def request(port, method, path, body=None, *, host=LOOPBACK, password=PASSWORD):
    result = probe(port, method, path, USER, body, host=host, password=password)
    if result["status"] != 200 or result["media_type"] != "application/json":
        raise RuntimeError(f"{method} {path}: {result}")
    return result["body"]


def initialize_workspace(workspace, env):
    workspace.mkdir(parents=True)
    # Different root commits give the disposable repositories distinct project IDs.
    git = ["git", "-c", "user.name=Opcode Android Fixture", "-c", "user.email=fixture@example.invalid"]
    subprocess.run([*git, "init", "--quiet"], cwd=workspace, env=env, check=True)
    subprocess.run([*git, "commit", "--quiet", "--allow-empty", "-m", workspace.name],
                   cwd=workspace, env=env, check=True)


@contextlib.contextmanager
def server(binary, config, state, log, project, *, model_config=None, prepare=None,
           host=LOOPBACK, password=PASSWORD):
    workspace = state / project
    tmp = state / "tmp"
    tmp.mkdir(parents=True)
    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(state),
        "TMPDIR": str(tmp),
        "USER": "opcode42-android-fixture",
        "LOGNAME": "opcode42-android-fixture",
        "CI": "1",
        "OPENCODE_DISABLE_AUTOUPDATE": "true",
        "OPENCODE_DISABLE_MODELS_FETCH": "true",
        **{f"XDG_{key}_HOME": str(state / key.lower()) for key in ("CONFIG", "DATA", "STATE", "CACHE")},
    }
    expected_version = config.get("version", ORACLE.removeprefix("v"))
    if model_config is not None:
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(model_config)
    initialize_workspace(workspace, env)
    if prepare is not None:
        workspace = prepare(workspace, env)
    password_env = config["password_env"]
    if password_env in env or password_env == "OPENCODE_CONFIG_CONTENT":
        raise ValueError(f"password_env must not replace the fixture environment: {password_env}")
    daemon_env = {**env, password_env: password}
    with socket.socket() as listener:
        listener.bind((host, 0))
        port = listener.getsockname()[1]
    replacements = {"<port>": str(port), LOOPBACK: host}
    args = [replacements.get(arg, arg) for arg in config["arguments"]]
    with log.open("wb") as stream, subprocess.Popen(
        [binary, *args], cwd=workspace, env=daemon_env, stdout=stream, stderr=stream,
    ) as daemon:
        try:
            for _ in range(100):
                if daemon.poll() is not None:
                    raise RuntimeError(f"{project} server exited with {daemon.returncode}. See {log}.")
                try:
                    ready = probe(port, "GET", config["readiness"], USER, host=host, password=password)
                except (ConnectionError, TimeoutError, http.client.HTTPException):
                    time.sleep(0.1)
                    continue
                if ready["status"] == 503:
                    time.sleep(0.1)
                    continue
                if ready["status"] != 200 or ready["media_type"] != "application/json":
                    raise RuntimeError(f"Unexpected readiness response: {ready}")
                info = ready["body"]
                if info["version"] != expected_version or info["pid"] != daemon.pid:
                    raise RuntimeError(f"Unexpected server identity: {info}")
                break
            else:
                raise RuntimeError(f"{project} server did not become ready. See {log}.")
            if probe(port, "GET", config["readiness"], None, host=host)["status"] != 401:
                raise RuntimeError(f"{project} server did not require credentials")
            yield port, workspace, env
        finally:
            if daemon.poll() is None:
                daemon.terminate()
                try:
                    daemon.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    daemon.kill()


def seed(port, workspace, primary):
    label = "Primary" if primary else "Secondary"
    project = request(port, "GET", "/api/location")["project"]
    title = f"{label} V2 transcript"
    count = PAGE_SIZE + 2 if primary else 1
    transcript = {
        "info": {
            "id": SESSION_ID,
            "projectID": project["id"],
            "title": title,
            "location": {"directory": str(workspace)},
            "cost": 0,
            "tokens": {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}},
            "time": {"created": TIMESTAMP, "updated": TIMESTAMP + count},
        },
        "messages": [
            {"id": f"msg_android_v2_read_{i:02}", "type": "user", "text": f"{label} transcript line {i:02}",
             "files": [], "time": {"created": TIMESTAMP + i}}
            for i in range(1, count + 1)
        ],
    }
    request(port, "POST", "/api/experimental/session/import", transcript)
    if primary:
        for i in range(1, PAGE_SIZE + 1):
            request(port, "POST", "/api/session", {"title": f"Primary V2 session {i:02}"})

    sessions = f"/api/session?limit={PAGE_SIZE}&order=desc"
    history = f"/api/session/{SESSION_ID}/message"
    first_page = request(port, "GET", sessions)
    first_history = request(port, "GET", f"{history}?limit={PAGE_SIZE}&order=desc")
    messages = first_history["data"]
    if primary:
        next_page = request(port, "GET", "/api/session?" + urlencode({"cursor": first_page["cursor"]["next"]}))
        next_history = request(port, "GET", history + "?" + urlencode({"cursor": first_history["cursor"]["next"]}))
        if SESSION_ID in {session["id"] for session in first_page["data"]}:
            raise RuntimeError("Primary transcript already appears on the first session page")
        if len(messages) != PAGE_SIZE or len(next_history["data"]) != count - PAGE_SIZE:
            raise RuntimeError("Primary transcript did not span two history pages")
        messages = messages + next_history["data"]
    else:
        next_page = first_page
    if [message["text"] for message in messages] != [message["text"] for message in reversed(transcript["messages"])]:
        raise RuntimeError(f"{label} endpoint returned unexpected transcript text or order")
    target, = next_page["data"]
    if target["id"] != SESSION_ID or target["title"] != title or target["projectID"] != project["id"]:
        raise RuntimeError(f"Unexpected seeded transcript: {target}")
    project, = request(port, "GET", "/api/project")
    digest = hashlib.sha256(json.dumps(transcript["messages"], sort_keys=True).encode()).hexdigest()
    return {"project": project, "transcript_sha256": digest, "session": target}


def seed_alternate_project(port, workspace, env):
    initialize_workspace(workspace, env)
    session = request(port, "POST", "/api/session", {
        "title": "Alternate V2 session",
        "location": {"directory": str(workspace)},
    })["data"]
    project, = (project for project in request(port, "GET", "/api/project") if project["canonical"] == str(workspace))
    matching_sessions = request(port, "GET", "/api/session?" + urlencode({"project": project["id"]}))["data"]
    if [entry["id"] for entry in matching_sessions] != [session["id"]]:
        raise RuntimeError("Alternate project did not isolate its own session on the primary endpoint")
    return {"project": project, "session": session}


def start_read_fixture(stack, binary, config, state, output, fixture, *, model_config=None):
    roles = {}
    ports = []
    for role in ("primary", "secondary"):
        port, workspace, env = stack.enter_context(server(
            binary, config, state / role, output / f"{role}-backend.log", f"{role}-project",
            model_config=model_config if role == "primary" else None,
        ))
        roles[role] = seed(port, workspace, primary=(role == "primary"))
        if role == "primary":
            roles[role]["alternate"] = seed_alternate_project(port, workspace.parent / "alternate-project", env)
        ports.append(port)
    if roles["primary"]["project"]["id"] == roles["secondary"]["project"]["id"]:
        raise RuntimeError("Fixture servers resolved to the same project ID")
    fixture["role"] = roles
    return ports


def configure_catalog(model):
    provider = model["providers"]["fixture"]
    provider["name"] = "Catalog Fixture Provider"
    provider["models"][CATALOG_MODEL_ID] = {
        **provider["models"]["scripted"],
        "modelID": "scripted",
        "name": "Scripted Catalog Alias",
        "variants": [{"id": CATALOG_VARIANT}],
    }
    model["agents"] = {
        CATALOG_AGENT_ID: {"description": "Catalog Fixture Builder", "mode": "primary", "model": model["model"]},
    }


def seed_catalog_session(port, workspace):
    session = request(port, "POST", "/api/session", {
        "id": CATALOG_SESSION_ID,
        "title": CATALOG_SESSION_TITLE,
        "model": {"providerID": "fixture", "id": "scripted"},
        "agent": "build",
    })["data"]
    if session["id"] != CATALOG_SESSION_ID or session["model"]["id"] != "scripted" or session["agent"] != "build":
        raise RuntimeError("The catalog fixture did not seed a session with the baseline model and agent")
    query = urlencode({"location[directory]": str(workspace)})
    model_route = f"/api/model?{query}"
    match = None
    for _ in range(50):
        result = probe(port, "GET", model_route, USER)
        if result["status"] == 200 and result["media_type"] == "application/json":
            models = result["body"]
            match = next((model for model in models["data"] if model["id"] == CATALOG_MODEL_ID), None)
            if match is not None:
                break
        elif result["status"] != 503:
            raise RuntimeError(f"The model catalog returned HTTP {result['status']}")
        time.sleep(0.1)
    if match is None:
        raise RuntimeError("The catalog fixture did not report its configured model alias")
    agents = request(port, "GET", f"/api/agent?{query}")
    if any(body["location"]["directory"] != str(workspace) for body in (models, agents)):
        raise RuntimeError("The catalog fixture resolved the wrong workspace")
    variants = [variant["id"] for variant in match["variants"]]
    if not match["enabled"] or match["modelID"] != "scripted" or CATALOG_VARIANT not in variants:
        raise RuntimeError(f"The catalog alias has unexpected availability or variants: enabled={match['enabled']}, variants={variants}")
    if not any(agent["id"] == CATALOG_AGENT_ID and agent["mode"] == "primary" and not agent["hidden"]
               for agent in agents["data"]):
        raise RuntimeError("The catalog fixture did not report its selectable agent")
    return session["id"]


def start_push_fixture(stack, binary, config, state, output, fixture):
    capture = Path(os.environ.get("ANDROID_E2E_PUSH_CAPTURE") or ROOT / "fixtures" / "android-push-v2.4.5.json")
    relay = json.loads(capture.read_text())["relay"]
    session_id = relay["notification"]["decrypted"]["sessionID"]
    endpoints = {}
    ports = []
    for role in ("primary", "secondary"):
        port, workspace, _ = stack.enter_context(server(
            binary, config, state / role, output / f"{role}-push-backend.log", f"{role}-push-project",
        ))
        location = request(port, "GET", "/api/location")
        title = f"{role.title()} V2 push transcript"
        text = f"{role.title()} push transcript content"
        transcript = {
            "info": {
                "id": session_id,
                "projectID": location["project"]["id"],
                "title": title,
                "location": {"directory": str(workspace)},
                "cost": 0,
                "tokens": {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}},
                "time": {"created": TIMESTAMP, "updated": TIMESTAMP + 1},
            },
            "messages": [
                {"id": "msg_android_push_fixture", "type": "user", "text": text, "files": [],
                 "time": {"created": TIMESTAMP + 1}},
            ],
        }
        request(port, "POST", "/api/experimental/session/import", transcript)
        messages = request(port, "GET", f"/api/session/{session_id}/message")["data"]
        if len(messages) != 1 or messages[0]["text"] != text:
            raise RuntimeError(f"{role} push endpoint did not preserve its transcript")
        endpoints[role] = {"sessionID": session_id, "title": title, "projectID": location["project"]["id"]}
        ports.append(port)
    fixture["push"] = {"capture": capture.name, "capture_sha256": sha256(capture), "endpoints": endpoints}
    return ports


def start_stream_fixture(stack, binary, config, state, output, fixture, *, profile="stream", image_sha256=None,
                         chunk_delays=None):
    from v2_scripted_model import WORKLOAD, scripted_model

    catalog = profile == "catalog"
    delays = chunk_delays or (CATALOG_DELAYS_MS if catalog else STREAM_DELAYS_MS)
    model = stack.enter_context(scripted_model(
        state / "provider", output / "provider.log", chunk_delays_ms=delays, image_sha256=image_sha256,
    ))
    if catalog:
        configure_catalog(model)
    if image_sha256 is not None:
        model["experimental"] = {"media_blob": True}
    port, workspace, _ = stack.enter_context(server(
        binary, config, state / profile, output / f"{profile}-backend.log", f"{profile}-project", model_config=model,
    ))
    if request(port, "GET", "/api/session?limit=1")["data"]:
        raise RuntimeError("The streaming fixture must start without sessions")
    project = request(port, "GET", "/api/location")["project"]
    if project["canonical"] != str(workspace):
        raise RuntimeError(f"The streaming fixture resolved the wrong project: {project}")
    scripted = {
        "project": project,
        "model": model["model"],
        "workload": WORKLOAD.name,
        "workload_sha256": sha256(WORKLOAD),
        "chunk_delays_ms": delays,
    }
    if catalog:
        scripted["session_id"] = seed_catalog_session(port, workspace)
        scripted["selection"] = {
            "model": {"providerID": "fixture", "id": CATALOG_MODEL_ID, "variant": CATALOG_VARIANT},
            "agent": CATALOG_AGENT_ID,
        }
    fixture[profile] = scripted
    return port, None


def seed_decisions(port, workspace, records, secondary):
    resource = workspace / ("secondary-review.txt" if secondary else "primary-review.txt")
    resource.write_text("Synthetic permission fixture.\n")
    owner, other = [request(port, "POST", "/api/session", records[name]["request"])["data"] for name in (
        "owner-session-create", "other-session-create",
    )]
    # Keep the modal permission sheet in its own session so both form cards can be exercised first.
    permission_owner = request(port, "POST", "/api/session", {
        **records["owner-session-create"]["request"],
        "id": "ses_android_interactions_permission",
        "title": "Permission owner (secondary)" if secondary else "Permission owner",
    })["data"]
    forms = []
    for session, name in (
        (owner, "form-create-conditional"),
        (other, "form-create-for-cancellation"),
        (permission_owner, "form-create-for-cancellation"),
    ):
        path = f"/api/session/{session['id']}/form"
        payload = records[name]["request"]
        if secondary and session == owner:
            mode, *fields = payload["fields"]
            payload = {
                **payload,
                "title": "Secondary review preferences",
                "fields": [{**mode, "description": "Choose the secondary review mode."}, *fields],
            }
        if session == permission_owner:
            payload = {
                **payload,
                "id": "frm_android_switch_pending",
                "title": "Secondary pending review" if secondary else "Primary pending review",
            }
        form = request(port, "POST", path, payload)["data"]
        if request(port, "GET", f"{path}/{form['id']}")["data"]["state"] != {"status": "pending"}:
            raise RuntimeError(f"Seeded form did not remain pending: {form}")
        forms.append(form)
    permission_path = f"/api/session/{permission_owner['id']}/permission"
    permission = request(port, "POST", permission_path, {
        **records["permission-create"]["request"],
        "resources": [str(resource)],
        "save": [str(resource)],
    })["data"]
    if permission["effect"] != "ask":
        raise RuntimeError(f"Seeded permission did not require approval: {permission}")
    pending = request(port, "GET", f"{permission_path}/{permission['id']}")["data"]
    return {"forms": forms, "permission": pending}


def start_decisions_fixture(stack, binary, config, state, output, fixture):
    capture_path = ROOT / "fixtures" / "android-interactions-v2.4.5.json"
    capture = json.loads(capture_path.read_text())
    records = {entry["name"]: entry for entry in capture["http"]}
    endpoints = {}
    ports = []
    for role in ("primary", "secondary"):
        port, workspace, _ = stack.enter_context(server(
            binary, config, state / role, output / f"{role}-decisions-backend.log", f"{role}-decisions-project",
        ))
        endpoints[role] = seed_decisions(port, workspace, records, secondary=(role == "secondary"))
        ports.append(port)
    fixture["decisions"] = {
        "capture": capture_path.name,
        "capture_sha256": sha256(capture_path),
        "endpoints": endpoints,
    }
    return ports


def start_media_fixture(stack, binary, config, state, output, fixture, *, active_fold=False):
    image = Path(__file__).resolve().parents[1] / "app" / "src" / "androidTest" / "assets" / "v2-media-fixture.png"
    digest = sha256(image)
    delays = ACTIVE_FOLD_DELAYS_MS if active_fold else None
    port, secondary = start_stream_fixture(
        stack, binary, config, state, output, fixture, image_sha256=digest, chunk_delays=delays,
    )
    project = fixture["stream"]["project"]
    rotation_session = "ses_android_media_rotation"
    transcript = {
        "info": {
            "id": rotation_session,
            "projectID": project["id"],
            "title": "Android rotation fixture",
            "location": {"directory": project["canonical"]},
            "cost": 0,
            "tokens": {"input": 0, "output": 0, "reasoning": 0, "cache": {"read": 0, "write": 0}},
            "time": {"created": TIMESTAMP, "updated": TIMESTAMP + PAGE_SIZE},
        },
        "messages": [
            {
                "id": f"msg_android_rotation_{index:02}",
                "type": "user",
                "text": f"Rotation transcript {index:02}\nFollow the stable scroll anchor across display rotation.",
                "files": [],
                "time": {"created": TIMESTAMP + index},
            }
            for index in range(1, PAGE_SIZE + 1)
        ],
    }
    request(port, "POST", "/api/experimental/session/import", transcript)
    history = request(port, "GET", f"/api/session/{rotation_session}/message?limit={PAGE_SIZE}&order=asc")["data"]
    if [entry["id"] for entry in history] != [entry["id"] for entry in transcript["messages"]]:
        raise RuntimeError("The rotation fixture history was not preserved")
    fixture["media"] = {"image_sha256": digest, "image_mime_type": "image/png", "rotation_session": rotation_session}
    return port, secondary


def start_events_fixture(stack, binary, config, state, output, fixture, *, tool):
    from v2_event_proxy import CONTROL, event_proxy

    frames = None
    if tool:
        from v2_workspace_fixture import workspace_model

        model = stack.enter_context(workspace_model(state, output, events=True))
        upstream, _, _ = stack.enter_context(server(
            binary, config, state / "events", output / "events-backend.log", "events-project", model_config=model,
        ))
        frames = output / "native-tool-events.jsonl"
    else:
        upstream, _ = start_stream_fixture(stack, binary, config, state, output, fixture)
    log = output / "event-proxy.jsonl"
    proxy = stack.enter_context(event_proxy(upstream, PASSWORD, log, tool_frames=frames))
    fixture["events"] = {"control": CONTROL, "evidence": log.name}
    if frames is not None:
        fixture["events"]["tool_frames"] = frames.name
    return proxy, None


def start_lan_fixture(stack, binary, config, state, output, fixture, address, password):
    title = "Android V2 LAN discovery fixture"
    port, _, _ = stack.enter_context(server(
        binary, config, state / "lan", output / "lan-backend.log", "lan-project",
        host=address, password=password,
    ))
    session = request(port, "POST", "/api/session", {"title": title}, host=address, password=password)["data"]
    stored = request(port, "GET", f"/api/session/{session['id']}", host=address, password=password)["data"]
    if stored["id"] != session["id"] or stored["title"] != title:
        raise RuntimeError("The V2 server did not retain the LAN fixture session")
    fixture["lan"] = {
        "address": address,
        "port": port,
        "service_name": f"opencode-{port}",
        "service_type": "_http._tcp",
        "session_id": stored["id"],
        "session_title": title,
    }
    return port, None


def start_firebase_fixture(stack, binary, config, state, output, fixture, password):
    title = "Android FCM physical fixture"
    permissions = [{"action": "read", "resource": "*", "effect": "ask"}]
    port, workspace, _ = stack.enter_context(server(
        binary, config, state / "firebase", output / "firebase-backend.log", "firebase-project",
        host=LOOPBACK, password=password,
    ))
    session = request(port, "POST", "/api/session", {
        "title": title, "location": {"directory": str(workspace)}, "permissions": permissions,
    }, password=password)["data"]
    stored = request(port, "GET", f"/api/session/{session['id']}", password=password)["data"]
    if (stored["id"] != session["id"] or stored["title"] != title
            or stored["location"]["directory"] != str(workspace) or stored["permissions"] != permissions):
        raise RuntimeError("The V2 server did not retain the Firebase fixture session and permission rules")
    push = request(port, "GET", "/api/experimental/push", password=password)["data"]
    if push["devices"] != [] or push["sessions"] != {}:
        raise RuntimeError("The Firebase fixture started with existing V2 push state")
    fixture["firebase"] = {"session_id": stored["id"], "session_title": title}
    return port, None


def lan_address(value):
    try:
        address = IPv4Address(value)
    except ValueError as error:
        raise argparse.ArgumentTypeError("--lan-address requires a private IPv4 interface address") from error
    if str(address) != LOOPBACK and not any(address in network for network in LAN_NETWORKS):
        raise argparse.ArgumentTypeError("--lan-address requires a private IPv4 interface address")
    return str(address)


def stop(signum, frame):
    raise SystemExit(0)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("daemon_file", type=Path, help="pinned release archive, verified release binary, or candidate executable")
    parser.add_argument("--candidate-config", type=Path, help="launch a local candidate using these supplied settings")
    parser.add_argument("output", type=Path)
    parser.add_argument(
        "--profile",
        choices=("read", "release", "stream", "catalog", "decisions", "workspace", "push", "media",
                 "events", "events-tool", "media-active-fold", "lan", "firebase"),
        default="read",
    )
    parser.add_argument("--lan-address", type=lan_address,
                        help="explicit LAN address for the lan profile, or 127.0.0.1 for host-only verification")
    parser.add_argument("--verify-workspace", action="store_true", help="Run the workspace recipe on the host without a device")
    args = parser.parse_args()
    if (args.profile == "lan") != bool(args.lan_address):
        parser.error("--profile lan and --lan-address must be used together")
    if args.verify_workspace and args.profile != "workspace":
        parser.error("--verify-workspace requires --profile workspace")
    signal.signal(signal.SIGTERM, stop)
    output = args.output.resolve()
    with tempfile.TemporaryDirectory(prefix="opcode42-android-v2-") as directory, contextlib.ExitStack() as stack:
        state = Path(directory).resolve()
        try:
            daemon = select_daemon(args.daemon_file, args.candidate_config, state)
        except (OSError, ValueError) as error:
            parser.error(str(error))
        binary, config = daemon.binary, daemon.settings
        fixture = daemon.evidence()
        password = secrets.token_urlsafe(24) if args.profile in {"lan", "firebase"} else PASSWORD
        if args.profile == "lan":
            primary, secondary = start_lan_fixture(
                stack, binary, config, state, output, fixture, args.lan_address, password,
            )
        elif args.profile == "firebase":
            primary, secondary = start_firebase_fixture(stack, binary, config, state, output, fixture, password)
        elif args.profile == "workspace":
            from v2_workspace_fixture import start_workspace_fixture, verify_workspace_fixture

            primary, secondary = start_workspace_fixture(stack, server, binary, config, state, output, fixture)
        elif args.profile in {"read", "release"}:
            model = None
            if args.profile == "release":
                from v2_scripted_model import scripted_model

                model = stack.enter_context(scripted_model(state / "provider", output / "provider.log"))
            primary, secondary = start_read_fixture(stack, binary, config, state, output, fixture, model_config=model)
        elif args.profile == "decisions":
            primary, secondary = start_decisions_fixture(stack, binary, config, state, output, fixture)
        elif args.profile == "push":
            primary, secondary = start_push_fixture(stack, binary, config, state, output, fixture)
        elif args.profile in {"media", "media-active-fold"}:
            primary, secondary = start_media_fixture(
                stack, binary, config, state, output, fixture, active_fold=args.profile == "media-active-fold",
            )
        elif args.profile in {"events", "events-tool"}:
            primary, secondary = start_events_fixture(
                stack, binary, config, state, output, fixture, tool=args.profile == "events-tool",
            )
        else:
            primary, secondary = start_stream_fixture(
                stack, binary, config, state, output, fixture, profile=args.profile,
            )
        (output / "v2-fixture.json").write_text(json.dumps(fixture, indent=2) + "\n")
        if args.verify_workspace:
            verify_workspace_fixture(primary, secondary, output, fixture)
            print(f"Workspace verification passed. See {output / 'workspace-evidence.json'}.")
            return
        descriptor, ready = tempfile.mkstemp(prefix="connections.", dir=output)
        with os.fdopen(descriptor, "w") as stream:
            stream.write(f"{primary}\n{secondary or ''}\n{password}\n")
        Path(ready).replace(output / "connections")
        while True:
            signal.pause()


if __name__ == "__main__":
    main()
