#!/usr/bin/env python3
"""Compare durable V2 video jobs with OpenCode 2.4.5 and loopback providers."""

import base64
from contextlib import contextmanager
import hashlib
import json
from pathlib import Path
import re
import sqlite3
import sys
from threading import Event
import time
from urllib.parse import urlencode, urlsplit

sys.dont_write_bytecode = True

from capture import normalize, probe
from capture_v2_persistent_restart import require, until
from released_process_fixture import isolated_environment
from v2_blob_fixture import BLOB, MP4, binary_request
from v2_bootstrap_fixture import FixtureHTTPHandler, PASSWORD, loopback_http, pair_checks, prepare, server
from v2_generate_image_fixture import FILE


VIDEO = "/api/experimental/generate/video"
NATIVE = "@opencode/ai/providers/"
PROVIDERS = {
    "router-video": ("openrouter", "id", "/videos", "pending", "completed"),
    "xai-video": ("xai", "request_id", "/videos/generations", "pending", "done"),
    "minimax-video": ("minimax", "task_id", "/v2/video_generation", "queued", "succeeded"),
    "google-video": ("google", "id", "/interactions", "in_progress", "completed"),
    "ark-video": ("volcengine", "id", "/contents/generations/tasks", "queued", "succeeded"),
    "byteplus-video": ("byteplus", "id", "/contents/generations/tasks", "queued", "succeeded"),
}
MEDIA = [MP4, MP4 + b"second"]


@contextmanager
def provider():
    jobs, submissions = {}, []
    ready = Event()

    class Handler(FixtureHTTPHandler):
        def auth(self):
            return {key.lower(): value for key, value in self.headers.items()
                    if key.lower() in ("authorization", "x-goog-api-key", "x-video-variant")}

        def do_POST(self):
            path = urlsplit(self.path).path
            alias, rest = path.lstrip("/").split("/", 1)
            if alias == "google-video" and rest.startswith("interactions/") and rest.endswith("/cancel"):
                token = rest.split("/")[1]
                jobs[token]["cancel"] = {"path": self.path, "headers": self.auth()}
                return self.reply(200, {"id": token, "status": "cancelled"})
            payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            submissions.append({"path": self.path, "body": payload, "headers": self.auth()})
            package, key, expected, running, _ = PROVIDERS[alias]
            if "/" + rest != expected:
                return self.reply(404, {"error": {"message": "wrong submission path"}})
            prompt = payload.get("prompt")
            if prompt is None:
                parts = payload.get("content", payload.get("input", []))
                prompt = next(part["text"] for part in parts if part["type"] == "text")
            if prompt == "rate limit":
                return self.reply(429, {"error": {"message": "No submission accepted", "type": "rate_limit_error"}})
            token = f"fixture-{len(submissions)}"
            jobs[token] = {"alias": alias, "prompt": prompt, "reads": [], "assets": []}
            return self.reply(200, {key: token, "status": running})

        def do_GET(self):
            segments = urlsplit(self.path).path.strip("/").split("/")
            if segments[-3] == "assets":
                job = jobs[segments[-2]]
                index = int(segments[-1])
                job["assets"].append({"index": index, "headers": self.auth()})
                data = b"" if job["prompt"] == "empty second output" and index == 1 else MEDIA[index]
                return self.reply(200, data, "application/octet-stream")
            token = segments[-1]
            job = jobs[token]
            alias = job["alias"]
            package, _, _, running, completed = PROVIDERS[alias]
            job["reads"].append(self.path)
            if not ready.is_set():
                return self.reply(200, {"id": token, "status": running})
            prompt = job["prompt"]
            if prompt == "resume after a failed read" and not job.get("retry"):
                job["retry"] = True
                return self.reply(503, {"error": {"message": "temporary status outage"}})
            status = prompt if prompt in ("failed", "expired", "cancelled") else completed
            reply = {"id": token, "status": status}
            asset = f"{base}/{alias}/assets/{token}/"
            if package == "openrouter":
                reply["unsigned_urls"] = [asset + "0", asset + "1"]
            elif package == "xai":
                reply["video"] = {"url": asset + "0", "duration": 5}
            elif package == "minimax":
                reply = {"task": {**reply, "content": {"url": asset + "0"}}}
            elif package == "google":
                reply["steps"] = [{"type": "model_output", "content": [
                    {"type": "video", "data": base64.b64encode(MP4).decode(), "mime_type": "video/mp4"}
                ]}]
            else:
                reply["content"] = {"video_url": asset + "0"}
            return self.reply(200, reply)

    with loopback_http(Handler) as base:
        yield base, jobs, submissions, ready


