#!/usr/bin/env python3
"""Measure host-observed TUI paint latency against the same verified local V2 daemon."""

import argparse
from contextlib import contextmanager
from copy import deepcopy
import importlib.util
import json
import os
from pathlib import Path
import platform
import shlex
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

import pexpect

REPO = Path(__file__).resolve().parents[2]
sys.dont_write_bytecode = True
loader = importlib.util.spec_from_file_location(
    "terminal_load_fixture", Path(__file__).with_name("capture-native-v2-load.py"),
)
load = importlib.util.module_from_spec(loader)
loader.loader.exec_module(load)
import v2_scripted_model

BASE_SIZE = (30, 100)
RESIZE_SIZES = ((30, 100), (40, 124), (34, 89))
MODES = ("idle", "streaming", "streaming_resize")
CHUNK_DELAYS_MS = [120] + [40] * 120 + [100]
DRAFT = "Calibration draft "
PROMPT = "Calibrate the rendered terminal while the reply streams"
KEYS = "abcdefghjkmnpqrstuvwxyz23456789"
STARTUP_MARKER = "Final seeded transcript line for startup timing"
RESOURCE_WINDOW_SECONDS = 2
RESOURCE_RESIZE_COUNT = 12
PTY_HELPER = """\
import json
import os
import sys
from time import CLOCK_MONOTONIC, clock_gettime_ns

with open(sys.argv[1]) as pipe, open(sys.argv[2], 'a', buffering=1) as trace:
    os.write(1, b'PTY-CAL READY\\n')
    for command in pipe:
        name = command.strip()
        if name == 'stop':
            break
        payload = f'PTY-CAL {name}\\n'.encode()
        began = clock_gettime_ns(CLOCK_MONOTONIC)
        count = os.write(1, payload)
        ended = clock_gettime_ns(CLOCK_MONOTONIC)
        if count != len(payload):
            raise RuntimeError("short PTY write")
        trace.write(json.dumps({"marker": name, "write_start_ns": began, "write_end_ns": ended}) + "\\n")
"""


def call(port, path, method="GET", body=None, wanted=200):
    result = load.probe(port, method, path, "opencode", body)
    if result["status"] != wanted or wanted != 204 and result["media_type"] != "application/json":
        raise RuntimeError(f"{method} {path} returned HTTP {result['status']} ({result['media_type']})")
    return result.get("body")


