#!/usr/bin/env python3
"""Verify the released stdio, managed service, and ACP transport behaviors."""

import argparse
import json
from pathlib import Path
import platform
import signal
import sys
import tempfile

sys.dont_write_bytecode = True
from capture import ROOT, sha256
from released_process_fixture import ProcessOutput, fixture_process, isolated_environment
from v2_daemon import ORACLE, select_daemon

sys.path.insert(0, str(ROOT.parents[1] / "android" / "e2e"))
from v2_fixture import initialize_workspace
from v2_scripted_model import scripted_model

ACP_PROMPT = "Released ACP scripted prompt λ"
ACP_REPLY = "scripted turn complete"


def acp_request(process, output, trace, id_, method, params):
    request = {"jsonrpc": "2.0", "id": id_, "method": method, "params": params}
    process.stdin.write(json.dumps(request).encode() + b"\n")
    process.stdin.flush()

    updates = []
    for _ in range(100):
        line = output.line(timeout=15)
        if line is None:
            raise RuntimeError(f"ACP closed before replying to {method}")
        trace.write(line + b"\n")
        trace.flush()
        response = json.loads(line)
        if response.get("jsonrpc") != "2.0":
            raise RuntimeError("ACP response did not use JSON-RPC 2.0 framing")
        if response.get("id") == id_ and "result" in response and "error" not in response:
            return response["result"], updates
        if response.get("method") == "session/update" and "id" not in response:
            updates.append(response["params"])
        else:
            raise RuntimeError(f"Unexpected ACP response for {method}: {response}")
    raise RuntimeError(f"ACP did not reply to {method} within the fixture message limit")


def verify_acp(binary, output):
    output.mkdir()
    with tempfile.TemporaryDirectory(prefix="opcode42-released-acp-") as temporary:
        state = Path(temporary).resolve()
        workspace = state / "ACP workspace λ"
        env = isolated_environment(state / "home")
        initialize_workspace(workspace, env)
        with scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=(50, 100, 100)) as model, fixture_process(
            binary, ["acp"], workspace, {**env, "OPENCODE_CONFIG_CONTENT": json.dumps(model)}, state / "acp.stderr.log",
        ) as process, (output / "stdout.ndjson").open("wb") as trace:
            stdout = ProcessOutput(process.stdout)
            info, _ = acp_request(process, stdout, trace, 1, "initialize", {
                "protocolVersion": 1, "clientCapabilities": {},
            })
            version = ORACLE.removeprefix("v")
            if (info["protocolVersion"] != 1 or info["agentInfo"]["version"] != version
                    or not info["agentCapabilities"]["loadSession"]):
                raise RuntimeError(f"Unexpected released ACP handshake: {info}")
            session, _ = acp_request(process, stdout, trace, 2, "session/new", {
                "cwd": str(workspace), "mcpServers": [],
            })
            session_id = session["sessionId"]
            selections = [option["currentValue"] for option in session["configOptions"] if option["id"] == "model"]
            if not session_id or selections != ["fixture/scripted"]:
                raise RuntimeError("Released ACP did not select the local scripted model")
            completed, updates = acp_request(process, stdout, trace, 3, "session/prompt", {
                "sessionId": session_id, "prompt": [{"type": "text", "text": ACP_PROMPT}],
            })
            chunks = [row for row in updates if row["update"]["sessionUpdate"] == "agent_message_chunk"]
            if (not chunks or any(row["sessionId"] != session_id or row["update"]["content"]["type"] != "text"
                                  for row in chunks)):
                raise RuntimeError("Released ACP reply chunks did not belong to the scripted session")
            reply = "".join(row["update"]["content"]["text"] for row in chunks)
            usage = completed["usage"]
            expected_usage = {"inputTokens": 100, "outputTokens": 8, "totalTokens": 108}
            if reply != ACP_REPLY or completed["stopReason"] != "end_turn" or usage != expected_usage:
                raise RuntimeError(f"Unexpected scripted ACP result: {reply!r}, {completed}")
            process.stdin.close()
            status = process.wait(timeout=10)
            if status != 0 or stdout.line() is not None:
                raise RuntimeError(f"Released ACP did not end cleanly at stdin EOF: exit {status}")
    return {"backend": "released-private-daemon", "agent_version": version, "protocol_version": 1,
            "selected_model": selections[0], "prompt": ACP_PROMPT, "reply": reply,
            "stop_reason": completed["stopReason"], "usage": usage, "stdin_eof_exit": status}


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pinned OpenCode 2.4.5 archive")
    parser.add_argument("output", type=Path, help="directory for process and wire evidence")
    parser.add_argument("--candidate", type=Path, help="local daemon executable for stdio and service")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for --candidate")
    parser.add_argument("--journey", choices=("all", "stdio", "service", "acp"), default="all")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    if args.journey == "acp" and args.candidate is not None:
        parser.error("the released ACP command starts its own private daemon")
    signal.signal(signal.SIGTERM, stop)

    oracle = json.loads((ROOT / "oracles.json").read_bytes())[ORACLE]
    arch = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{arch}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no OpenCode archive pinned for {host}")

    args.output.mkdir(parents=True, exist_ok=True)
    output = Path(tempfile.mkdtemp(prefix="released-transports-", dir=args.output.resolve()))
    with tempfile.TemporaryDirectory(prefix="opcode42-transport-binaries-") as temporary:
        state = Path(temporary)
        try:
            digest = sha256(args.archive)
            if digest != metadata["sha256"]:
                parser.error("released transport tests require the checksum-pinned archive")
            released = select_daemon(args.archive, None, state)
            daemon = select_daemon(args.candidate, args.candidate_config, state) if args.candidate else released
        except (OSError, ValueError) as error:
            parser.error(str(error))

        report = {"oracle": ORACLE, "released_archive_sha256": digest,
                  "released_binary_sha256": sha256(released.binary)}
        if args.journey != "acp":
            from released_server_transport_fixture import verify_server_transport

            report["server"] = daemon.evidence()
            for mode in ("stdio", "service"):
                if args.journey in ("all", mode):
                    report[mode] = verify_server_transport(mode, daemon, released.binary)
        if args.journey in ("all", "acp"):
            report["acp"] = verify_acp(released.binary, output / "acp")
        result = output / "evidence.json"
        result.write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n")
    print(result)


if __name__ == "__main__":
    main()