def config(base):
    providers = {}
    for alias, (package, *_) in PROVIDERS.items():
        providers[alias] = {
            "package": NATIVE + package + "/videos",
            "settings": {"baseURL": f"{base}/{alias}", "apiKey": "fixture-key"},
            "models": {"video": {"type": "video", "modelID": "fixture-video",
                                 "variants": [{"id": "vivid", "headers": {"x-video-variant": "vivid"}}]}},
        }
    providers["xai-video"]["models"]["unsupported"] = {"type": "video", "package": NATIVE + "anthropic"}
    providers["missing-key"] = {
        "package": NATIVE + "xai/videos",
        "settings": {"baseURL": base + "/xai-video"},
        "models": {"video": {"type": "video", "modelID": "fixture-video"}},
    }
    providers["xai"] = {"settings": {"baseURL": base + "/xai-video", "apiKey": "fixture-key"}}
    providers["openai"] = {"settings": {"baseURL": base + "/xai-video", "apiKey": "fixture-key"}}
    return {"providers": providers, "enabled_providers": list(providers)}


def age_record(daemon, env, job_id, field, hours):
    now = time.time_ns() // 1_000_000
    stamp = now - hours * 3_600_000
    data = Path(env["XDG_DATA_HOME"])
    if daemon.source == "pinned-release":
        database, table = data / "opencode/opencode.db", "kv"
        query = "UPDATE kv SET value = json_set(value, ?, ?) WHERE key = ?"
        values = ("$." + field, stamp, "video:" + job_id)
    else:
        database, table = data / "opcode42/opcode42.db", "video_v2"
        query = "UPDATE video_v2 SET " + field + " = ? WHERE id = ?"
        values = (stamp, job_id)
    with sqlite3.connect(database) as conn:
        require(conn.execute(query, values).rowcount == 1, f"missing {table} record to age: {job_id}")


