"""Interrupt only the APK's event connection to a disposable OpenCode server."""

import base64
from contextlib import contextmanager
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import socket
from threading import Lock, Thread
import time
from urllib.parse import urlsplit


CONTROL = "/__fixture/events"
STREAM = "/api/event"
CONNECTION_HEADERS = {"connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade"}


@contextmanager
def event_proxy(upstream_port, password, evidence, tool_frames=None, drop_ack_for=None):
    authorization = "Basic " + base64.b64encode(f"opencode:{password}".encode()).decode()
    lock = Lock()
    streams = set()
    state = {"paused": False, "opened": 0, "closed": 0, "rejected": 0}

    def record(action):
        with evidence.open("a", encoding="utf-8") as log:
            log.write(json.dumps({"action": action, "monotonic": time.monotonic(), **state}) + "\n")

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def json_response(self, status, body):
            encoded = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(encoded)))
            self.end_headers()
            self.wfile.write(encoded)

        def control(self, path):
            if self.headers.get("Authorization") != authorization:
                self.json_response(401, {})
                return
            with lock:
                if (self.command, path) == ("POST", f"{CONTROL}/pause"):
                    state["paused"] = True
                    for downstream in streams:
                        try:
                            downstream.shutdown(socket.SHUT_RDWR)
                        except OSError:
                            continue
                        state["closed"] += 1
                    record("paused")
                elif (self.command, path) == ("POST", f"{CONTROL}/resume"):
                    state["paused"] = False
                    record("resumed")
                elif (self.command, path) != ("GET", CONTROL):
                    self.json_response(404, {})
                    return
                result = dict(state)
            self.json_response(200, result)

        def forward(self):
            path = urlsplit(self.path).path
            if path == CONTROL or path.startswith(CONTROL + "/"):
                self.control(path)
                return
            is_event_stream = self.command == "GET" and path == STREAM
            if is_event_stream:
                with lock:
                    if state["paused"]:
                        state["rejected"] += 1
                        record("rejected")
                        self.json_response(503, {})
                        return
                    streams.add(self.connection)
            connection = http.client.HTTPConnection("127.0.0.1", upstream_port, timeout=60)
            try:
                headers = {name: value for name, value in self.headers.items()
                           if name.lower() not in CONNECTION_HEADERS | {"host"}}
                length = int(self.headers.get("Content-Length", "0"))
                body = self.rfile.read(length) if length else None
                connection.request(self.command, self.path, body=body, headers=headers)
                response = connection.getresponse()
                if self.command == "POST" and path == drop_ack_for and response.status == 204:
                    with lock:
                        record("ack-dropped")
                    self.close_connection = True
                    return
                if drop_ack_for and self.command == "GET" and response.status == 200:
                    message_prefix = drop_ack_for.rsplit("/", 1)[0] + "/message/"
                    if path.startswith(message_prefix):
                        with lock:
                            record("durable-message-read")
                self.send_response(response.status)
                for name, value in response.getheaders():
                    if name.lower() not in CONNECTION_HEADERS:
                        self.send_header(name, value)
                self.end_headers()
                if is_event_stream and response.status == 200:
                    with lock:
                        state["opened"] += 1
                        record("opened")
                    while line := response.readline():
                        if tool_frames is not None and line.startswith(b"data: "):
                            try:
                                event = json.loads(line[6:])
                            except ValueError:
                                event = {}
                            if isinstance(event, dict) and str(event.get("type")).startswith("session.tool."):
                                location = event.get("location")
                                if isinstance(location, dict) and "directory" in location:
                                    location["directory"] = "/fixture/events-project"
                                with lock, tool_frames.open("a", encoding="utf-8") as log:
                                    log.write(json.dumps(event) + "\n")
                        self.wfile.write(line)
                else:
                    self.wfile.write(response.read())
            except (ConnectionError, TimeoutError, http.client.HTTPException):
                # A cancelled stream also interrupts forwarding its next line.
                pass
            finally:
                connection.close()
                if is_event_stream:
                    with lock:
                        streams.discard(self.connection)

        do_GET = do_POST = do_PATCH = do_DELETE = forward

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as proxy:
        thread = Thread(target=proxy.serve_forever, daemon=True)
        thread.start()
        try:
            yield proxy.server_port
        finally:
            proxy.shutdown()
            thread.join()
