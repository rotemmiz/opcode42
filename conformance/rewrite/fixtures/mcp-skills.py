import base64
import hashlib
import json
import os
from pathlib import Path
import sys
import threading
import time


state = Path(sys.argv[1])
trace = Path(sys.argv[2])
extension = "io.modelcontextprotocol/skills"
root = "skill://fixture/deploy/"
manifest = b"---\nname: deploy\ndescription: Preview deployment\n---\n# Deploy\n"
files = {"SKILL.md": manifest, "notes.txt": b"Deployment notes\n", "sample.bin": b"\x00\xff\x10"}
hidden_root = "skill://billing/disputes/"
blocked_root = "skill://billing/blocked/"
hidden_files = {"SKILL.md": b"---\nname: disputes\ndescription: Preview disputes\n---\n# Disputes\n"}
blocked_files = {"SKILL.md": b"---\nname: blocked\ndescription: Preview blocked\n---\n# Blocked\n"}
output = threading.Lock()


def send(message):
    with output:
        print(json.dumps(message), flush=True)


def record(method, params=None):
    with output, trace.open("a") as log:
        log.write(json.dumps({"method": method, "params": params or {}, "pid": os.getpid()}) + "\n")


def skill(directory, name, description, contents):
    resources = [{"uri": directory + file, "size": len(data), "digest": "sha256:" + hashlib.sha256(data).hexdigest()}
                 for file, data in contents.items()]
    return {"uri": directory + "SKILL.md", "frontmatter": {"name": name, "description": description},
            "resources": resources}


def changed():
    seen = 0
    while True:
        try:
            settings = json.loads(state.read_text())
            stamp = settings.get("publish", 0)
            if settings.get("terminate") == os.getpid():
                record("fixture/exit")
                os._exit(19)
        except (OSError, ValueError):
            stamp = seen
        if stamp != seen:
            seen = stamp
            send({"jsonrpc": "2.0", "method": "notifications/resources/list_changed"})
        time.sleep(0.05)


def result(method, params):
    if method == "initialize":
        if json.loads(state.read_text()).get("offline"):
            raise RuntimeError("Fixture skill server is offline")
        return {
            "protocolVersion": "2025-11-25",
            "serverInfo": {"name": "skill-fixture", "version": "1.0", "title": "Skill fixture"},
            "capabilities": {"resources": {"listChanged": True}, "extensions": {extension: {}}},
        }
    if method == "resources/list":
        return {"resources": []}
    if method == "resources/templates/list":
        return {"resourceTemplates": []}
    if method == "skills/list":
        folders = ("skill://billing/deploy/", "skill://support/deploy/") if json.loads(state.read_text()).get(
            "catalog") == "duplicates" else (root,)
        return {"skills": [skill(folder, "deploy", "Preview deployment", files) for folder in folders]}
    if method == "skills/get":
        uri = params["uri"]
        if uri in (hidden_root + "SKILL.md", "skill://billing/alias/SKILL.md"):
            return {"skill": skill(hidden_root, "disputes", "Preview disputes", hidden_files)}
        if uri == blocked_root + "SKILL.md":
            return {"skill": skill(blocked_root, "blocked", "Preview blocked", blocked_files)}
        if uri == root + "SKILL.md":
            return {"skill": skill(root, "deploy", "Preview deployment", files)}
        if uri == "skill://billing/dynamic/SKILL.md":
            entry = skill("skill://billing/dynamic/", "dynamic", "Dynamic fixture", {})
            entry["resources"] = "dynamic"
            return {"skill": entry}
        if uri == "skill://billing/missing-manifest/SKILL.md":
            return {"skill": skill("skill://billing/missing-manifest/", "missing-manifest", "Incomplete fixture", {})}
        raise RuntimeError("Fixture skill URI unavailable")
    if method == "resources/read":
        uri = params["uri"]
        folder, _, name = uri.rpartition("/")
        data = {hidden_root: hidden_files, blocked_root: blocked_files}.get(folder + "/", files)[name]
        mode = json.loads(state.read_text()).get(name)
        if mode == "unavailable":
            raise RuntimeError("Fixture resource unavailable")
        if mode == "digest":
            data = data[:-1] + b"!"
        if mode == "size":
            data += b"!"
        item = {"uri": uri}
        if name.endswith(".bin"):
            item["blob"] = base64.b64encode(data).decode()
        else:
            item["text"] = data.decode()
        return {"contents": [item]}
    raise RuntimeError("Unexpected method " + method)


threading.Thread(target=changed, daemon=True).start()
for line in sys.stdin:
    request = json.loads(line)
    if "id" not in request:
        continue
    record(request["method"], request.get("params"))
    response = {"jsonrpc": "2.0", "id": request["id"]}
    try:
        response["result"] = result(request["method"], request.get("params", {}))
    except (KeyError, RuntimeError) as error:
        response["error"] = {"code": -32000, "message": str(error)}
    send(response)
