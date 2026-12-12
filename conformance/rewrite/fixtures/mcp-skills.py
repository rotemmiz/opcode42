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
output = threading.Lock()


def send(message):
    with output:
        print(json.dumps(message), flush=True)


def record(method, params=None):
    with output, trace.open("a") as log:
        log.write(json.dumps({"method": method, "params": params or {}, "pid": os.getpid()}) + "\n")


def resources(directory):
    return [{"uri": directory + name, "size": len(data), "digest": "sha256:" + hashlib.sha256(data).hexdigest()}
            for name, data in files.items()]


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
        return {"skills": [{"uri": folder + "SKILL.md",
                            "frontmatter": {"name": "deploy", "description": "Preview deployment"},
                            "resources": resources(folder)} for folder in folders]}
    if method == "resources/read":
        uri = params["uri"]
        name = uri.rsplit("/", 1)[-1]
        data = files[name]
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
