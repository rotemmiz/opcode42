#!/usr/bin/env python3
"""Exercise the unmodified released OpenCode CLI on a verified V2 endpoint."""

import argparse
import json
import os
from pathlib import Path
import platform
import signal
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
from capture import PASSWORD, ROOT, probe, sha256
from capture_tui_bootstrap import server
from v2_daemon import ORACLE, select_daemon
from v2_fixture import initialize_workspace
from v2_scripted_model import scripted_model

MODEL = {"providerID": "fixture", "id": "scripted"}
REPLY = "scripted turn complete"
PRIMARY_SESSION = "ses_released_cli_primary"
ALTERNATE_SESSION = "ses_released_cli_alternate"
MINI_SESSION = "ses_released_cli_mini"
ATTACHMENT_NAME = "fixture note λ.txt"
ATTACHMENT_TEXT = "CLI attachment fixture marker\n"


def request(port, method, path, body=None):
    response = probe(port, method, path, "opencode", body)
    if response["status"] != 200 or response["media_type"] != "application/json":
        raise RuntimeError(f"{method} {path}: {response}")
    return response["body"]


def client_environment(home):
    tmp = home / "tmp"
    tmp.mkdir(parents=True)
    return {
        "PATH": os.environ["PATH"], "HOME": str(home), "TMPDIR": str(tmp),
        "CI": "1", "OPENCODE_PASSWORD": PASSWORD,
        "OPENCODE_DISABLE_AUTOUPDATE": "true", "OPENCODE_DISABLE_MODELS_FETCH": "true",
        "OPENCODE_DISABLE_ADS": "true",
        **{f"XDG_{name}_HOME": str(home / name.lower()) for name in ("CONFIG", "DATA", "STATE", "CACHE")},
    }


def run_cli(binary, args, workspace, env, output, name, *, exit_code=0):
    result = subprocess.run([binary, *args], cwd=workspace, env=env, stdin=subprocess.DEVNULL,
                            capture_output=True, timeout=30)
    (output / f"{name}.stdout").write_bytes(result.stdout)
    (output / f"{name}.stderr").write_bytes(result.stderr)
    if result.returncode != exit_code:
        raise RuntimeError(f"{name}: CLI exited {result.returncode}, expected {exit_code}. See {output}")
    return result


def verify_authentication(binary, endpoint, workspace, env, output, info):
    args = ["api", "--server", endpoint, "server.info"]
    wrong = "wrong-disposable-password"
    rejected = run_cli(binary, args, workspace, {**env, "OPENCODE_PASSWORD": wrong}, output,
                       "auth-rejected", exit_code=1)
    if (rejected.stdout.strip() or b"UnauthorizedError" not in rejected.stderr
            or b"rejected the password" not in rejected.stderr or wrong.encode() in rejected.stderr):
        raise RuntimeError(f"Expected a redacted authentication rejection. See {output}")
    observed = json.loads(run_cli(binary, args, workspace, env, output, "auth-accepted").stdout)
    if (observed["version"], observed["pid"]) != (info["version"], info["pid"]):
        raise RuntimeError("The released CLI attached to a different daemon")
    return {"rejected": "UnauthorizedError", "version": observed["version"], "pid_verified": True}


def seed_session(port, workspace, session, title):
    created = request(port, "POST", "/api/session", {
        "id": session, "title": title, "location": {"directory": str(workspace)}, "model": MODEL,
    })["data"]
    if (created["id"], created["title"], created["location"]["directory"]) != (session, title, str(workspace)):
        raise RuntimeError(f"Unexpected seeded session: {created}")
    return created


def verify_location_list(binary, endpoint, workspace, env, output, name, expected_ids):
    args = ["api", "--server", endpoint, "session.list", "--param", f"directory={workspace}"]
    observed = json.loads(run_cli(binary, args, workspace, env, output, name).stdout)["data"]
    if {row["id"] for row in observed} != set(expected_ids) or len(observed) != len(expected_ids):
        raise RuntimeError(f"{name}: released CLI listed unexpected sessions: {observed}")


