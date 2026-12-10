#!/usr/bin/env python3
"""Aggregate balanced client comparisons captured against one pinned backend."""

import argparse
from collections import Counter
import hashlib
import json
from pathlib import Path
import statistics
import sys

REPO = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO / "bench"))
from compare_v2_session_events import median_ratio_interval


def resources(report, role):
    observed = report["client_resources"][role]
    idle = observed["idle"]
    active = observed["streaming_resize"]
    if idle["resizes"] != 0 or active["resizes"] != 12:
        raise ValueError(f"unmatched resize schedule for {role}")
    window = report["resource_window_seconds"] * 1000
    if not (window <= idle["wall_ms"] <= window + 100 and window <= active["wall_ms"] <= window + 100):
        raise ValueError(f"unexpected resource measurement window for {role}")
    return {
        "startup_ms": observed["startup_ms"],
        "idle_cpu_ms": idle["cpu_seconds_observed"] * 1000,
        "idle_rss_mib": idle["median_rss_kib"] / 1024,
        "streaming_resize_cpu_ms": active["cpu_seconds_observed"] * 1000,
        "streaming_resize_rss_mib": active["median_rss_kib"] / 1024,
        "streaming_resize_peak_rss_mib": active["peak_rss_kib"] / 1024,
    }


def latency(report, role):
    if report["pty_transport"] != "persistent":
        raise ValueError("both clients must use persistent PTY for a paired input comparison")
    results = {}
    for metric in ("key_to_paint", "pty_output_to_paint"):
        for mode in ("idle", "streaming", "streaming_resize"):
            group = report["summary"][f"{role}/{metric}/{mode}"]
            if group["n"] != report["samples_per_condition"]:
                raise ValueError(f"incomplete samples for {role}/{metric}/{mode}")
            results[f"{metric}/{mode}/p95_ms"] = group["p95_ms"]
    return results


def compare(paths):
    parsers = {"latency": latency, "client resources and seeded-history startup": resources}
    provenance = ("oracle", "host", "archive_sha256", "release_executable_sha256", "opcode_tui_sha256",
                  "binary_sha256", "decoder_sha256", "paced_workload_sha256", "scripted_chunk_delays_ms",
                  "resize_dimensions_rows_cols")
    baseline = None
    pairs = []
    digests = set()
    for path in paths:
        contents = path.read_bytes()
        digest = hashlib.sha256(contents).hexdigest()
        if digest in digests:
            raise ValueError(f"{path}: same report supplied twice")
        digests.add(digest)
        report = json.loads(contents)
        profile = report.get("profile", "latency")
        measurements = {field: report[field] for field in provenance}
        settings = {
            **measurements, "profile": profile, "process_sampler_sha256": report.get("process_sampler_sha256"),
            "resource_window_seconds": report.get("resource_window_seconds"),
            "samples_per_condition": report["samples_per_condition"],
        }
        if report["errors"] or (baseline is not None and settings != baseline):
            raise ValueError(f"{path}: a journey failed or the workload or binary changed")
        baseline = settings
        parse = parsers[profile]
        pairs.append({"report": str(path), "sha256": digest, "order": report["client_order"],
                      "opcode": parse(report, "opcode"), "released": parse(report, "released")})
    orders = Counter(pair["order"] for pair in pairs)
    if orders["opcode-first"] != orders["released-first"] or len(orders) != 2:
        raise ValueError("supply equal numbers of Opcode-first and released-first pairs")
    metrics = {}
    for metric in pairs[0]["opcode"]:
        row = {role: statistics.median(pair[role][metric] for pair in pairs) for role in ("opcode", "released")}
        if all(pair["released"][metric] > 0 for pair in pairs):
            ratios = [pair["opcode"][metric] / pair["released"][metric] for pair in pairs]
            row["median_paired_ratio"] = statistics.median(ratios)
            if len(ratios) >= 10:
                row["median_paired_ratio_interval"] = median_ratio_interval(ratios)
        metrics[metric] = row
    return {**baseline, "pairs": len(pairs), "order_counts": dict(orders), "metrics": metrics, "reports": pairs}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("reports", nargs="+", type=Path)
    args = parser.parse_args()
    try:
        print(json.dumps(compare(args.reports), indent=2))
    except (KeyError, OSError, TypeError, ValueError) as error:
        parser.exit(1, f"TUI comparison failed: {error}\n")