@contextmanager
def terminal(output, work, executable, decoder, port, session, upstream, config, *, animate=False):
    output.mkdir()
    home = work / f"{output.name}-client"
    home.mkdir()
    env = dict(PATH=os.environ["PATH"], HOME=str(home), TERM="xterm-256color", CI="1",
               OPENCODE_PASSWORD=load.PASSWORD, OPENCODE_DISABLE_MODELS_FETCH="true",
               OPENCODE_DISABLE_AUTOUPDATE="true", OPENCODE_CONFIG_CONTENT=json.dumps(config))
    for folder in ("data", "config", "state", "cache"):
        env[f"XDG_{folder.upper()}_HOME"] = str(home / folder)
    endpoint = f"http://127.0.0.1:{port}"
    if upstream:
        args = ["--server", endpoint, "--session", session, str(work)]
    else:
        args = ["--no-discover", "--url", endpoint, "--dir", str(work),
                "--session", session, "--theme", "opcode42-dark"]
        if not animate:
            args.insert(0, "--no-anim")
    with (output / "terminal.raw").open("wb") as raw, (output / "actions.jsonl").open("w") as steps, \
            subprocess.Popen([decoder], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as renderer:
        launched_ns = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
        child = pexpect.spawn(str(executable), args, env=env, dimensions=BASE_SIZE, echo=False)
        child.delaybeforesend = 0
        term = load.Terminal(child, renderer, raw, steps, output)
        term.launched_ns = launched_ns
        term.size = BASE_SIZE
        term.render(rows=BASE_SIZE[0], columns=BASE_SIZE[1])
        try:
            yield term
        finally:
            term.capture("last")
            child.close(force=True)
            renderer.stdin.close()
            renderer.wait(timeout=5)


def observed_paint(term, trigger, expected, size=None):
    if expected in term.screen:
        raise RuntimeError(f"measurement marker already visible: {expected!r}")
    resized_ns = None
    if size:
        term.resize(*size)
        resized_ns = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
    started = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
    trigger()
    sent = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
    deadline = time.monotonic() + 5
    chunks = 0
    while time.monotonic() < deadline:
        try:
            chunk = term.child.read_nonblocking(size=65536, timeout=0.1)
            observed = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
        except pexpect.TIMEOUT:
            continue
        chunks += 1
        term.frame += 1
        term.raw.write(chunk)
        term.render(output=term.utf8.decode(chunk))
        decoded = time.clock_gettime_ns(time.CLOCK_MONOTONIC)
        if expected in term.screen:
            return {"trigger_start_ns": started, "trigger_end_ns": sent, "observed_chunk_ns": observed,
                    "decoded_ns": decoded, "resize_end_ns": resized_ns, "chunks": chunks,
                    "tty_rows": term.size[0], "tty_cols": term.size[1]}
    term.capture("measurement-timeout")
    raise RuntimeError(f"terminal did not paint marker {expected!r}")


@contextmanager
def active_stream(port, session, term):
    call(port, f"/api/session/{session}/prompt", "POST", {"text": PROMPT})
    try:
        term.wait("first streamed model text", lambda: any(
            line.strip().startswith("scripted ") for line in term.screen.splitlines()
        ))
        if session not in call(port, "/api/session/active")["data"]:
            raise RuntimeError("stream completed before sampling")
        yield
        if session not in call(port, "/api/session/active")["data"]:
            raise RuntimeError("stream completed before the active samples finished")
    finally:
        call(port, f"/api/session/{session}/interrupt", "POST")


def record(output, samples, row):
    samples.append(row)
    with (output / "samples.jsonl").open("a") as log:
        log.write(json.dumps(row) + "\n")


def composer_samples(target, term, port, session, count, output, samples):
    state = DRAFT
    index = 0
    term.send(state.encode())
    term.wait("draft set in the composer", lambda: state.strip() in term.screen)
    modes = ("idle", "streaming", "streaming_resize")

    def sample_mode(mode):
        nonlocal index, state
        for i in range(count):
            key = KEYS[index % len(KEYS)]
            index += 1
            state += key
            size = RESIZE_SIZES[(i + 1) % len(RESIZE_SIZES)] if mode == "streaming_resize" else None
            measurement = observed_paint(term, lambda: term.child.send(key.encode()), state, size)
            record(output, samples, {
                "target": target, "metric": "key_to_paint", "mode": mode, "index": i, "key": key,
                "latency_ms": (measurement["observed_chunk_ns"] - measurement["trigger_start_ns"]) / 1e6,
                **measurement,
            })

    sample_mode(modes[0])
    with active_stream(port, session, term):
        for mode in modes[1:]:
            sample_mode(mode)
    term.capture("composer-after-samples")


def read_source_timestamp(path, marker):
    deadline = time.monotonic() + 2
    while time.monotonic() < deadline:
        for line in path.read_text().splitlines():
            try:
                row = json.loads(line)
            except json.JSONDecodeError:
                continue
            if row["marker"] == marker:
                return row
        time.sleep(0.002)
    raise RuntimeError(f"missing PTY source write timestamp for {marker}")


def open_standard_pty(term, port, directory):
    term.send(b"\x18`")
    term.wait("standard native shell attached", lambda: "terminal ⌨" in term.screen and "connecting" not in term.screen)
    scope = urlencode({"location[directory]": str(directory)})
    [shell] = call(port, f"/api/pty?{scope}")["data"]
    if shell["status"] != "running":
        raise RuntimeError("PTY is not running")
    return f"/api/pty/{shell['id']}?{scope}"


def open_persistent_pty(target, term, port, directory, session):
    if target == "released":
        # The stock TUI registers its binding after checking terminal support.
        deadline = time.monotonic() + 1
        while time.monotonic() < deadline:
            term.read()
        term.send(b"\x18")
        time.sleep(0.08)
        term.send(b"t")
        shown = "fixture>"
    else:
        term.send(b"/persistent-terminal\r")
        shown = "persistent terminal · controller"
    term.wait("persistent terminal attached", lambda: shown in term.screen)
    [shell] = call(port, f"/api/experimental/session/{session}/terminal")["data"]
    if shell["status"] != "running" or shell["sessionID"] != session or shell["cwd"] != str(directory):
        raise RuntimeError("Persistent PTY is not running in the selected session workspace")
    return f"/api/experimental/persistent-pty/{shell['id']}"


def pty_samples(target, term, port, directory, session, count, output, samples, transport):
    route = (open_persistent_pty(target, term, port, directory, session) if transport == "persistent"
             else open_standard_pty(term, port, directory))
    source = directory / f"latency-{target}-pty.py"
    trigger = directory / f"latency-{target}-pty.trigger"
    clock_trace = directory / f"latency-{target}-pty-clock.jsonl"
    source.write_text(PTY_HELPER)
    os.mkfifo(trigger)
    trigger_fd = os.open(trigger, os.O_RDWR | os.O_NONBLOCK)
    command = shlex.join([sys.executable, str(source), str(trigger), str(clock_trace)]).encode() + b"\r"

    def sample_mode(mode):
        for i in range(count):
            marker = f"{mode}-{i:02d}"
            text = f"PTY-CAL {marker}"
            size = RESIZE_SIZES[(i + 1) % len(RESIZE_SIZES)] if mode == "streaming_resize" else None
            measurement = observed_paint(term, lambda: os.write(trigger_fd, (marker + "\n").encode()), text, size)
            timestamp = read_source_timestamp(clock_trace, marker)
            if not measurement["trigger_start_ns"] <= timestamp["write_start_ns"] <= measurement["observed_chunk_ns"]:
                raise RuntimeError(f"invalid common-clock PTY observation: {timestamp}, {measurement}")
            record(output, samples, {
                "target": target, "metric": "pty_output_to_paint", "transport": transport, "mode": mode, "index": i,
                "latency_ms": (measurement["observed_chunk_ns"] - timestamp["write_start_ns"]) / 1e6,
                **measurement, **timestamp,
            })

    try:
        term.send(command)
        term.wait("PTY latency source listening", lambda: "PTY-CAL READY" in term.screen)
        sample_mode(MODES[0])
        with active_stream(port, session, term):
            for mode in MODES[1:]:
                sample_mode(mode)
        term.capture("pty-after-samples")
    finally:
        os.write(trigger_fd, b"stop\n")
        os.close(trigger_fd)
        if clock_trace.is_file():
            trace_output = term.output if transport == "persistent" else output
            (trace_output / "pty-source.jsonl").write_bytes(clock_trace.read_bytes())
        call(port, route, "DELETE", wanted=204)


def summarize(samples):
    groups = {}
    for row in samples:
        key = "/".join((row["target"], row["metric"], row["mode"]))
        groups.setdefault(key, []).append(row["latency_ms"])

    def percentile(values, p):
        index = (len(values) - 1) * p
        lo = int(index)
        hi = min(lo + 1, len(values) - 1)
        return round(values[lo] + (values[hi] - values[lo]) * (index - lo), 3)

    return {
        key: {"n": len(values), "p50_ms": percentile(sorted(values), 0.5),
              "p95_ms": percentile(sorted(values), 0.95), "min_ms": round(min(values), 3),
              "max_ms": round(max(values), 3)}
        for key, values in groups.items()
    }


def seed_startup_history(port, directory, session):
    scope = urlencode({"location[directory]": str(directory)})
    location = call(port, f"/api/location?{scope}")
    fixture = load.seed_transcript(location["project"]["id"], str(directory))
    examples = fixture["messages"][:2]
    model = {"providerID": "fixture", "id": "scripted"}
    fixture["messages"] = []
    for index in range(24):
        message = deepcopy(examples[index % 2])
        timestamp = fixture["info"]["time"]["created"] + index + 1
        message.update(id=f"msg_{session}_{index:02d}", time={"created": timestamp})
        text = f"Seeded calibration transcript row {index + 1:02d}"
        if message["type"] == "assistant":
            message["time"]["completed"] = timestamp
            message["model"] = model
            message["content"] = [{"type": "text", "text": STARTUP_MARKER if index == 23 else text}]
        else:
            message["text"] = text
        fixture["messages"].append(message)
    fixture["info"].update(id=session, title="TUI performance fixture", model=model)
    fixture["info"]["time"]["updated"] = fixture["messages"][-1]["time"]["created"]
    imported = call(port, "/api/experimental/session/import", "POST", fixture)["data"]
    if imported["id"] != session:
        raise RuntimeError("startup transcript import changed the session ID")


def sample_client_resources(term, sampler, name, resize=False):
    pid = term.child.pid
    if os.getpgid(pid) != pid:
        raise RuntimeError("TUI is not the leader of its own process group")
    artifact = term.output / f"{name}-resources.json"
    resize_count = 0
    with artifact.open("w") as output, subprocess.Popen(
        [sampler, "-pid", str(pid), "-duration", f"{RESOURCE_WINDOW_SECONDS}s"],
        stdout=output, stderr=subprocess.PIPE, text=True,
    ) as process:
        # Start resizing after the first process inventory. Keep draining the
        # PTY throughout so writes never block on the measurement driver.
        resize_due = time.monotonic() + 0.25
        while process.poll() is None:
            if resize and resize_count < RESOURCE_RESIZE_COUNT and time.monotonic() >= resize_due:
                term.resize(*RESIZE_SIZES[(resize_count + 1) % len(RESIZE_SIZES)])
                resize_count += 1
                resize_due += 0.10
            term.read()
        _, diagnostic = process.communicate()
    if process.returncode:
        raise RuntimeError(f"client process sampling failed: {diagnostic.strip()}")
    if resize and resize_count != RESOURCE_RESIZE_COUNT:
        raise RuntimeError(f"only {resize_count} of {RESOURCE_RESIZE_COUNT} resizes were applied")
    observed = json.loads(artifact.read_text())
    observed.pop("samples")
    return {**observed, "resizes": resize_count, "raw_report": str(artifact.relative_to(term.output.parent))}


def resource_journeys(output, directory, opcode, upstream, decoder, sampler, port, config, order, report):
    clients = [("opcode", opcode), ("released", upstream)]
    if order == "released-first":
        clients.reverse()
    observations = report["client_resources"] = {}
    for target, executable in clients:
        session = f"ses_client_resources_{target}"
        seed_startup_history(port, directory, session)
        with terminal(output / f"{target}-resources", directory, executable, decoder, port, session,
                      target == "released", config, animate=True) as term:
            ready = observed_paint(term, lambda: None, STARTUP_MARKER)
            startup_ms = (ready["observed_chunk_ns"] - term.launched_ns) / 1e6
            term.record("seeded-history-ready", launch_ns=term.launched_ns, **ready)
            term.capture("seeded-history")
            idle = sample_client_resources(term, sampler, "idle")
            with active_stream(port, session, term):
                active = sample_client_resources(term, sampler, "streaming-resize", resize=True)
            observations[target] = {"startup_ms": startup_ms, "idle": idle, "streaming_resize": active}
        (output / "latency.json").write_text(json.dumps(report, indent=2) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="OpenCode 2.4.5 archive from the pinned manifest")
    parser.add_argument("opcode_tui", type=Path)
    parser.add_argument("output", type=Path, help="new evidence directory")
    parser.add_argument("--samples", type=int, default=8, help="samples per metric and condition")
    parser.add_argument("--pty-transport", choices=("standard", "persistent"), default="standard",
                        help="measure Opcode standard PTY or compare persistent PTY in both clients")
    parser.add_argument("--order", choices=("opcode-first", "released-first"), default="opcode-first",
                        help="client order for matched conditions")
    parser.add_argument("--candidate", type=Path, help="local daemon executable for both clients to attach to")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for --candidate")
    parser.add_argument("--resources-only", action="store_true",
                        help="measure seeded-history startup and client process trees without sampling key latency")
    args = parser.parse_args()
    if (args.candidate is None) != (args.candidate_config is None):
        parser.error("--candidate and --candidate-config must be provided together")
    if not 1 <= args.samples <= 10:
        parser.error("sample count must be between 1 and 10")
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=False)
    oracle = json.loads((load.ROOT / "oracles.json").read_bytes())[load.ORACLE]
    arch = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
    host = f"{platform.system().lower()}-{arch}"
    metadata = oracle["archives"].get(host)
    if metadata is None:
        parser.error(f"no release archive pinned for {host}")
    archive_digest = load.sha256(args.archive)
    if archive_digest != metadata["sha256"]:
        parser.error("upstream client requires the checksum-pinned release archive")
    opcode = args.opcode_tui.resolve(strict=True)
    samples = []
    report = {
        "oracle": load.ORACLE, "oracle_commit": oracle["commit"], "host": platform.platform(),
        "arch": arch, "clock": "CLOCK_MONOTONIC via clock_gettime_ns in the driver and source child",
        "clock_resolution_seconds": time.clock_getres(time.CLOCK_MONOTONIC),
        "python": platform.python_version(), "pexpect": pexpect.__version__,
        "archive_sha256": archive_digest, "opcode_tui_sha256": load.sha256(opcode),
        "samples_per_condition": args.samples, "scripted_chunk_delays_ms": CHUNK_DELAYS_MS,
        "resize_dimensions_rows_cols": RESIZE_SIZES, "pty_transport": args.pty_transport,
        "client_order": args.order, "errors": {},
        "limitations": [
            "Paint is the first decoded screen containing the marker. The end timestamp is the read of its completing tty chunk, before decoding. No physical display or compositor was measured.",
            "Input time starts just before a pexpect tty write with no artificial delay. PTY time starts just before the producer's os.write on the same host. Driver scheduling, chunk coalescing, loopback, emulator and fixture effects remain.",
            "The resize sample fires right after changing the tty size. It includes overlap with resize processing, not the duration of an isolated resize storm.",
            "Each target ran once in fixed sequence. Small within-run samples are descriptive, not independent estimates or gate evidence.",
            "Composer and PTY journeys share the same selected V2 daemon and paced output.",
            "The standard PTY lane measures Opcode. The persistent PTY lane measures both clients using the same transport.",
        ],
    }

    def prepare(directory, env):
        env.update(SHELL="/bin/sh", PS1="fixture> ")
        return directory

    with tempfile.TemporaryDirectory(prefix="opcode42-native-v2-latency-") as tmp:
        state = Path(tmp).resolve()
        try:
            daemon = load.select_daemon(args.candidate or args.archive, args.candidate_config, state)
        except (ValueError, OSError) as error:
            parser.error(str(error))
        binary = daemon.binary if args.candidate is None else load.install_binary(args.archive, metadata, state)
        report.update(daemon.evidence())
        decoder = state / "terminal-screen"
        subprocess.run(["go", "build", "-o", decoder, "./tools/tui-shots/terminal-screen"], cwd=REPO, check=True)
        report["release_executable_sha256"] = load.sha256(binary)
        report["decoder_sha256"] = load.sha256(decoder)
        sampler = state / "tui-process-sample"
        if args.resources_only:
            subprocess.run(["go", "build", "-tags", "bench", "-o", sampler, "./bench/cmd/tui-process-sample"],
                           cwd=REPO, check=True)
            report["process_sampler_sha256"] = load.sha256(sampler)
            report["profile"] = "client resources and seeded-history startup"
            report["resource_window_seconds"] = RESOURCE_WINDOW_SECONDS
            report["limitations"] = [
                "Startup starts before launching the client in a fresh profile and ends at the first tty chunk with the seeded history marker.",
                "Both clients share one daemon and paced model, using their default animation behavior.",
                "CPU and RSS count the sampled client process tree and exclude the daemon, its PTY helper, the driver, and the renderer.",
                "Snapshot CPU is a lower bound for short-lived descendants. RSS sums sampled resident memory and can include shared pages.",
            ]
        workload = json.loads(v2_scripted_model.WORKLOAD.read_bytes())
        workload["script"]["chunks"] = (
            [{"delta": {"content": "scripted "}}] +
            [{"delta": {"content": "."}} for _ in CHUNK_DELAYS_MS[1:-1]] +
            [{"delta": {"content": " turn complete"}}]
        )
        fixture = state / "paced-workload.json"
        fixture.write_text(json.dumps(workload))
        v2_scripted_model.WORKLOAD = fixture
        report["paced_workload_sha256"] = load.sha256(fixture)
        with v2_scripted_model.scripted_model(state / "provider", output / "provider.log", chunk_delays_ms=CHUNK_DELAYS_MS) as config:
            with load.server(daemon.binary, daemon.settings, state / "daemon", output / "daemon.log",
                             "TUI local latency pilot", model_config=config, prepare=prepare) as (port, directory, _):
                if args.resources_only:
                    resource_journeys(output, directory, opcode, binary, decoder, sampler, port, config, args.order, report)
                    print(output)
                    return
                journeys = [("opcode", opcode, False), ("opcode", opcode, True), ("released", binary, False)]
                if args.pty_transport == "persistent":
                    journeys.append(("released", binary, True))
                if args.order == "released-first":
                    journeys.sort(key=lambda journey: journey[0] != "released")
                for target, executable, is_pty in journeys:
                    surface = "pty" if is_pty else "composer"
                    name = f"{target}-{surface}"
                    title, session = f"Latency {target} {surface}", "ses_" + name.replace("-", "_")
                    load.create_session(port, directory, session, title)
                    journey_samples = []
                    try:
                        with terminal(output / name, directory, executable, decoder, port, session,
                                      target == "released", config) as term:
                            term.wait("session title rendered", lambda: title in term.screen)
                            if is_pty:
                                pty_samples(target, term, port, directory, session, args.samples,
                                            output, journey_samples, args.pty_transport)
                            else:
                                composer_samples(target, term, port, session, args.samples, output, journey_samples)
                    except (RuntimeError, pexpect.ExceptionPexpect) as error:
                        report["errors"][name] = str(error)
                    else:
                        samples.extend(journey_samples)
                    finally:
                        report["summary"] = summarize(samples)
                        (output / "latency.json").write_text(json.dumps(report, indent=2) + "\n")
    print(output)
    if report["errors"]:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
