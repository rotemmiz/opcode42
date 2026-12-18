#!/usr/bin/env python3
"""Extract the native media, decision, and voice catalog from OpenCode 2.4.5."""

import argparse
import base64
import gzip
import hashlib
import json
import mmap
from pathlib import Path
import re

SNAPSHOT_SHA256 = "84218d33aacf0f589e872e5854b55f2b27b7a9da71bc7b1ff3bc64023f5f612f"
RELEASE_CATALOG_SHA256 = "211422fa613f83590b8dfea1157fa6e32fc172cf61035bc18f70901eb699815f"
TARGET = Path(__file__).resolve().parents[2] / "internal/v2provider/media_catalog.json"


def release_voices(binary):
    # The official release refreshes models.dev before compiling its bundled catalog.
    with binary.open("rb") as stream, mmap.mmap(stream.fileno(), 0, access=mmap.ACCESS_READ) as executable:
        for match in re.finditer(rb"H4sI[A-Za-z0-9+/=]{200000,}", executable):
            packed = base64.b64decode(match[0])
            if hashlib.sha256(packed).hexdigest() == RELEASE_CATALOG_SHA256:
                catalog = json.loads(gzip.decompress(packed))
                break
        else:
            raise ValueError("Could not find the OpenCode 2.4.5 release catalog")
    voices = {}
    for row in catalog:
        provider = row["info"]
        if provider["id"] not in ("openai", "opencode", "xai", "google"):
            continue
        roots = {model["id"]: model.get("settings", {}).get("baseURL") for model in row["models"]}
        root = provider.get("settings", {}).get("baseURL", "")
        voices[provider["id"]] = [{**voice, "baseURL": roots.get(voice["id"]) or root}
                                  for voice in row["voices"]]
    return voices


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("snapshot", type=Path, help="packages/core/src/models-dev/snapshot.txt from OpenCode 2.4.5")
    parser.add_argument("--release-binary", type=Path, required=True, help="extracted OpenCode 2.4.5 executable")
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    raw = args.snapshot.read_bytes()
    if hashlib.sha256(raw).hexdigest() != SNAPSHOT_SHA256:
        parser.error("snapshot differs from OpenCode 2.4.5")
    try:
        release = release_voices(args.release_binary)
    except (OSError, ValueError) as error:
        parser.error(str(error))
    providers = {}
    for provider_id, provider in sorted(json.loads(raw).items()):
        if provider_id in ("azure-cognitive-services", "google-vertex-anthropic"):
            continue
        voices = release.get(provider_id, [])
        models = {}
        for model_id, model in sorted(provider.get("models", {}).items()):
            kind = model.get("type")
            if kind not in ("decision", "image", "video") or model.get("status") == "deprecated":
                continue
            eligible = {key: api for key, api in model.get("api", {}).items()
                        if (api.get("sdk", {}).get("opencodeai") or "").endswith(f"/{kind}s")}
            if not eligible:
                continue
            api = eligible.get(model.get("recommended_api")) or next(iter(eligible.values()))
            entry = {"type": kind, "package": api["sdk"]["opencodeai"], "name": model["name"]}
            for key in ("family", "release_date", "limit", "modalities"):
                if value := model.get(key):
                    entry[key] = value
            if base_url := api.get("base_url"):
                entry["baseURL"] = base_url
            if media_input := api.get("compatibility", {}).get("media_input"):
                entry["mediaInput"] = media_input
            models[model_id] = entry
        if models or voices:
            providers[provider_id] = {"name": provider["name"], "env": provider.get("env", []),
                                      "models": models, "voices": voices}
    entries = []
    for provider, item in providers.items():
        models = ",\n".join(
            f"      {json.dumps(model)}: {json.dumps(route, ensure_ascii=False, separators=(',', ':'))}"
            for model, route in item["models"].items()
        )
        voices = ""
        if item["voices"]:
            rows = ",\n".join(f"      {json.dumps(voice, ensure_ascii=False, separators=(',', ':'))}"
                              for voice in item["voices"])
            voices = f'    "voices": [\n{rows}\n    ],\n'
        entries.append(f'  {json.dumps(provider)}: {{\n'
                       f'    "name": {json.dumps(item["name"], ensure_ascii=False)},\n'
                       f'    "env": {json.dumps(item["env"])},\n'
                       f'{voices}    "models": {{\n{models}\n    }}\n  }}')
    data = "{\n" + ",\n".join(entries) + "\n}\n"
    if args.check:
        if TARGET.read_text() != data:
            parser.error("generated media catalog is stale")
    else:
        TARGET.write_text(data)


if __name__ == "__main__":
    main()
