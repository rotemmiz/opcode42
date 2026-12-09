"""Hold a scripted provider stream at its first text delta for the restart capture."""

from contextlib import contextmanager
from http.client import HTTPConnection, HTTPException
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading
from urllib.parse import urlsplit

from v2_scripted_model import scripted_model


REQUEST_LIMIT = 4 << 20
FRAME_LIMIT = 1 << 20
SOCKET_TIMEOUT = 5


def _last_user_text(request):
    for message in reversed(request.get("messages", [])):
        if message.get("role") != "user":
            continue
        content = message.get("content")
        if isinstance(content, str):
            return content
        if isinstance(content, list):
            return "".join(
                part["text"] for part in content
                if isinstance(part, dict) and part.get("type") == "text"
                and isinstance(part.get("text"), str)
            )
        break
    return ""


def _has_text_delta(frame):
    data = b"\n".join(line[5:].removeprefix(b" ") for line in frame.splitlines()
                      if line.startswith(b"data:"))
    if not data or data == b"[DONE]":
        return False
    for choice in json.loads(data).get("choices", []):
        content = choice.get("delta", {}).get("content")
        if isinstance(content, str) and content:
            return True
    return False


class _RestartModel:
    def __init__(self, config, blocked_prompt):
        self.config = config
        self.blocked = threading.Event()
        self._released = threading.Event()
        self._lock = threading.Lock()
        self._calls = []
        self._blocked_prompt = blocked_prompt
        self._claimed = False

    def calls(self):
        """Snapshot the last user text of each request in observed order."""
        with self._lock:
            return list(self._calls)

    def release(self):
        """Drop the held response without forwarding any more frames."""
        self._released.set()

    def _observe(self, prompt):
        with self._lock:
            self._calls.append(prompt)
            if prompt == self._blocked_prompt and not self._claimed:
                self._claimed = True
                return True
            return False

    def _hold(self):
        self.blocked.set()
        self._released.wait()


@contextmanager
def restart_model(state, log, blocked_prompt):
    """Proxy the scripted model and hold only the first call with this exact prompt.

    All requests are recorded, including repeated calls with the same prompt.
    Cleanup and release both close the held response without a completion frame.
    """
    if not isinstance(blocked_prompt, str) or not blocked_prompt:
        raise ValueError("The blocked prompt must be a nonempty string")

    with scripted_model(state, log, chunk_delays_ms=(20, 20, 20)) as config:
        provider = next(iter(config["providers"].values()))
        upstream = urlsplit(provider["settings"]["baseURL"])
        model = _RestartModel(config, blocked_prompt)

        class Proxy(BaseHTTPRequestHandler):
            def setup(self):
                self.request.settimeout(SOCKET_TIMEOUT)
                super().setup()

            def log_message(self, *args):
                pass

            def do_POST(self):
                if urlsplit(self.path).path != f"{upstream.path}/chat/completions":
                    self.send_error(404)
                    return
                try:
                    size = int(self.headers.get("Content-Length", ""))
                    if not 0 < size <= REQUEST_LIMIT:
                        raise ValueError("Invalid body size")
                    body = self.rfile.read(size)
                    if len(body) != size:
                        raise ValueError("Incomplete request body")
                    hold = model._observe(_last_user_text(json.loads(body)))
                except (ValueError, AttributeError, TypeError):
                    self.send_error(400, "Invalid chat completion request")
                    return
                except OSError:
                    return

                headers = {key: self.headers[key] for key in ("Accept", "Authorization", "Content-Type")
                           if key in self.headers}
                connection = HTTPConnection(upstream.hostname, upstream.port, timeout=SOCKET_TIMEOUT)
                try:
                    connection.request("POST", self.path, body=body, headers=headers)
                    response = connection.getresponse()
                except (OSError, HTTPException):
                    connection.close()
                    self.send_error(502, "Scripted model unavailable")
                    return
                try:
                    with response:
                        self.send_response(response.status)
                        self.send_header("Content-Type", response.headers.get_content_type())
                        self.send_header("Connection", "close")
                        self.end_headers()
                        if hold and response.headers.get_content_type() == "text/event-stream":
                            if self._forward_first_text(response):
                                # The Go provider may already have sent further frames upstream.
                                # Drop that connection and keep only the downstream response open.
                                response.close()
                                connection.close()
                                model._hold()
                        else:
                            while chunk := response.read1(65536):
                                self.wfile.write(chunk)
                                self.wfile.flush()
                except (OSError, HTTPException):
                    # The daemon may disconnect any active provider request when killed.
                    pass
                finally:
                    connection.close()

            def _forward_first_text(self, response):
                frame = bytearray()
                while line := response.readline(FRAME_LIMIT + 1):
                    frame.extend(line)
                    if len(frame) > FRAME_LIMIT:
                        return False
                    if line in (b"\n", b"\r\n"):
                        self.wfile.write(frame)
                        self.wfile.flush()
                        if _has_text_delta(frame):
                            return True
                        frame.clear()
                return False

        with ThreadingHTTPServer(("127.0.0.1", 0), Proxy) as proxy:
            proxy.daemon_threads = False
            provider["settings"]["baseURL"] = f"http://127.0.0.1:{proxy.server_port}{upstream.path}"
            thread = threading.Thread(target=proxy.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
            thread.start()
            try:
                yield model
            finally:
                model.release()
                proxy.shutdown()
                thread.join()
