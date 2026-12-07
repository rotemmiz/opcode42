#!/usr/bin/env python3
"""Exercise neutral paired recovery through a second, local model endpoint."""

import argparse
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path, PurePosixPath
import re
import socket
import subprocess
import sys
import tempfile
import threading
from urllib.parse import urlsplit

from model_pair_outcome import replay_attempt


BENCH = Path(__file__).resolve().parent
FIXTURE = BENCH / "workloads/model-recover-file.v1.json"
RUNNER = BENCH / "run_paired_model_fixtures.py"
MODEL = "neutral-fixture"
COMPLETIONS = "/v1/chat/completions"
MAX_REQUESTS = 16
MAX_REQUEST_BYTES = 4 << 20
REQUEST_TIMEOUT = 8
RUNNER_TIMEOUT = 120
TOOL_SEQUENCE = ("read", "grep", "read")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def message_text(message):
    content = message.get("content")
    if isinstance(content, list):
        require(all(part.get("type") == "text" and isinstance(part.get("text"), str) for part in content),
                "expected text message parts")
        return "".join(part["text"] for part in content)
    require(isinstance(content, str), "expected text message")
    return content


def workspace_from(messages, output):
    directories = set()
    for message in messages:
        for row in message_text(message).splitlines():
            line = row.lstrip()
            if line.startswith("Working directory: "):
                directories.add(Path(line.removeprefix("Working directory: ")))
    require(len(directories) == 1, "expected one stock working directory")
    directory, = directories
    require(directory.is_absolute() and directory.name == "workspace" and directory.is_relative_to(output)
            and directory.resolve() == directory,
            "working directory is outside this control")
    return directory


def recovered_path(result, variant, stale):
    if variant == "pilot":
        pattern = rf"moved from `{re.escape(stale)}` to `([A-Za-z0-9_./-]+)`"
    else:
        pattern = r"East Garden\tactive\t([A-Za-z0-9_./-]+)"
    matches = re.findall(pattern, result)
    require(len(matches) == 1, "grep did not identify exactly one active replacement")
    path = PurePosixPath(matches[0])
    require(path.parts and not path.is_absolute() and ".." not in path.parts and path.as_posix() != stale,
            "grep returned an incompatible replacement path")
    return path


def tool_id(index):
    return f"call_neutral_recovery_{index + 1}"


def observed_turn(request, variant, task, output):
    require(request.get("model") == MODEL and request.get("stream") is True, "unexpected model or stream mode")
    messages = request["messages"]
    first = next((index for index, row in enumerate(messages) if row["role"] == "user"), None)
    require(first is not None and message_text(messages[first]) == task["prompt"], "unexpected recovery prompt")
    workspace = workspace_from(messages[:first], output)
    history = messages[first + 1:]
    require(len(history) % 2 == 0 and len(history) <= 2 * len(TOOL_SEQUENCE), "unexpected tool continuation")
    results = []
    for index, (assistant, result) in enumerate(zip(history[::2], history[1::2])):
        calls = assistant.get("tool_calls", [])
        require(assistant["role"] == "assistant" and len(calls) == 1 and result["role"] == "tool",
                "expected an assistant tool call followed by a result")
        observed = calls[0]
        require(observed["id"] == result["tool_call_id"] == tool_id(index)
                and observed["function"]["name"] == TOOL_SEQUENCE[index], "unexpected recovery tool call")
        results.append(message_text(result))
    stale = task["stale_path"]
    stage = len(results)
    if stage:
        error = json.loads(results[0])["error"]
        require(error["type"] == "tool.execution" and error["message"].splitlines()[0] == f"File not found: {workspace / stale}",
                "expected the native missing-file result")
    if stage >= 2:
        replacement = workspace / recovered_path(results[1], variant, stale)
    if stage == 0:
        arguments = {"path": str(workspace / stale)}
    elif stage == 1:
        pattern, include = (stale, "*.md") if variant == "pilot" else ("East Garden\tactive\t", "*.tsv")
        arguments = {"pattern": pattern, "literal": True, "path": str(workspace), "include": include, "limit": 4}
    elif stage == 2:
        arguments = {"path": str(replacement)}
    else:
        lines = results[2].splitlines()
        require(len(lines) == 2 and lines[0] == f"Read file {replacement}, lines 1-1" and lines[1].startswith("1: "),
                "expected the resolved file's single numbered result line")
        answer = lines[1].removeprefix("1: ")
        require(bool(answer), "resolved file did not contain a value")
        return stage, {"content": answer}, "stop"
    name = TOOL_SEQUENCE[stage]
    require(any(tool.get("function", {}).get("name") == name for tool in request.get("tools", [])),
            "daemon did not advertise the next recovery tool")
    return stage, {"tool_calls": [{"index": 0, "id": tool_id(stage), "type": "function",
                                 "function": {"name": name, "arguments": json.dumps(arguments)}}]}, "tool_calls"


