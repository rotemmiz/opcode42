"""Record Chat Completions exchanges through an authenticated loopback relay."""

import base64
from contextlib import contextmanager
from dataclasses import dataclass, field
import hmac
import http.client
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
import socket
import threading
from urllib.parse import urlsplit

from model_pair_provider import COMPLETIONS, MAX_BODY_BYTES, MAX_REQUESTS, append_record, same_json
from model_provider_usage import parse_json, response_record


CHUNK_SIZE = 65536
MEDIA_JSON = "application/json"
RECORDER_TIMEOUT = 15
MAX_RECORDER_TIMEOUT = 120


@dataclass
class RecorderTrace:
    base_url: str
    round_trips: int = 0
    local_rejections: int = 0
    budget_denials: int = 0
    errors: list = field(default_factory=list)


def close_socket(connection):
    if connection is not None:
        try:
            connection.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass


def content_length(headers):
    values = headers.get_all("Content-Length", [])
    if not values:
        return None
    value = values[0]
    if len(values) != 1 or not value.isascii() or not value.isdecimal() or len(value) > 19:
        raise ValueError("invalid Content-Length")
    return int(value)


class RecordedResponse(http.client.HTTPResponse):
    def _read_and_discard_trailer(self):
        # The standard reader accepts EOF after the final chunk size. A
        # receipt needs the terminating blank line before counting usage.
        while line := self.fp.readline(CHUNK_SIZE + 1):
            if len(line) > CHUNK_SIZE or not line.endswith(b"\r\n"):
                break
            if line == b"\r\n":
                return
        raise http.client.IncompleteRead(b"")


def loopback_port(upstream_url):
    origin = urlsplit(upstream_url)
    port = origin.port
    if not port or upstream_url != f"http://127.0.0.1:{port}/v1":
        raise ValueError("recorder upstream must be an explicit 127.0.0.1 HTTP port with a /v1 base path")
    return port


def request_options(request):
    if not isinstance(request, dict):
        raise ValueError("provider request must be an object")
    return {key: value for key, value in request.items() if key not in ("messages", "tools")}


