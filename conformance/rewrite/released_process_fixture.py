"""Supervise private processes for the released transport fixtures."""

from contextlib import contextmanager
import os
from pathlib import Path
import select
import signal
import subprocess
import time


def isolated_environment(home):
    tmp = home / "tmp"
    tmp.mkdir(parents=True)
    return {
        "PATH": os.environ["PATH"], "HOME": str(home), "TMPDIR": str(tmp), "CI": "1",
        "OPENCODE_DISABLE_AUTOUPDATE": "true", "OPENCODE_DISABLE_MODELS_FETCH": "true",
        "OPENCODE_DISABLE_ADS": "true",
        **{f"XDG_{key}_HOME": str(home / key.lower()) for key in ("CONFIG", "DATA", "STATE", "CACHE")},
    }


def go_tui_check(test, port, directory, password):
    env = dict(os.environ, OPCODE42_TUI_FIXTURE_URL=f"http://127.0.0.1:{port}",
               OPCODE42_TUI_FIXTURE_DIRECTORY=str(directory), OPCODE42_TUI_FIXTURE_PASSWORD=password)
    subprocess.run(["go", "test", "./internal/tui", "-run", f"^{test}$", "-count=1", "-v"],
                   cwd=Path(__file__).resolve().parents[2], env=env, check=True)


@contextmanager
def fixture_process(binary, args, workspace, env, stderr_path):
    with stderr_path.open("wb") as stderr, subprocess.Popen(
        [binary, *args], cwd=workspace, env=env, stderr=stderr,
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, start_new_session=True,
    ) as process:
        try:
            yield process
        finally:
            if not process.stdin.closed:
                try:
                    process.stdin.close()
                except BrokenPipeError:
                    pass
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
            # The private group can outlive its launcher.
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.wait(timeout=5)


class ProcessOutput:
    """Read bounded newline-delimited output without blocking on a partial line."""

    def __init__(self, stream):
        self.stream = stream
        self.buffer = b""

    def line(self, timeout=10):
        deadline = time.monotonic() + timeout
        while b"\n" not in self.buffer:
            remaining = deadline - time.monotonic()
            if remaining <= 0 or not select.select([self.stream], [], [], remaining)[0]:
                raise TimeoutError("Fixture process did not finish writing a line")
            chunk = os.read(self.stream.fileno(), 65536)
            if not chunk:
                if self.buffer:
                    raise RuntimeError("Fixture process ended with an incomplete output line")
                return None
            self.buffer += chunk
            if len(self.buffer) > 1 << 20:
                raise RuntimeError("Fixture process output exceeded the line limit")
        line, self.buffer = self.buffer.split(b"\n", 1)
        return line.rstrip(b"\r")