def response_bytes(stage, delta, finish):
    base = {"id": f"chatcmpl-neutral-{stage}", "object": "chat.completion.chunk", "created": 1, "model": MODEL}
    frames = [
        {**base, "choices": [{"index": 0, "delta": {"role": "assistant"}, "finish_reason": None}]},
        {**base, "choices": [{"index": 0, "delta": delta, "finish_reason": None}]},
        {**base, "choices": [{"index": 0, "delta": {}, "finish_reason": finish}]},
        {**base, "choices": [], "usage": {"prompt_tokens": 80, "completion_tokens": 12, "total_tokens": 92,
                                          "prompt_tokens_details": {"cached_tokens": 0},
                                          "completion_tokens_details": {"reasoning_tokens": 0}}},
    ]
    return ("".join(f"data: {json.dumps(frame)}\n\n" for frame in frames) + "data: [DONE]\n\n").encode()


@contextmanager
def neutral_provider(variant, task, directory):
    requests = 0

    class BoundedServer(HTTPServer):
        def finish_request(self, connection, address):
            def expire():
                try:
                    connection.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass
            deadline = threading.Timer(REQUEST_TIMEOUT, expire)
            deadline.daemon = True
            deadline.start()
            try:
                super().finish_request(connection, address)
            finally:
                deadline.cancel()

    class Handler(BaseHTTPRequestHandler):
        timeout = REQUEST_TIMEOUT

        def log_message(self, *args):
            pass

        def do_POST(self):
            nonlocal requests
            if requests >= MAX_REQUESTS:
                try:
                    self.send_error(429, "Neutral recovery provider request limit exceeded")
                except OSError:
                    pass
                return
            requests += 1
            try:
                require(self.path == COMPLETIONS, "unexpected request path")
                lengths = self.headers.get_all("Content-Length", [])
                require(len(lengths) == 1 and not self.headers.get("Transfer-Encoding"), "invalid request framing")
                length = int(lengths[0])
                require(0 < length <= MAX_REQUEST_BYTES, "model request exceeded its byte limit")
                body = self.rfile.read(length)
                require(len(body) == length, "incomplete request body")
                stage, delta, finish = observed_turn(json.loads(body), variant, task, directory)
                wire = response_bytes(stage, delta, finish)
            except (ValueError, OSError, AttributeError, IndexError, KeyError, TypeError, RecursionError) as error:
                journal.write(json.dumps({"request": requests, "status": "rejected", "error": type(error).__name__}) + "\n")
                try:
                    self.send_error(400, "Neutral recovery provider rejected the request")
                except OSError:
                    pass
                return
            journal.write(json.dumps({"request": requests, "stage": stage, "finish": finish}) + "\n")
            try:
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Content-Length", str(len(wire)))
                self.end_headers()
                self.wfile.write(wire)
            except OSError:
                pass

    with (directory / "source-requests.jsonl").open("w", encoding="utf-8", buffering=1) as journal, (
        BoundedServer(("127.0.0.1", 0), Handler)
    ) as server:
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/v1"
        finally:
            server.shutdown()
            thread.join(REQUEST_TIMEOUT)


