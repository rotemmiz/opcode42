import base64
from contextlib import ExitStack, contextmanager
from http.client import HTTPConnection, IncompleteRead
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import tempfile
import threading
import unittest
from urllib.parse import urlsplit

from model_pair_recorder import recording_provider
from model_provider_usage import read_usage_journal


COMPLETIONS = "/v1/chat/completions"
ACCESS_KEY = "fixture-caller-capability"
UPSTREAM_KEY = "fixture-upstream-capability"
COOKIE = "session=fixture-private-cookie"
PRIVATE_HEADER = "fixture-private-header"
REQUEST = b'{"model": "fixture", "stream": true, "messages": [{"role":"user","content":"Begin"}]}\n'
MEDIA = "text/event-stream; charset=utf-8"
FIRST = ('data: {"object":"chat.completion.chunk","choices":[{"delta":{"content":"λ"}}]}'
         "\r\n\r\n").encode("utf-8")
FINAL = (b'data: {"object":"chat.completion.chunk","choices":[],"usage":{'
         b'"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,'
         b'"prompt_tokens_details":{"cached_tokens":3},"completion_tokens_details":{"reasoning_tokens":2}}}'
         b"\r\n\r\ndata: [DONE]\r\n\r\n")
BODY = FIRST + FINAL


@contextmanager
def fake_upstream(respond):
    requests = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def receive(self):
            self.connection.settimeout(5)
            body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
            requests.append((self.command, self.path, {key.lower(): value for key, value in self.headers.items()}, body))
            respond(self, len(requests))

        do_GET = receive
        do_POST = receive

    with HTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/v1", requests
        finally:
            server.shutdown()
            thread.join(5)


def send_headers(handler, length, status=200, media=MEDIA):
    handler.send_response(status)
    handler.send_header("Content-Type", media)
    handler.send_header("Content-Length", str(length))
    handler.end_headers()


def complete_stream(handler, _):
    send_headers(handler, len(BODY))
    handler.wfile.write(BODY)


class ProviderRecorderTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.evidence = Path(scratch.name)
        self.stack = ExitStack()
        self.addCleanup(self.stack.close)

    def upstream(self, respond):
        try:
            return self.stack.enter_context(fake_upstream(respond))
        except PermissionError:
            self.skipTest("loopback sockets are unavailable in this sandbox")

    def recorder(self, upstream_url, **options):
        try:
            return self.stack.enter_context(recording_provider(upstream_url, self.evidence, ACCESS_KEY, **options))
        except PermissionError:
            self.skipTest("loopback sockets are unavailable in this sandbox")

    @contextmanager
    def request(self, recorder, *, key=ACCESS_KEY, extra_headers=None, body=REQUEST):
        address = urlsplit(recorder.base_url)
        self.assertEqual(address.hostname, "127.0.0.1")
        headers = {"Content-Type": "application/json", "Authorization": f"Bearer {key}", **(extra_headers or {})}
        connection = HTTPConnection(address.hostname, address.port, timeout=7)
        try:
            connection.request("POST", COMPLETIONS, body, headers)
            with connection.getresponse() as response:
                yield response
        finally:
            connection.close()

    def journal(self):
        self.stack.close()
        return (self.evidence / "provider-responses.jsonl").read_text(encoding="utf-8").splitlines()

    def test_pinned_model_output_limit_is_checked_before_dispatch(self):
        upstream_url, seen = self.upstream(complete_stream)
        options = {"model": "fixture", "stream": True, "stream_options": {"include_usage": True}, "max_tokens": 4096}
        trace = self.recorder(upstream_url, required_options=options)
        for body in (REQUEST, json.dumps({**options, "max_tokens": 4097}).encode(),
                     json.dumps({**options, "max_tokens": 4096.0}).encode(),
                     json.dumps({**options, "max_completion_tokens": 4096}).encode()):
            with self.request(trace, body=body) as response:
                self.assertEqual(response.status, 400)
                response.read()
        body = json.dumps({**options, "messages": [{"role": "user", "content": "Begin"}]}).encode()
        with self.request(trace, body=body) as response:
            self.assertEqual(response.status, 200)
            response.read()
        self.assertEqual([request[3] for request in seen], [body])

    def test_fragmented_sse_relays_before_end_and_journals_exact_bytes_without_credentials(self):
        first_received = threading.Event()
        released_without_client = threading.Event()

        def stream(handler, _):
            send_headers(handler, len(BODY))
            split = FIRST.index("λ".encode("utf-8")) + 1
            handler.wfile.write(FIRST[:split])
            handler.wfile.flush()
            handler.wfile.write(FIRST[split:])
            handler.wfile.flush()
            if not first_received.wait(3):
                released_without_client.set()
            handler.wfile.write(FINAL)

        upstream_url, seen = self.upstream(stream)
        trace = self.recorder(upstream_url, upstream_key=UPSTREAM_KEY)
        with self.request(trace, extra_headers={"Cookie": COOKIE, "X-API-Key": PRIVATE_HEADER,
                                                "X-Forwarded-Host": PRIVATE_HEADER}) as response:
            self.assertEqual(response.status, 200)
            self.assertEqual(response.getheader("Content-Type"), MEDIA)
            self.assertEqual(response.read(len(FIRST)), FIRST)
            first_received.set()
            self.assertEqual(response.read(), FINAL)
        self.assertFalse(released_without_client.is_set(), "recorder buffered the stream until upstream completion")

        lines = self.journal()
        self.assertEqual(trace.round_trips, 1)
        self.assertEqual(trace.local_rejections, 0)
        self.assertEqual(trace.errors, [])
        (method, endpoint, headers, body), = seen
        self.assertEqual((method, endpoint, body), ("POST", COMPLETIONS, REQUEST))
        self.assertEqual(headers["authorization"], f"Bearer {UPSTREAM_KEY}")
        self.assertEqual(headers["host"], urlsplit(upstream_url).netloc)
        self.assertTrue({"cookie", "x-api-key", "x-forwarded-host"}.isdisjoint(headers))
        [receipt] = [json.loads(line) for line in lines]
        self.assertEqual((receipt["status"], receipt["content_type"]), (200, MEDIA))
        self.assertIs(receipt["body_complete"], True)
        self.assertIs(receipt["downstream_complete"], True)
        self.assertEqual(base64.b64decode(receipt["body_base64"]), BODY)
        self.assertEqual(read_usage_journal(lines, 1)["usage"], {
            "input_uncached": 7, "output_visible": 3, "reasoning": 2,
            "cache_read": 3, "cache_write": None, "provider_total": 15,
        })

        request_file = self.evidence / "provider-requests.jsonl"
        [record] = [json.loads(line) for line in request_file.read_text(encoding="utf-8").splitlines()]
        self.assertEqual(record["request"], 1)
        self.assertEqual(base64.b64decode(record["body_base64"]), REQUEST)
        self.assertNotIn("headers", record)
        raw_journal = "\n".join(lines) + request_file.read_text(encoding="utf-8")
        for secret in (ACCESS_KEY, UPSTREAM_KEY, COOKIE, PRIVATE_HEADER):
            self.assertNotIn(secret, raw_journal)

    def test_wrong_access_key_and_request_cap_do_not_reach_upstream(self):
        upstream_url, seen = self.upstream(complete_stream)
        trace = self.recorder(upstream_url, max_requests=1)
        for key, status in (("wrong-key", 401), (ACCESS_KEY, 200), (ACCESS_KEY, 429)):
            with self.request(trace, key=key) as response:
                self.assertEqual(response.status, status)
                response.read()
        lines = self.journal()
        self.assertEqual(trace.round_trips, 1)
        self.assertEqual(trace.local_rejections, 2)
        self.assertEqual(len(seen), 1)
        self.assertNotIn("authorization", seen[0][2])
        self.assertEqual(read_usage_journal(lines, 1)["usage"]["provider_total"], 15)

    def test_unsupported_get_counts_a_local_rejection_and_leaves_post_available(self):
        upstream_url, seen = self.upstream(complete_stream)
        trace = self.recorder(upstream_url, max_requests=1)
        address = urlsplit(trace.base_url)
        self.assertEqual(address.hostname, "127.0.0.1")
        connection = HTTPConnection(address.hostname, address.port, timeout=3)
        try:
            connection.request("GET", COMPLETIONS, headers={"Authorization": f"Bearer {ACCESS_KEY}"})
            with connection.getresponse() as response:
                self.assertEqual(response.status, 501)
                response.read()
        finally:
            connection.close()
        self.assertEqual(seen, [])
        self.assertEqual(trace.round_trips, 0)
        self.assertEqual(trace.local_rejections, 1)

        with self.request(trace) as response:
            self.assertEqual((response.status, response.read()), (200, BODY))
        lines = self.journal()
        self.assertEqual(len(seen), 1)
        self.assertEqual(trace.round_trips, 1)
        self.assertEqual(trace.local_rejections, 1)
        self.assertEqual(read_usage_journal(lines, 1)["usage"]["provider_total"], 15)

    def test_short_content_length_is_interrupted_even_with_usage_before_retry(self):
        def first_short(handler, count):
            send_headers(handler, len(BODY) + (7 if count == 1 else 0))
            handler.wfile.write(BODY)

        upstream_url, seen = self.upstream(first_short)
        trace = self.recorder(upstream_url)
        with self.request(trace) as response:
            try:
                response.read()
            except IncompleteRead:
                pass
        with self.request(trace) as response:
            self.assertEqual((response.status, response.read()), (200, BODY))
        lines = self.journal()
        self.assertEqual(len(seen), 2)
        self.assertEqual(trace.round_trips, 2)
        first, second = [json.loads(line) for line in lines]
        self.assertEqual(first["status"], 200)
        self.assertIs(first["body_complete"], False)
        self.assertIs(first["downstream_complete"], False)
        self.assertEqual(base64.b64decode(first["body_base64"]), BODY)
        self.assertIs(second["body_complete"], True)
        self.assertIs(second["downstream_complete"], True)
        report = read_usage_journal(lines, 2)
        self.assertEqual([receipt["outcome"] for receipt in report["receipts"]], ["interrupted", "completed"])
        self.assertEqual(report["coverage"]["provider_total"], 1)
        self.assertEqual(report["observed_subtotal"]["provider_total"], 15)
        self.assertIsNone(report["usage"]["provider_total"])

    def test_chunked_response_requires_the_final_blank_line_after_zero_chunk(self):
        def stream(handler, count):
            handler.send_response(200)
            handler.send_header("Content-Type", MEDIA)
            handler.send_header("Transfer-Encoding", "chunked")
            handler.end_headers()
            for chunk in (FIRST, FINAL):
                handler.wfile.write(f"{len(chunk):x}\r\n".encode("ascii") + chunk + b"\r\n")
            handler.wfile.write(b"0\r\nX-Fixture-Trailer: complete\r\n\r\n" if count == 1 else b"0\r\n")

        upstream_url, seen = self.upstream(stream)
        trace = self.recorder(upstream_url)
        for _ in range(2):
            with self.request(trace) as response:
                self.assertEqual((response.status, response.read()), (200, BODY))
        lines = self.journal()
        self.assertEqual(len(seen), 2)
        self.assertEqual(trace.round_trips, 2)
        records = [json.loads(line) for line in lines]
        self.assertEqual([base64.b64decode(record["body_base64"]) for record in records], [BODY, BODY])
        self.assertEqual([record["body_complete"] for record in records], [True, False])
        report = read_usage_journal(lines, 2)
        self.assertEqual([receipt["outcome"] for receipt in report["receipts"]], ["completed", "interrupted"])
        self.assertEqual([receipt["usage"]["provider_total"] for receipt in report["receipts"]], [15, None])
        self.assertEqual(report["observed_subtotal"]["provider_total"], 15)
        self.assertIsNone(report["usage"]["provider_total"])

    def test_redirect_is_recorded_and_neither_forwarded_nor_followed(self):
        trap_url, trap_requests = self.upstream(complete_stream)
        redirect_body = b"redirect response"

        def redirect(handler, _):
            handler.send_response(302)
            handler.send_header("Location", trap_url.removesuffix("/v1") + COMPLETIONS)
            handler.send_header("Content-Type", "text/plain")
            handler.send_header("Content-Length", str(len(redirect_body)))
            handler.end_headers()
            handler.wfile.write(redirect_body)

        upstream_url, seen = self.upstream(redirect)
        trace = self.recorder(upstream_url, upstream_key=UPSTREAM_KEY)
        with self.request(trace) as response:
            self.assertEqual(response.status, 502)
            self.assertIsNone(response.getheader("Location"))
            response.read()
        lines = self.journal()
        self.assertEqual(trace.round_trips, 1)
        self.assertEqual(len(seen), 1)
        self.assertEqual(trap_requests, [])
        record = json.loads(lines[0])
        self.assertEqual(record["status"], 302)
        self.assertEqual(base64.b64decode(record["body_base64"]), redirect_body)
        receipt, = read_usage_journal(lines, 1)["receipts"]
        self.assertEqual(receipt["outcome"], "http_failure")

    def test_pre_header_disconnect_has_an_unknown_status_receipt(self):
        upstream_url, seen = self.upstream(lambda handler, _: setattr(handler, "close_connection", True))
        trace = self.recorder(upstream_url)
        with self.request(trace) as response:
            self.assertEqual(response.status, 502)
            response.read()
        lines = self.journal()
        self.assertEqual(len(seen), 1)
        self.assertEqual(trace.round_trips, 1)
        record = json.loads(lines[0])
        self.assertIsNone(record["status"])
        self.assertIsNone(record["content_type"])
        self.assertIs(record["body_complete"], False)
        self.assertEqual(base64.b64decode(record["body_base64"]), b"")
        receipt, = read_usage_journal(lines, 1)["receipts"]
        self.assertEqual(receipt["outcome"], "interrupted")

    def test_response_byte_limit_prevents_authoritative_usage(self):
        upstream_url, _ = self.upstream(complete_stream)
        trace = self.recorder(upstream_url, max_response_bytes=len(FIRST))
        with self.request(trace) as response:
            try:
                response.read()
            except IncompleteRead:
                pass
        lines = self.journal()
        self.assertEqual(trace.round_trips, 1)
        record = json.loads(lines[0])
        self.assertLessEqual(len(base64.b64decode(record["body_base64"])), len(FIRST))
        self.assertIs(record["body_complete"], False)
        receipt, = read_usage_journal(lines, 1)["receipts"]
        self.assertFalse(receipt["usage_authoritative"])


if __name__ == "__main__":
    unittest.main()
