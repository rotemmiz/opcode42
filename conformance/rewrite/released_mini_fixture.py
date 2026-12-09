"""Drive the released OpenCode mini client through a real terminal."""

from pathlib import Path
from urllib.parse import urlsplit

import pexpect


ROWS = 30
COLUMNS = 160
COMPOSER = b"Ask anything, / for commands, @ for context"
SCRIPTED_PROVIDER = " · fixture · ".encode()
COMPLETED_TURN = " · Scripted · ".encode()


def verify_mini(binary, endpoint, directory, env, output, session_id, prompt, expected_reply):
    """Submit an interactive turn and retain the original terminal output."""
    url = urlsplit(endpoint)
    if (url.scheme != "http" or url.hostname != "127.0.0.1" or not url.port
            or url.username is not None or url.path not in ("", "/") or url.query or url.fragment):
        raise ValueError("mini requires a disposable loopback server URL with an explicit port")
    if not prompt.strip() or not prompt.isprintable() or prompt.lstrip().startswith("/"):
        raise ValueError("mini requires a printable single-line prompt")
    if not expected_reply.strip() or not expected_reply.isprintable():
        raise ValueError("mini requires a printable single-line reply")

    arguments = ["mini", "--server", endpoint, "--session", session_id]
    terminal_log = Path(output) / "mini-terminal.raw"
    with terminal_log.open("wb") as stream:
        child = pexpect.spawn(
            str(binary), arguments, cwd=str(directory), env={**env, "TERM": "xterm-256color"},
            dimensions=(ROWS, COLUMNS),
        )
        child.logfile_read = stream
        stage = "waiting for the composer and its selected model"
        try:
            child.expect_exact(COMPOSER, timeout=20)
            # The placeholder appears before the session model has loaded.
            child.expect_exact(SCRIPTED_PROVIDER, timeout=20)
            stage = "submitting the prompt"
            child.send(prompt.encode())
            child.send(b"\r")
            child.expect_exact(("› " + prompt).encode(), timeout=15)
            stage = "waiting for the turn to finish"
            child.expect_exact(expected_reply.encode(), timeout=30)
            child.expect_exact(COMPLETED_TURN, timeout=10)
            stage = "exiting mini"
            child.send(b"/exit")
            child.send(b"\r")
            child.expect_exact(f"opencode mini -s {session_id}".encode(), timeout=10)
            child.expect_exact(pexpect.EOF, timeout=10)
        except (pexpect.EOF, pexpect.TIMEOUT) as error:
            raise RuntimeError(f"mini {type(error).__name__} while {stage}. See {terminal_log}.") from None
        finally:
            child.close(force=True)

    if child.exitstatus != 0 or child.signalstatus is not None:
        raise RuntimeError(
            f"mini exit status {child.exitstatus}, signal {child.signalstatus}. See {terminal_log}."
        )
    return {
        "arguments": arguments,
        "directory": str(directory),
        "session_id": session_id,
        "prompt": prompt,
        "reply": expected_reply,
        "exit_code": child.exitstatus,
        "terminal_log": terminal_log.name,
    }
