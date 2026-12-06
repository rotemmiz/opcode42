#!/usr/bin/env python3
"""Probe a stopped global SSE reader on pinned OpenCode 2.4.5 on macOS."""

import argparse
from array import array
from contextlib import ExitStack, closing
import base64
import fcntl
import http.client
import json
from pathlib import Path
import platform
import socket
import sys
import tempfile
import termios
import threading
import time

REPO = Path(__file__).resolve().parents[1]
sys.dont_write_bytecode = True
sys.path.insert(0, str(REPO / "android" / "e2e"))
from v2_fixture import ORACLE, PASSWORD, ROOT, install_binary, server, sha256

AUTH = "Basic " + base64.b64encode(f"opencode:{PASSWORD}".encode()).decode()
CONTROL_WRITES = 512
OVERFLOW_WRITES = 6400
TITLE_BYTES = 2048
REQUESTED_RCVBUF = 4096
WRITER_DEADLINE_SECONDS = 90
DRAIN_DEADLINE_SECONDS = 15


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def request(conn, method, path, body=None, accepted=200):
    headers = {"Authorization": AUTH, "Accept": "application/json"}
    if body is not None:
        headers["Content-Type"] = "application/json"
    conn.request(method, path, json.dumps(body) if body is not None else None, headers)
    response = conn.getresponse()
    raw = response.read()
    require(response.status == accepted, f"{method} {path}: HTTP {response.status}, expected {accepted}")
    return json.loads(raw) if raw else None


class Stream:
    def __init__(self, port, stopped=False):
        self.socket = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.conn = http.client.HTTPConnection("127.0.0.1", port)
        self.response = None
        try:
            self.socket.settimeout(4 if stopped else 25)
            if stopped:
                self.socket.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, REQUESTED_RCVBUF)
            self.socket.connect(("127.0.0.1", port))
            self.conn.sock = self.socket
            self.conn.request("GET", "/api/event", headers={"Authorization": AUTH, "Accept": "text/event-stream"})
            self.response = self.conn.getresponse()
            require(self.response.status == 200 and self.response.headers.get_content_type() == "text/event-stream",
                    f"global SSE handshake returned HTTP {self.response.status}")
            hello, _ = self.event()
            require(hello is not None and hello.get("type") == "server.connected", "missing V2 SSE connected event")
            self.identity = hello["data"]["stream"]
        except BaseException:
            self.close()
            raise

    def event(self, deadline=None):
        data, size = [], 0
        while True:
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("SSE read deadline")
                self.socket.settimeout(min(4, remaining))
            line = self.response.readline(65536)
            if not line:
                return None, size
            size += len(line)
            require(size <= 1 << 20, "SSE frame exceeds probe bound")
            if line in (b"\n", b"\r\n"):
                if data:
                    return json.loads(b"\n".join(data)), size
                size = 0
            elif line.startswith(b"data:"):
                data.append(line[5:].removeprefix(b" ").rstrip(b"\r\n"))

    def shutdown(self):
        try:
            self.socket.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass

    def close(self):
        self.shutdown()
        if self.response is not None:
            self.response.close()
        self.conn.close()
        self.socket.close()

    def kernel_unread_bytes(self):
        unread = array("i", [0])
        fcntl.ioctl(self.socket, termios.FIONREAD, unread, True)
        return unread[0]


def expected_title(case, index, count):
    if index >= count:
        return f"{case}:{'marker' if index == count else 'recovered'}"
    prefix = f"{case}:{index:05d}:"
    return prefix + "x" * (TITLE_BYTES - len(prefix))


def for_session(event, session):
    return event.get("type") == "session.renamed" and event.get("data", {}).get("sessionID") == session


def verify_event(event, session, case, index, count):
    require(for_session(event, session) and event["data"]["title"] == expected_title(case, index, count)
            and bool(event.get("id")), f"{case}: missing or out-of-order event at position {index}")


class Witness:
    def __init__(self, stream, session, case, count):
        self.stream, self.session, self.case, self.count = stream, session, case, count
        self.events, self.sse_bytes = 0, 0
        self.last_id, self.error = None, None
        self.condition = threading.Condition()
        self.thread = threading.Thread(target=self.read, daemon=True)
        self.thread.start()

    def read(self):
        try:
            while True:
                event, size = self.stream.event()
                require(event is not None, "continuous witness reached EOF")
                if not for_session(event, self.session):
                    continue
                with self.condition:
                    verify_event(event, self.session, self.case, self.events, self.count)
                    self.events += 1
                    self.sse_bytes += size
                    self.last_id = event["id"]
                    self.condition.notify_all()
        except (OSError, http.client.HTTPException, RuntimeError, ValueError) as error:
            with self.condition:
                self.error = error
                self.condition.notify_all()

    def wait_count(self, total):
        with self.condition:
            self.condition.wait_for(lambda: self.events >= total or self.error, timeout=8)
            require(self.events == total and self.error is None,
                    f"continuous witness saw {self.events}/{total} events: {self.error}")

    def close(self):
        # Unblock the read before closing the HTTPResponse from another thread.
        self.stream.shutdown()
        self.thread.join(timeout=2)
        require(not self.thread.is_alive(), "continuous witness did not shut down")
        self.stream.close()


