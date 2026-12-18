#!/usr/bin/env python3
"""Pair model-launched video jobs, file delivery, and session notices."""

import base64
from contextlib import ExitStack
from dataclasses import replace
import json
from threading import Event
import time
from urllib.parse import urlencode

from capture import normalize, probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_blob_fixture import BLOB, binary_request
from v2_bootstrap_fixture import PASSWORD, pair_checks, prepare, server
from v2_event_bootstrap_fixture import Stream
from v2_generate_image_fixture import PNG
from v2_generate_video_fixture import MEDIA, VIDEO, config, provider as video_provider
from v2_instruction_fixture import provider as chat_provider

JOB = "/api/experimental/job"
SESSION = "ses_video_tool_fixture"
TOOL = "generate_video"


def exercise(daemon, state):
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    if daemon.source == "pinned-release":
        # The stock managed listener activates session job recovery at boot.
        service = state / "config/opencode/service.json"
        service.parent.mkdir(parents=True, exist_ok=True)
        service.write_text(json.dumps({"password": PASSWORD}))
        daemon = replace(daemon, settings={**daemon.settings, "arguments": [*daemon.settings["arguments"], "--service"]})
    (workspace / "frame.png").write_bytes(base64.b64decode(PNG))
    rename = {str(workspace.resolve()): "<workspace>", str(workspace): "<workspace>"}
    checks = {}
    scenarios = {
        "Submit a fixture video.": ("fixture video", "render/clip.mp4"),
        "Cancel a fixture video.": ("video to cancel", "render/cancelled.mp4"),
        "Deny a fixture video.": ("denied video", "render/denied.mp4"),
        "Restart a fixture video.": ("video across restart", "render/restarted.mp4"),
    }

    def script(text, request):
        if text not in scenarios:
            return {"role": "assistant", "content": "Fixture acknowledgement."}, "stop"
        names = {tool["function"]["name"] for tool in request.get("tools", [])}
        if not text.startswith("Deny"):
            require(TOOL in names, f"{daemon.source}: generate_video was unavailable in {sorted(names)}")
        prompt, target = scenarios[text]
        args = {"prompt": prompt, "path": target, "start": "frame.png", "duration": 5, "sound": False}
        if text.startswith("Cancel"):
            args["model"] = "google-video/video"
        return {"role": "assistant", "tool_calls": [
            {"index": 0, "id": "call_" + text.split()[0].lower(), "type": "function",
             "function": {"name": TOOL, "arguments": json.dumps(args)}},
        ]}, "tool_calls"

    def api(method, route, payload=None, status=200):
        result = probe(port, method, route, "opencode", payload, password=PASSWORD)
        require(result["status"] == status, f"{daemon.source} {method} {route}: {result!r}")
        return result.get("body", {}).get("data")

    def history():
        return api("GET", f"/api/session/{SESSION}/message?order=asc")

    def notices():
        return [row for row in history() if row.get("metadata", {}).get("source") == TOOL]

    def tool_result(call_id):
        return next((span["state"] for row in history() for span in row.get("content", [])
                     if isinstance(span, dict) and span.get("id") == call_id
                     and span.get("name") == TOOL and span.get("state", {}).get("status") in ("completed", "error")), None)

    def jobs(**scope):
        return api("GET", JOB + "?" + urlencode({"sessionID": SESSION, "kind": "video", **scope}))

    def event(job_id, status):
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            frame = stream.frame(deadline)
            if not frame:
                continue
            row = frame["data"]["info"]
            if row["id"] == job_id and row["status"] == status:
                return frame
        raise RuntimeError(f"{daemon.source}: missing {status} event for {job_id}")

    def job_view(row):
        require(row["kind"] == "video" and row["sessionID"] == SESSION and row["time"]["started"] > 0, f"bad job {row!r}")
        return normalize({**row, "time": sorted(row["time"])}, rename)

    def start(text, call_id, title):
        api("POST", f"/api/session/{SESSION}/prompt", {"text": text})
        result = until(lambda: tool_result(call_id), title + " tool result", timeout=15)
        require(result["status"] == "completed", f"{daemon.source}: {result!r}")
        job_id = result["metadata"]["jobID"]
        rename[job_id] = f"<{title}>"
        listed = until(lambda: next((row for row in jobs(status="running") if row["id"] == job_id), None),
                       title + " in jobs", timeout=12)
        checks[title + " result"] = normalize({key: result[key] for key in ("status", "content", "metadata")}, rename)
        checks[title + " listed"] = job_view(listed)
        frame = event(job_id, "running")
        checks[title + " started"] = {"job": job_view(frame["data"]["info"]), "location": "location" in frame}
        return job_id

    def notice(job_id, expected=None, timeout=24):
        row = until(lambda: next((row for row in notices() if row["metadata"]["jobID"] == job_id), None),
                    daemon.source + " session video notice", timeout=timeout)
        require(expected is None or row["metadata"]["state"] == expected, f"{daemon.source}: wrong completion {row!r}")
        return normalize({key: row[key] for key in ("description", "text", "metadata")}, rename)

    def assert_files(first, second):
        require((workspace / first).read_bytes() == MEDIA[0], "first file changed while saving")
        require((workspace / second).read_bytes() == MEDIA[1], "second file changed while saving")

    gates = (Event() for _ in range(4))
    with video_provider() as (base, remote_jobs, requests, ready), chat_provider(*gates, chat_override=script) as (chat, _, _):
        merged = config(base)
        merged["providers"] = {alias: merged["providers"][alias] for alias in ("router-video", "google-video")}
        merged["providers"]["fixture"] = chat["providers"]["fixture"]
        merged["enabled_providers"] = list(merged["providers"])
        merged["experimental"] = {"video_generate": {"model": "router-video/video"}}
        merged["permissions"] = [{"action": action, "resource": "*", "effect": "allow"}
                                 for action in (TOOL, "edit", "read")]
        merged["permissions"].append({"action": "execute", "resource": "*", "effect": "deny"})
        env.update(OPENCODE_CONFIG_CONTENT=json.dumps(merged), HTTP_PROXY=base, HTTPS_PROXY=base,
                   NO_PROXY="127.0.0.1,localhost", OPENCODE_DISABLE_FREE_MODELS="true")
        with server(daemon, state, workspace, env) as (port, _, _), ExitStack() as stack:
            stream = Stream(stack, port, "video jobs", query=urlencode({"types": "experimental.job.updated"}))
            catalog = "/api/model?" + urlencode({"types": "video", "location[directory]": str(workspace)})
            until(lambda: any(row["providerID"] == "router-video" for row in api("GET", catalog)), "video model discovery", timeout=15)
            api("POST", "/api/session", {"id": SESSION, "title": "Video jobs",
                                         "model": {"providerID": "fixture", "id": "scripted"}, "agent": "build",
                                         "location": {"directory": str(workspace)}})
            normal = start("Submit a fixture video.", "call_submit", "save video")
            cancelled = start("Cancel a fixture video.", "call_cancel", "cancel video")
            api("POST", f"{JOB}/{cancelled}/cancel", status=204)
            api("POST", f"{JOB}/{cancelled}/cancel", status=204)
            checks["cancel notice"] = notice(cancelled, "cancelled")
            cancel_event = event(cancelled, "cancelled")
            checks["cancel event"] = {"job": job_view(cancel_event["data"]["info"]), "location": "location" in cancel_event}
            checks["provider cancellation"] = until(lambda: remote_jobs["fixture-2"].get("cancel"), "native provider cancel")
            require(not (workspace / "render/cancelled.mp4").exists(), "cancelled output was written")
            api("PATCH", f"/api/session/{SESSION}", {"permissions": [{"action": TOOL, "resource": "*", "effect": "deny"}]}, 204)
            api("POST", f"/api/session/{SESSION}/prompt", {"text": "Deny a fixture video."})
            denied = until(lambda: tool_result("call_deny"), "permission-denied tool result", timeout=12)
            require(denied["status"] == "error" and len(requests) == 2, f"denied generation reached provider: {denied!r}")
            checks["denied request made no submission"] = True
            require([row["id"] for row in jobs()] == [normal], "cancelled job was retained")
            ready.set()
            checks["completion notice"] = notice(normal, "completed")
            completed_event = event(normal, "completed")
            checks["completion event"] = {"job": job_view(completed_event["data"]["info"]), "location": "location" in completed_event}
            assert_files("render/clip.mp4", "render/clip-1.mp4")
            recorded = api("GET", VIDEO + "/" + normal)["blobs"]
            for index, item in enumerate(recorded):
                rename[item["id"]] = f"<video blob {index}>"
            require([row["name"] for row in recorded] == ["clip.mp4", "clip-1.mp4"] and
                    all(row["sessionID"] == SESSION for row in recorded), f"wrong blob names or owner {recorded!r}")
            checks["attached blobs"] = normalize(recorded, rename)
            require(not jobs() and len(notices()) == 2, "completed job retained or duplicated its notice")

            ready.clear()
            api("PATCH", f"/api/session/{SESSION}", {"permissions": []}, 204)
            restarted = start("Restart a fixture video.", "call_restart", "restart video")

        with server(daemon, state, workspace, env) as (port, _, _):
            ready.set()
            recovered = notice(restarted, timeout=85)
            if daemon.source == "pinned-release" and recovered["metadata"]["state"] == "cancelled":
                # Managed stock 2.4.5 can recover the provider result while its
                # session restart sweep reports the job's project as missing.
                require("couldn't be saved after the server restarted" in recovered["text"] and
                        not (workspace / "render/restarted.mp4").exists(), f"unexpected restart notice: {recovered!r}")
            else:
                require(recovered["metadata"]["state"] == "completed", f"restart lost file delivery: {recovered!r}")
                assert_files("render/restarted.mp4", "render/restarted-1.mp4")

            def settled_video():
                item = api("GET", VIDEO + "/" + restarted)
                return item if item["status"] == "completed" else None

            settled = until(settled_video, "provider video after session restart", timeout=75)
            require([row["name"] for row in settled["blobs"]] == ["restarted.mp4", "restarted-1.mp4"] and
                    all(row["sessionID"] == SESSION for row in settled["blobs"]), "restart changed blob binding")
            require(not jobs() and len(notices()) == 3 and len(requests) == 3, "restart replayed a submission or notice")
            checks["provider requests"] = requests
            checks["files and one notice each"] = True

    return {**daemon.evidence(), "checks": checks, "wire_details": {"restart notice": recovered}}


if __name__ == "__main__":
    pair_checks(exercise, "V2 session video jobs", __doc__)
