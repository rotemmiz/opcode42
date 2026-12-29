#!/usr/bin/env python3
"""Pair session image jobs, provider edits, cancellation, and restart receipts."""

import base64
from contextlib import ExitStack, suppress
from dataclasses import replace
import json
import os
import signal
from threading import Event
import time
from urllib.parse import urlencode

from capture import normalize, probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import FixtureHTTPHandler, PASSWORD, USER, loopback_http, pair_checks, prepare, server
from v2_event_bootstrap_fixture import Stream
from v2_generate_image_fixture import PNG, config, form_fields
from v2_instruction_fixture import provider as chat_provider

JOB = "/api/experimental/job"
SESSION = "ses_session_image_fixture"
TOOL = "generate_image"


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    if daemon.source == "pinned-release":
        service = state / "config/opencode/service.json"
        service.parent.mkdir(parents=True, exist_ok=True)
        service.write_text(json.dumps({"password": PASSWORD}))
        daemon = replace(daemon, settings={**daemon.settings, "arguments": [*daemon.settings["arguments"], "--service"]})
    (workspace / "reference.png").write_bytes(base64.b64decode(PNG))
    names = {str(workspace.resolve()): "<workspace>", str(workspace): "<workspace>"}
    checks, received = {}, []
    release = {case: Event() for case in ("edit", "cancel", "restart", "deny")}

    class ImageProvider(FixtureHTTPHandler):
        def do_POST(self):
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            media = self.headers["Content-Type"]
            data = form_fields(media, raw) if media.startswith("multipart/") else json.loads(raw)
            received.append({"path": self.path, "auth": self.headers.get("Authorization"),
                             "variant": self.headers.get("X-Image-Variant"), "body": data})
            release[data["prompt"]].wait(timeout=25)
            with suppress(BrokenPipeError, ConnectionResetError):
                self.reply(200, {"data": [{"b64_json": PNG}]})

    def script(text, request):
        if text not in release:
            return {"role": "assistant", "content": "Image fixture acknowledgement."}, "stop"
        tool_names = {tool["function"]["name"] for tool in request.get("tools", [])}
        if text != "deny":
            require(TOOL in tool_names, f"{daemon.source} missing tool in {tool_names!r}")
        args = {"prompt": text, "path": f"renders/{text}.jpg"}
        if text == "edit":
            args.update(images=["reference.png"], model="native/image#vivid")
        return {"role": "assistant", "tool_calls": [{"index": 0, "id": "call_" + text, "type": "function",
                "function": {"name": TOOL, "arguments": json.dumps(args)}}]}, "tool_calls"

    def api(method, route, body=None, status=200):
        result = probe(port, method, route, USER, body, password=PASSWORD)
        require(result["status"] == status, f"{daemon.source} {method} {route}: {result!r}")
        return (result.get("body") or {}).get("data")

    def history():
        return api("GET", f"/api/session/{SESSION}/message?order=asc")

    def notices():
        return [row for row in history() if row.get("metadata", {}).get("source") == TOOL]

    def start(case):
        api("POST", f"/api/session/{SESSION}/prompt", {"text": case})
        def result():
            return next((span["state"] for row in history() for span in row.get("content", [])
                         if isinstance(span, dict) and span.get("id") == "call_" + case and span.get("name") == TOOL
                         and span.get("state", {}).get("status") in ("completed", "error")), None)
        return until(result, f"{daemon.source} {case} tool result", timeout=20)

    def job_view(row):
        require(row["kind"] == "image" and row["sessionID"] == SESSION and row["time"]["started"] > 0, f"bad job {row!r}")
        return normalize({**row, "time": sorted(row["time"])}, names)

    def event(job_id, status):
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            frame = stream.frame(deadline)
            if frame and frame["data"]["info"]["id"] == job_id and frame["data"]["info"]["status"] == status:
                return job_view(frame["data"]["info"])
        raise RuntimeError(f"{daemon.source} missing {status} event for {job_id}")

    def jobs(**scope):
        return api("GET", JOB + "?" + urlencode({"sessionID": SESSION, "kind": "image", **scope}))

    def submit(case):
        result = start(case)
        require(result["status"] == "completed", f"{daemon.source} submission {case}: {result!r}")
        job_id = result["metadata"]["jobID"]
        names[job_id] = f"<{case} job>"
        checks[case + " tool result"] = normalize({key: result[key] for key in ("status", "content", "metadata")}, names)
        rows = jobs(status="running")
        require([row["id"] for row in rows] == [job_id], f"{daemon.source} running jobs: {rows!r}")
        checks[case + " list"] = job_view(rows[0])
        checks[case + " running event"] = event(job_id, "running")
        until(lambda: any(row["body"].get("prompt") == case for row in received), case + " provider request", timeout=12)
        return job_id

    def notice(case, job_id, status):
        row = until(lambda: next((row for row in notices() if row["metadata"]["jobID"] == job_id), None),
                    f"{daemon.source} {case} notice", timeout=20)
        require(row["metadata"]["state"] == status, f"{daemon.source} {case} notice: {row!r}")
        checks[case + " notice"] = normalize({key: row[key] for key in ("description", "text", "metadata")}, names)
        until(lambda: not jobs(), f"{daemon.source} consumed {case} job")

    with loopback_http(ImageProvider) as origin, chat_provider(*(Event() for _ in range(4)), chat_override=script) as (chat, _, _):
        native = config(origin)["providers"]["native"]
        native["models"] = {"image": native["models"]["image"]}
        native["models"]["image"]["capabilities"] = {"input": ["text", "image"], "output": ["image"]}
        chat["providers"]["native"] = native
        chat["enabled_providers"] = ["fixture", "native"]
        chat["experimental"] = {"image_generate": {"model": "native/image"}, "full_codemode": False}
        chat["permissions"] = [{"action": action, "resource": "*", "effect": "allow"}
                               for action in (TOOL, "edit", "read")]
        chat["permissions"].append({"action": "execute", "resource": "*", "effect": "deny"})
        env.update(OPENCODE_CONFIG_CONTENT=json.dumps(chat), OPENCODE_DISABLE_FREE_MODELS="true")
        with server(daemon, state, workspace, env) as (port, pid, _), ExitStack() as stack:
            stream = Stream(stack, port, "image jobs", query=urlencode({"types": "experimental.job.updated"}))
            catalog = "/api/model?" + urlencode({"types": "image", "location[directory]": str(workspace)})
            until(lambda: any(row["providerID"] == "native" for row in api("GET", catalog)), "image model discovery", timeout=15)
            api("POST", "/api/session", {"id": SESSION, "title": "Image jobs", "agent": "build",
                                         "model": {"providerID": "fixture", "id": "scripted"},
                                         "location": {"directory": str(workspace)}})
            edited = submit("edit")
            release["edit"].set()
            notice("edit", edited, "completed")
            checks["edit completed event"] = event(edited, "completed")
            require((workspace / "renders/edit.png").read_bytes() == base64.b64decode(PNG)
                    and not (workspace / "renders/edit.jpg").exists(), "saved image has the wrong format or contents")
            cancelled = submit("cancel")
            api("POST", f"{JOB}/{cancelled}/cancel", status=204)
            api("POST", f"{JOB}/{cancelled}/cancel", status=204)
            notice("cancel", cancelled, "cancelled")
            checks["cancel event"] = event(cancelled, "cancelled")
            release["cancel"].set()
            require(not (workspace / "renders/cancel.png").exists(), "cancelled output was written")
            api("PATCH", f"/api/session/{SESSION}", {"permissions": [{"action": TOOL, "resource": "*", "effect": "deny"}]}, 204)
            require(start("deny")["status"] == "error" and len(received) == 2, "denied image reached the provider")
            api("PATCH", f"/api/session/{SESSION}", {"permissions": []}, 204)
            restarted = submit("restart")
            os.kill(pid, signal.SIGKILL)
        release["restart"].set()
        with server(daemon, state, workspace, env) as (port, _, _):
            notice("restart", restarted, "cancelled")
            require(len(received) == len(notices()) == 3 and not (workspace / "renders/restart.png").exists(),
                    "restart repeated an image submission or notice")
        checks["provider requests"] = received
        checks["files and one receipt each"] = True
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 session image jobs", __doc__)