def exercise(daemon, state):
    checks, names, submitted = {}, {}, {}
    env = isolated_environment(state)
    workspace, *_ = prepare(state, env)
    root = Path(env["XDG_CONFIG_HOME"]) / "opencode"
    root.mkdir(parents=True)
    with provider() as (base, jobs, requests, ready):
        env.update({"OPENCODE_CONFIG_DIR": str(root), "OPENCODE_DISABLE_FREE_MODELS": "true",
                    "HTTP_PROXY": base, "HTTPS_PROXY": base, "NO_PROXY": "127.0.0.1,localhost"})
        (root / "opencode.json").write_text(json.dumps(config(base)))
        (workspace / "opencode.json").write_text(json.dumps(
            {"providers": {"router-video": {"settings": {"baseURL": base + "/wrong"}}}}))
        scope = "?" + urlencode({"location[directory]": str(workspace)})

        def response(method, path, payload=None, auth=True):
            return probe(port, method, path, "opencode" if auth else None, payload, password=PASSWORD)

        def create(label, alias, prompt=None, status=200, *, model="video", variant=None, auth=True, count=None, **params):
            before = len(requests)
            ref = {"providerID": alias, "id": model}
            if variant:
                ref["variant"] = variant
            observed = response("POST", VIDEO + scope, {"model": ref, "prompt": prompt or label, **params}, auth)
            require(observed["status"] == status, f"{daemon.source} {label}: expected {status}, got {observed!r}")
            count = (1 if status == 200 else 0) if count is None else count
            require(len(requests) - before == count, f"{label}: unexpected number of submissions {requests[before:]!r}")
            if status == 200:
                item = observed["body"]["data"]
                identifier = item["id"]
                require(re.fullmatch(r"video_[0-9a-f]{12}[0-9A-Za-z]{14}", identifier)
                        and identifier not in names and item["status"] == "running", f"{label}: invalid receipt {item!r}")
                names[identifier] = "<" + label + ">"
                submitted[label] = (identifier, f"fixture-{len(requests)}")
            checks[label + " submit"] = {"api": normalize(observed, names), "provider": requests[before:]}

        def read(label, expected=200):
            observed = response("GET", VIDEO + "/" + submitted[label][0])
            require(observed["status"] == expected, f"{label}: invalid job reply {observed!r}")
            return observed

        with server(daemon, state, workspace, env) as (port, _, _):
            def configured_model():
                query = urlencode({"types": "video", "location[directory]": str(root)})
                catalog = response("GET", "/api/model?" + query)
                require(catalog["status"] == 200, f"cannot read video catalog: {catalog!r}")
                return next((item for item in catalog["body"]["data"]
                             if item["providerID"] == "xai-video" and item["id"] == "video"), None)

            discovered = until(configured_model, daemon.source + " configured video model", timeout=15)
            checks["video discovery"] = {key: discovered[key] for key in ("providerID", "id", "type", "package")}
            create("authentication", "xai-video", status=401, auth=False)
            create("missing model", "xai-video", status=404, model="missing")
            create("wrong capability", "openai", status=422, model="gpt-image-2.6-flare")
            create("unsupported package", "xai-video", status=422, model="unsupported")
            create("missing variant", "xai-video", status=400, variant="missing")
            create("missing credential", "missing-key", status=502)
            create("no retry on rate limit", "xai-video", prompt="rate limit", status=502, count=1)
            create("invalid inline frame", "xai-video", status=400, start={**FILE, "data": "$$"})
            create("end without start", "google-video", status=400, end=FILE)
            create("inline audio unsupported by Router", "router-video", status=400,
                   references=[{"mime": "audio/wav", "data": "V0FWRQ=="}])
            for suffix, expected in (("bad", 400), ("video_" + "0" * 26, 404)):
                observed = response("GET", VIDEO + "/" + suffix)
                require(observed["status"] == expected, f"bad video lookup {observed!r}")
                checks["lookup " + str(expected)] = observed
            for alias in PROVIDERS:
                create(alias, alias, variant="vivid", start=FILE, end=FILE, references=[FILE],
                       aspect="auto", duration=5, resolution="4k", sound=False)
            create("bundled video", "xai", model="grok-imagine-video", prompt="resume after a failed read")
            create("failed", "xai-video")
            create("cancelled", "google-video")
            create("expired", "ark-video")
            create("deadline", "xai-video")
            create("empty second output", "router-video")
            for label in submitted:
                checks[label + " pending"] = normalize(read(label), names)
                require(checks[label + " pending"]["body"]["data"]["status"] == "running", "job bypassed pending state")

        age_record(daemon, env, submitted["deadline"][0], "created", 3)
        pending_submissions = len(requests)
        with server(daemon, state, workspace, env) as (port, _, _):
            require(read("bundled video")["body"]["data"]["status"] == "running", "pending job was lost on restart")
            ready.set()
            outputs = {}
            for label, (_, token) in submitted.items():
                def terminal():
                    result = read(label)
                    return result if result["body"]["data"]["status"] != "running" else None

                observed = until(terminal, label + " to settle", timeout=25)
                item = observed["body"]["data"]
                if label in ("failed", "cancelled", "expired", "deadline", "empty second output"):
                    require(item["status"] == "error", f"{label}: wrong terminal outcome {item!r}")
                    checks[label + " outcome"] = normalize(observed, names)
                    continue

                require(item["status"] == "completed", f"{label}: output {item!r}")
                wanted = MEDIA if label == "router-video" else MEDIA[:1]
                require(len(item["blobs"]) == len(wanted), f"{label}: wrong number of blobs")
                outputs[label] = [blob["id"] for blob in item["blobs"]]
                for index, (blob, data) in enumerate(zip(item["blobs"], wanted)):
                    names[blob["id"]] = f"<{label} output {index}>"
                    require(blob["type"] == "video" and blob["mime"] == "video/mp4", f"{label} unexpected media {blob!r}")
                    content = binary_request(port, "GET", f"{BLOB}/{blob['id']}/content", headers={"Range": "bytes=0-5"})
                    require(content["status"] == 206 and content["sha256"] == hashlib.sha256(data[:6]).hexdigest(),
                            f"{label}: bad range {content!r}")
                    full = binary_request(port, "GET", f"{BLOB}/{blob['id']}/content")
                    require(full["sha256"] == hashlib.sha256(data).hexdigest(), f"{label}: changed bytes")
                    checks[f"{label} content {index}"] = normalize(full, names)
                checks[label + " outcome"] = normalize(observed, names)
                checks[label + " asset requests"] = jobs[token]["assets"]
                checks[label + " provider job route"] = sorted(set(jobs[token]["reads"]))
            require(len(requests) == pending_submissions, "restart repeated a paid submission")
            require(jobs[submitted["bundled video"][1]]["retry"], "status retry not exercised")
            checks["one paid submission per receipt"] = pending_submissions
            checks["empty result retried without submitting"] = jobs[submitted["empty second output"][1]]["assets"]
            rows = response("GET", BLOB)["body"]["data"]
            require({row["id"] for row in rows} == {blob for ids in outputs.values() for blob in ids},
                    "a failed job leaked a partially downloaded blob")
            age_record(daemon, env, submitted["bundled video"][0], "finished", 25)
            checks["expired job record"] = normalize(read("bundled video", 404), names)
            retained = response("GET", BLOB + "/" + outputs["bundled video"][0])
            require(retained["status"] == 200, "expiring a job also deleted its blob")
            checks["expired job keeps its blob"] = normalize(retained, names)
            for index, identifier in enumerate(outputs["router-video"]):
                deleted = response("DELETE", f"{BLOB}/{identifier}")
                require(deleted["status"] == 204, f"cannot delete generated blob {deleted!r}")
                observed = read("router-video", 200 if index == 0 else 404)
                checks[f"delete output {index}"] = normalize(observed, names)
            sessions = response("GET", "/api/session")
            require(sessions["status"] == 200 and sessions["body"]["data"] == [], "stateless video created a session")
            checks["no stored session"] = []
    return {**daemon.evidence(), "checks": checks}


if __name__ == "__main__":
    pair_checks(exercise, "V2 video", __doc__)