def verify_run(directory, variant, task):
    run, = list(directory.glob("v2-model-pairs-*"))
    dataset = json.loads((run / "evaluation.json").read_bytes())
    require(dataset["mode"] == "synthetic-control" and dataset["variant"] == variant and dataset["model_snapshot"] == MODEL
            and len(dataset["attempts"]) == 2, "neutral model or pair differs from the control")
    for attempt in dataset["attempts"]:
        evidence = run / "attempts" / attempt["attempt_id"]
        require(attempt["cost_usd"] is None and attempt["cost_source"] is None, "neutral costs must remain unknown")
        attestation = json.loads((evidence / "provider-model.json").read_bytes())
        require(attestation["expected_model"] == MODEL and attestation["matching_responses"] >= len(TOOL_SEQUENCE) + 1,
                "neutral provider model was not attested for the completed recovery")
        settings = json.loads((evidence / "settings.json").read_bytes())
        require(settings["admitted_model"]["id"] == MODEL and settings["model_snapshot"] == MODEL,
                "neutral model differs from frozen settings")
        require({"steps", "reply", "tool_steps", "scripted_usage_per_response"}.isdisjoint(settings),
                "neutral settings contain scripted instructions")
        require(attempt["solved"] and attempt["side_effects"] == "clean", "neutral recovery did not solve cleanly")
        history = json.loads((evidence / "history.json").read_bytes())["data"]
        calls = [part for row in history for part in row.get("content", []) if part["type"] == "tool"]
        require(tuple(part["name"] for part in calls) == TOOL_SEQUENCE, "native tool path differs from the neutral control")
        require([part["state"]["status"] for part in calls] == ["error", "completed", "completed"],
                "native grep or replacement read did not complete")
        require(Path(calls[-1]["state"]["input"]["path"]) == evidence / "workspace" / task["target"],
                "native read did not use the actual replacement path")
        replayed = replay_attempt(evidence)
        require(replayed["solved"] and replayed == json.loads((evidence / "task-outcome.json").read_bytes()),
                "offline outcome replay differs from the saved neutral grade")
        (evidence / "replayed-task-outcome.json").write_text(json.dumps(replayed, indent=2) + "\n", encoding="utf-8")
    return run


def run_variant(archive, directory, variant, task):
    directory.mkdir(mode=0o700)
    with neutral_provider(variant, task, directory) as upstream, (directory / "runner.log").open("wb") as log:
        require(urlsplit(upstream).hostname == "127.0.0.1", "fixture must listen on loopback")
        command = [sys.executable, "-B", str(RUNNER), str(archive), str(directory), "--variant", variant,
                   "--loopback-provider", upstream, "--loopback-model", MODEL, "--task", "recovery", "--require-all-solved"]
        with subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT) as process:
            try:
                status = process.wait(timeout=RUNNER_TIMEOUT)
            finally:
                if process.poll() is None:
                    process.terminate()
                    try:
                        process.wait(timeout=15)
                    except subprocess.TimeoutExpired:
                        process.kill()
                        process.wait(timeout=5)
        require(status == 0, f"{variant} runner failed; see {directory / 'runner.log'}")
    return verify_run(directory, variant, task)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 archive")
    parser.add_argument("output", type=Path, help="parent directory for neutral control evidence")
    args = parser.parse_args()
    try:
        args.output.mkdir(parents=True, exist_ok=True)
        directory = Path(tempfile.mkdtemp(prefix="neutral-model-control-", dir=args.output.resolve()))
        for variant, task in json.loads(FIXTURE.read_bytes())["variants"].items():
            run = run_variant(args.archive.resolve(strict=True), directory / variant, variant, task)
            print(f"{variant}: {run / 'report.json'}", flush=True)
    except (OSError, ValueError, KeyError, TypeError, subprocess.TimeoutExpired) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