def cli_turn(binary, endpoint, workspace, env, output, name, session, prompt, extra=()):
    model = f"{MODEL['providerID']}/{MODEL['id']}"
    args = ["run", "--server", endpoint, "--session", session, "--model", model,
            "--format", "json", *extra, prompt]
    result = run_cli(binary, args, workspace, env, output, name)
    rows = [json.loads(line) for line in result.stdout.splitlines() if line.strip()]
    if [row.get("type") for row in rows] != ["step_start", "text", "step_finish"]:
        raise RuntimeError(f"{name}: unexpected CLI JSON events: {rows}")
    identity = rows[0]["sessionID"]
    if (not identity or any(row["sessionID"] != identity for row in rows)
            or rows[1]["part"]["text"] != REPLY or rows[-1]["part"]["reason"] != "stop"):
        raise RuntimeError(f"{name}: CLI events did not describe one completed turn: {rows}")
    return identity


def history(port, session):
    return request(port, "GET", f"/api/session/{session}/message?order=asc")["data"]


def durable_summary(rows):
    users = [row for row in rows if row["type"] == "user"]
    if any(user.get("files") for user in users):
        raise RuntimeError("Unexpected structured file parts in the CLI transcript")
    return {
        "user_text": [row["text"] for row in users],
        "assistant_text": [part["text"] for row in rows if row["type"] == "assistant"
                           for part in row["content"] if part["type"] == "text"],
        "outcomes": [row["outcome"] for row in rows if row["type"] == "idle"],
    }


def verify_history(rows, prompts):
    result = durable_summary(rows)
    expected = {"user_text": prompts, "assistant_text": [REPLY] * len(prompts), "outcomes": ["succeeded"] * len(prompts)}
    if result != expected:
        raise RuntimeError(f"Unexpected durable history: {result}")
    return result


def verify_run(binary, endpoint, port, workspace, alternate, env, output):
    project_a = seed_session(port, workspace, PRIMARY_SESSION, "Released CLI primary")["projectID"]
    project_b = seed_session(port, alternate, ALTERNATE_SESSION, "Released CLI alternate")["projectID"]
    if not project_a or not project_b or project_a == project_b:
        raise RuntimeError("The CLI fixtures require two distinct Git projects")
    verify_location_list(binary, endpoint, workspace, env, output, "list-primary", [PRIMARY_SESSION])
    verify_location_list(binary, endpoint, alternate, env, output, "list-alternate", [ALTERNATE_SESSION])

    attachment = workspace / ATTACHMENT_NAME
    attachment.write_text(ATTACHMENT_TEXT, encoding="utf-8")
    prompt = "Released CLI primary prompt λ"
    primary = cli_turn(binary, endpoint, workspace, env, output, "run-primary",
                       PRIMARY_SESSION, prompt, ("--file", str(attachment)))
    if primary != PRIMARY_SESSION:
        raise RuntimeError("The primary prompt ran in a different session")
    inline_attachment = f'{prompt}\n\n<file name="{ATTACHMENT_NAME}">\n{ATTACHMENT_TEXT}\n</file>'
    primary_history = history(port, primary)
    primary_readback = verify_history(primary_history, [inline_attachment])

    alternate_prompt = "Released CLI alternate prompt λ"
    alternate_id = cli_turn(binary, endpoint, alternate, env, output, "run-alternate",
                            ALTERNATE_SESSION, alternate_prompt)
    if alternate_id != ALTERNATE_SESSION:
        raise RuntimeError("The alternate prompt ran in a different session")
    alternate_readback = verify_history(history(port, alternate_id), [alternate_prompt])

    fork_prompt = "Released CLI fork prompt λ"
    fork = cli_turn(binary, endpoint, workspace, env, output, "run-fork", primary, fork_prompt, ("--fork",))
    if fork in {primary, alternate_id}:
        raise RuntimeError("Fork did not create a separate session")
    fork_info = request(port, "GET", f"/api/session/{fork}")["data"]
    boundary = {"type": "through", "messageID": primary_history[-1]["id"]}
    if (fork_info["fork"]["sessionID"] != primary or fork_info["fork"]["boundary"] != boundary
            or fork_info["projectID"] != project_a or fork_info["location"]["directory"] != str(workspace)):
        raise RuntimeError("Fork metadata does not identify the original session, boundary and workspace")
    if history(port, primary) != primary_history:
        raise RuntimeError("Running the fork changed the original transcript")
    fork_readback = verify_history(history(port, fork), [inline_attachment, fork_prompt])
    return {
        "scoped_lists": True, "distinct_projects": True, "json_step_records": True,
        "primary": {"inline_attachment": ATTACHMENT_NAME, **primary_readback},
        "alternate": alternate_readback,
        "fork": {"source": primary, "source_history_preserved": True, "id": fork, **fork_readback},
    }