@contextmanager
def recording_provider(upstream_url, evidence_dir, access_key, *, upstream_key=None,
                       max_requests=MAX_REQUESTS, max_response_bytes=MAX_BODY_BYTES, timeout=RECORDER_TIMEOUT,
                       reserve=None, required_options=None):
    """Forward to one fixed loopback origin and save independent upstream receipts."""
    port = loopback_port(upstream_url)
    for key in (access_key,) if upstream_key is None else (access_key, upstream_key):
        if not key or any(not 33 <= ord(char) <= 126 for char in key):
            raise ValueError("invalid recorder capability or upstream credential")
    if (not 0 < max_requests <= MAX_REQUESTS or not 0 < max_response_bytes <= MAX_BODY_BYTES
            or not 0 < timeout <= MAX_RECORDER_TIMEOUT):
        raise ValueError("invalid recorder limits")

    evidence_dir = Path(evidence_dir)
    evidence_dir.mkdir(parents=True, exist_ok=True)
    trace = RecorderTrace("")
    expected_capability = f"Bearer {access_key}".encode()
    outbound_headers = {"Content-Type": MEDIA_JSON, "Accept": "text/event-stream, application/json",
                        "Accept-Encoding": "identity"}
    if upstream_key is not None:
        outbound_headers["Authorization"] = f"Bearer {upstream_key}"

    class Handler(BaseHTTPRequestHandler):
        def setup(self):
            super().setup()
            self.upstream_socket = None
            self.is_expired = threading.Event()
            self.deadline = threading.Timer(timeout, self.expire)
            self.deadline.daemon = True
            self.deadline.start()

        def expire(self):
            self.is_expired.set()
            close_socket(self.connection)
            close_socket(self.upstream_socket)

        def finish(self):
            try:
                super().finish()
            finally:
                self.deadline.cancel()

        def log_message(self, *args):
            pass

        def local_reply(self, status):
            try:
                self.send_response(status)
                self.send_header("Content-Length", "0")
                self.end_headers()
            except OSError:
                pass

        def reject(self, status):
            trace.local_rejections += 1
            self.local_reply(status)

        def send_error(self, code, message=None, explain=None):
            self.reject(code)

        def read_request(self):
            length = content_length(self.headers)
            media = (self.headers.get("Content-Type") or "").partition(";")[0].strip().lower()
            if (self.headers.get_all("Transfer-Encoding") or length is None or not 0 < length <= MAX_BODY_BYTES
                    or media != MEDIA_JSON):
                raise ValueError("invalid recorder request framing")
            body = self.rfile.read(length)
            if len(body) != length or self.is_expired.is_set():
                raise ValueError("incomplete recorder request")
            return body

        def do_POST(self):
            if self.path != COMPLETIONS:
                self.reject(404)
                return
            authorization = self.headers.get_all("Authorization", [])
            if len(authorization) != 1 or not hmac.compare_digest(authorization[0].encode(), expected_capability):
                self.reject(401)
                return
            if trace.round_trips >= max_requests:
                self.reject(429)
                return
            try:
                body = self.read_request()
                if required_options is not None:
                    options = request_options(parse_json(body))
                    if not same_json(options, required_options):
                        raise ValueError("provider options differ from the frozen local model limits")
            except (OSError, ValueError, RecursionError):
                self.reject(400)
                return
            index = trace.round_trips + 1
            if reserve is not None:
                try:
                    admitted = reserve(index, body)
                except (OSError, RuntimeError, ValueError) as error:
                    trace.errors.append(f"budget admission for request {index}: {type(error).__name__}")
                    admitted = False
                if not admitted:
                    trace.budget_denials += 1
                    self.reject(402)
                    return
            trace.round_trips = index
            append_record(requests, {"request": index, "body_base64": base64.b64encode(body).decode("ascii")})
            self.relay(index, body)

        def send_upstream_headers(self, status, media_type, length):
            if 300 <= status < 400:
                # The daemon must never follow an upstream redirect.
                self.local_reply(502)
                return False
            try:
                self.send_response(status)
                if media_type is not None:
                    self.send_header("Content-Type", media_type)
                if length is not None:
                    self.send_header("Content-Length", str(length))
                self.end_headers()
                return True
            except OSError:
                return False

        def relay(self, index, body):
            upstream = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
            upstream.response_class = RecordedResponse
            raw = bytearray()
            status = media_type = None
            downstream_complete = complete = sent_headers = False
            try:
                upstream.connect()
                self.upstream_socket = upstream.sock
                if self.is_expired.is_set():
                    raise TimeoutError("recorder deadline expired")
                upstream.request("POST", COMPLETIONS, body, outbound_headers)
                with upstream.getresponse() as response:
                    status = response.status
                    media_type = response.getheader("Content-Type")
                    length = content_length(response.headers)
                    transfer = response.getheader("Transfer-Encoding")
                    encoding = response.getheader("Content-Encoding")
                    if (encoding is not None and encoding.lower() != "identity"
                            or transfer is not None and (transfer.lower() != "chunked" or length is not None)
                            or status < 200 or media_type is not None and not media_type.isprintable()):
                        raise ValueError("unsupported upstream HTTP framing")
                    if status in (204, 304):
                        length = 0
                    if length is not None and length > max_response_bytes:
                        raise ValueError("upstream response exceeded its byte limit")
                    sent_headers = True
                    forwarded = self.send_upstream_headers(status, media_type, length)
                    while block := response.read1(min(CHUNK_SIZE, max_response_bytes - len(raw) + 1)):
                        remaining = max_response_bytes - len(raw)
                        raw.extend(block[:remaining])
                        if len(block) > remaining or self.is_expired.is_set():
                            raise ValueError("upstream response exceeded its time or byte limit")
                        if forwarded:
                            try:
                                self.wfile.write(block)
                            except OSError:
                                forwarded = False
                    if self.is_expired.is_set() or length is not None and len(raw) != length:
                        raise ValueError("incomplete upstream response")
                    complete = True
                    downstream_complete = forwarded
            except (OSError, ValueError, http.client.HTTPException) as error:
                if isinstance(error, http.client.IncompleteRead):
                    raw.extend(error.partial[:max_response_bytes - len(raw)])
                trace.errors.append(f"upstream request {index}: {type(error).__name__}")
                if not sent_headers:
                    self.local_reply(502)
            finally:
                upstream.close()
                self.upstream_socket = None
                record = response_record(index, status, media_type, raw, complete)
                append_record(responses, {**record, "downstream_complete": downstream_complete})

    with (evidence_dir / "provider-requests.jsonl").open("w", encoding="utf-8") as requests, (
        evidence_dir / "provider-responses.jsonl"
    ).open("w", encoding="utf-8") as responses, HTTPServer(("127.0.0.1", 0), Handler) as server:
        trace.base_url = f"http://127.0.0.1:{server.server_port}/v1"
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        thread.start()
        try:
            yield trace
        finally:
            server.shutdown()
            thread.join(timeout)