def drain_stopped(stream, outcome, session, case, count):
    seen, sse_bytes = 0, 0
    end = "marker_delivered"
    deadline = time.monotonic() + DRAIN_DEADLINE_SECONDS
    try:
        while seen <= count:
            event, size = stream.event(deadline)
            sse_bytes += size
            if event is None:
                end = "eof"
                break
            if for_session(event, session):
                verify_event(event, session, case, seen, count)
                seen += 1
    except http.client.IncompleteRead:
        end = "incomplete_http_body"
    except ConnectionResetError:
        end = "tcp_reset"
    except TimeoutError:
        end = "read_timeout"
    outcome.update({"stopped_prefix_events": seen, "stopped_sse_bytes": sse_bytes, "stopped_end": end,
                    "undelivered_events": count + 1 - seen})
    if case == "control":
        require(end == "marker_delivered" and seen == count + 1, "short pause did not drain on the same socket")
    else:
        require(end in {"eof", "incomplete_http_body", "tcp_reset"} and 0 < seen < count,
                "stock reader did not demonstrate a strict prefix followed by stream termination")


def exercise(port, directory, count, case, outcome):
    session = f"ses_sse_overflow_{case}"
    route = f"/api/session/{session}"
    with ExitStack() as stack:
        conn = stack.enter_context(closing(http.client.HTTPConnection("127.0.0.1", port, timeout=6)))
        session_body = {"id": session, "title": case, "location": {"directory": str(directory)}}
        created = request(conn, "POST", "/api/session", session_body)
        require(created["data"]["id"] == session, "fixture session identity differed")
        stack.callback(request, conn, "DELETE", route, None, 204)
        witness = Witness(Stream(port), session, case, count)
        stack.callback(witness.close)
        stopped = stack.enter_context(closing(Stream(port, stopped=True)))
        kernel = []
        outcome.update({"planned_updates": count + 1, "numbered_title_bytes": TITLE_BYTES,
                        "witness_stream": witness.stream.identity, "stopped_stream": stopped.identity,
                        "socket_rcvbuf_bytes": stopped.socket.getsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF),
                        "kernel_rcv_observations": kernel})
        began = time.monotonic()
        successes = 0
        try:
            for index in range(count + 1):
                require(time.monotonic() - began <= WRITER_DEADLINE_SECONDS, "bounded writer deadline")
                request(conn, "PATCH", route, {"title": expected_title(case, index, count)}, 204)
                successes += 1
                if successes % 512 == 0 or index == count:
                    observation = {"after_writes": successes, "elapsed_ms": (time.monotonic() - began) * 1000}
                    try:
                        observation["unread_socket_bytes"] = stopped.kernel_unread_bytes()
                    except OSError as error:
                        observation["socket_errno"] = error.errno
                    kernel.append(observation)
        finally:
            outcome["producer_http_204"] = successes
        witness.wait_count(count + 1)
        outcome.update({"witness_events": witness.events, "witness_sse_bytes": witness.sse_bytes,
                        "paused_ms": (time.monotonic() - began) * 1000})
        drain_stopped(stopped, outcome, session, case, count)
        latest = request(conn, "GET", route)["data"]["title"]
        require(latest == expected_title(case, count, count), "REST did not retain the latest title")
        outcome["rest_latest_matches"] = True
        if case == "overflow":
            recover(port, conn, route, session, count, stopped, witness, outcome)


def recover(port, conn, route, session, count, stopped, witness, outcome):
    with closing(Stream(port)) as fresh:
        require(fresh.identity != stopped.identity, "reconnected SSE did not supply a fresh stream ID")
        title = expected_title("overflow", count + 1, count)
        request(conn, "PATCH", route, {"title": title}, 204)
        deadline = time.monotonic() + 8
        while True:
            event, _ = fresh.event(deadline)
            require(event is not None, "fresh SSE stream ended during recovery")
            if for_session(event, session):
                break
        verify_event(event, session, "overflow", count + 1, count)
        witness.wait_count(count + 2)
        require(witness.last_id == event["id"], "fresh reader and continuous witness disagree on the live event ID")
        require(request(conn, "GET", route)["data"]["title"] == title, "recovery event disagrees with REST")
        outcome.update({"fresh_stream": fresh.identity, "recovery_event_id": event["id"],
                        "witness_events_after_recovery": witness.events, "fresh_stream_matches_rest": True})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="local pinned OpenCode 2.4.5 release archive")
    parser.add_argument("output", type=Path, help="new directory for probe evidence")
    args = parser.parse_args()
    if platform.system() != "Darwin" or platform.machine() != "arm64":
        parser.error("this socket-buffer pilot is calibrated only for macOS ARM64")
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=False)
    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    metadata = oracle["archives"]["darwin-arm64"]
    report = {"oracle": ORACLE, "release_commit": oracle["commit"], "host": platform.platform(),
              "archive_sha256": metadata["sha256"], "requested_socket_rcvbuf_bytes": REQUESTED_RCVBUF,
              "source_queue_capacity": 4096, "writers": 1, "readers": 2,
              "scope": "macOS ARM64 loopback; reader stopped immediately after the SSE handshake",
              "kernel_observation": "FIONREAD is unread bytes at the client socket, outside the application queue"}
    try:
        with tempfile.TemporaryDirectory(prefix="opcode42-stock-sse-overflow-") as tmp:
            state = Path(tmp).resolve()
            binary = install_binary(args.archive.resolve(strict=True), metadata, state)
            report["binary_sha256"] = sha256(binary)
            with server(binary, oracle["capture"], state / "daemon", output / "daemon.log",
                        "Stock SSE overflow fixture") as (port, directory, _):
                for case, count in (("control", CONTROL_WRITES), ("overflow", OVERFLOW_WRITES)):
                    outcome = report[case] = {}
                    exercise(port, directory, count, case, outcome)
                    print(f"{case}: {outcome['witness_events']} witness events, "
                          f"{outcome['stopped_prefix_events']} stopped-reader events ({outcome['stopped_end']})", flush=True)
        report["passed"] = True
    except (RuntimeError, OSError, ValueError, http.client.HTTPException) as error:
        report.update({"passed": False, "failure": str(error)})
        raise
    finally:
        (output / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    print(output / "report.json")


if __name__ == "__main__":
    main()