def verify_mini_turn(binary, endpoint, port, workspace, env, output):
    from released_mini_fixture import verify_mini

    seed_session(port, workspace, MINI_SESSION, "Released Mini fixture")
    prompt = "Released Mini typed prompt λ"
    terminal_dir = output / "mini"
    terminal_dir.mkdir()
    terminal = verify_mini(binary, endpoint, workspace, env, terminal_dir, MINI_SESSION, prompt, REPLY)
    terminal["terminal_log"] = str((terminal_dir / terminal["terminal_log"]).relative_to(output))
    return {**terminal, "session": MINI_SESSION, **verify_history(history(port, MINI_SESSION), [prompt])}


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 archive for the released client")
    parser.add_argument("output", type=Path, help="directory for terminal and CLI evidence")
    parser.add_argument("--candidate", type=Path, help="local V2 server executable")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for --candidate")
    parser.add_argument("--journey", choices=("all", "run", "mini"), default="all")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    signal.signal(signal.SIGTERM, stop)

    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    arch = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{arch}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no OpenCode archive pinned for {host}")

    args.output.mkdir(parents=True, exist_ok=True)
    output = Path(tempfile.mkdtemp(prefix="released-cli-", dir=args.output.resolve()))
    with tempfile.TemporaryDirectory(prefix="opcode42-released-cli-") as temporary:
        state = Path(temporary).resolve()
        try:
            archive_digest = sha256(args.archive)
            if archive_digest != metadata["sha256"]:
                parser.error("released CLI requires the checksum-pinned archive")
            released = select_daemon(args.archive, None, state)
            daemon = select_daemon(args.candidate, args.candidate_config, state) if args.candidate else released
        except (OSError, ValueError) as error:
            parser.error(str(error))

        env = client_environment(state / "client-home")
        version_banner = subprocess.check_output([released.binary, "--version"], env=env, text=True, timeout=5).strip()
        version = version_banner.removeprefix("opencode v")
        if version != ORACLE.removeprefix("v"):
            raise RuntimeError(f"Unexpected released CLI build {version_banner!r}")
        report = {
            **daemon.evidence(), "client": {"version": version, "archive_sha256": archive_digest,
                                           "binary_sha256": sha256(released.binary)},
        }
        with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=(70, 400, 400)) as model, server(
            daemon.binary, daemon.settings, state / "daemon", output / "daemon.log",
            "Released CLI λ", model_config=model,
        ) as (port, workspace, server_env):
            endpoint = f"http://127.0.0.1:{port}"
            info = request(port, "GET", "/api/info")
            report["authentication"] = verify_authentication(released.binary, endpoint, workspace, env, output, info)
            alternate = workspace.parent / "Released CLI alternate λ"
            initialize_workspace(alternate, server_env)
            if args.journey in ("all", "run"):
                report["run"] = verify_run(released.binary, endpoint, port, workspace, alternate, env, output)
            if args.journey in ("all", "mini"):
                report["mini"] = verify_mini_turn(released.binary, endpoint, port, alternate, env, output)
        result_path = output / "evidence.json"
        result_path.write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n")
    print(result_path)


if __name__ == "__main__":
    main()
