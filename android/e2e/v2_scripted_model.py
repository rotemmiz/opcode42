"""Provide a paced benchmark model to the Android OpenCode V2 fixture."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import select
import subprocess


ROOT = Path(__file__).resolve().parents[2]
WORKLOAD = ROOT / "bench" / "workloads" / "streamed-text.v1.json"


@contextmanager
def scripted_model(state, log, *, chunk_delays_ms=(350, 1500, 1500), image_sha256=None, workload_file=None):
    """Run a loopback provider and yield its V2 OPENCODE_CONFIG_CONTENT object."""
    state = Path(state).resolve()
    state.mkdir(parents=True, exist_ok=True)
    binary = state / "scripted-model"
    source = Path(workload_file) if workload_file is not None else WORKLOAD
    workload_path = state / source.name
    workload = json.loads(source.read_bytes())
    script = workload["script"]
    chunks = script["chunks"]
    if len(chunk_delays_ms) != len(chunks):
        raise ValueError("Provide one delay per scripted model chunk")
    for chunk, delay in zip(chunks, chunk_delays_ms):
        chunk["delay_ms"] = delay
    if image_sha256 is not None:
        workload["required_image_sha256"] = image_sha256
    workload_path.write_text(json.dumps(workload) + "\n", encoding="utf-8")

    with Path(log).open("wb") as output:
        # Both benchmark packages use only the standard library and local source.
        build_env = {**os.environ, "GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local"}
        build = subprocess.run(
            ["go", "build", "-buildvcs=false", "-o", str(binary), "./bench/cmd/scripted-model"],
            cwd=ROOT, env=build_env, stdout=output, stderr=subprocess.STDOUT,
        )
        if build.returncode != 0:
            raise RuntimeError(f"Failed to build the scripted model. See {log}.")
        provider = subprocess.Popen(
            [str(binary), "--workload", str(workload_path), "--port", "0"],
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=output, text=True,
        )
        try:
            ready, _, _ = select.select([provider.stdout], [], [], 10)
            base_url = provider.stdout.readline().strip() if ready else ""
            if re.fullmatch(r"http://127\.0\.0\.1:[1-9][0-9]{0,4}/v1", base_url) is None:
                raise RuntimeError(f"Scripted model did not report a loopback URL. See {log}.")
            provider_id, model_id = workload["provider_id"], script["model"]
            yield {
                "model": f"{provider_id}/{model_id}",
                "providers": {provider_id: {
                    "package": "@opencode/ai/providers/openai-compatible",
                    "settings": {"baseURL": base_url, "apiKey": "loopback-fixture"},
                    "models": {model_id: {
                        "name": "Scripted",
                        "capabilities": {
                            "tools": True,
                            "input": ["text", "image"] if image_sha256 is not None else ["text"],
                            "output": ["text"],
                        },
                        "limit": {"context": 32768, "output": 4096},
                    }},
                }},
            }
        finally:
            if provider.poll() is None:
                provider.terminate()
                try:
                    provider.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    provider.kill()
                    provider.wait()
            provider.stdout.close()
