#!/usr/bin/env python3
"""Compare verified, explicitly paired OpenCode V2 session/event pilot reports."""

import argparse
from collections import Counter, defaultdict
import hashlib
import json
import math
from pathlib import Path
import re
import statistics
import sys

ROOT = Path(__file__).resolve().parents[1]
ORACLES = ROOT / "conformance/rewrite/oracles.json"
DEFAULT_WORKLOAD = ROOT / "bench/workloads/session-events-history-pilot.v1.json"
ORACLE = "v2.4.5"
REQUESTS = (
    ("create", 200), ("list", 200), ("page", 200), ("update", 204),
    ("verify_update", 200), ("delete", 204), ("verify_delete", 404),
)
EVENTS = ("session.created", "session.renamed", "session.deleted")
EVENT_REQUEST_INDEX = dict(zip(EVENTS, (0, 3, 5)))
METRICS = (
    "job_p50_ms", "job_p95_ms", "job_p99_ms", "cpu_ms_per_job",
    "median_active_rss_mib", "peak_sampled_rss_mib",
)


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def sha256(raw):
    return hashlib.sha256(raw).hexdigest()


def number(value):
    require(type(value) in (int, float) and math.isfinite(value) and value >= 0,
            "expected a finite nonnegative measurement")
    return value


def natural(value):
    require(type(value) is int and value >= 0, "expected a nonnegative count")
    return value


def percentile(values, fraction):
    """Use the same linear interpolation as bench/harness.go."""
    ordered = sorted(values)
    index = fraction * (len(ordered) - 1)
    lower, upper = math.floor(index), math.ceil(index)
    return ordered[lower] + (index - lower) * (ordered[upper] - ordered[lower])


def verify_requests(run, workload):
    expected_jobs = workload["jobs"]
    jobs = {job["session_id"]: job for job in run["jobs"]}
    require(len(jobs) == len(run["jobs"]) == run["completed_jobs"] == expected_jobs,
            "scheduled jobs did not all complete under distinct IDs")
    require(set(jobs) == {f"ses_pilot_job_{i:04d}" for i in range(expected_jobs)},
            "unexpected scheduled session IDs")

    latencies = []
    first = number(jobs["ses_pilot_job_0000"]["scheduled_ms"])
    for index, session in enumerate(sorted(jobs)):
        job = jobs[session]
        requests = job["requests"]
        require(not job.get("error") and tuple((r["operation"], r["status"]) for r in requests) == REQUESTS,
                "a job has an error or unexpected request sequence")
        scheduled = end = number(job["scheduled_ms"])
        require(math.isclose(scheduled, first + index * workload["interval_ms"], rel_tol=0, abs_tol=1e-8),
                "scheduled arrivals do not match the workload interval")
        for request in requests:
            start, finish = number(request["start_ms"]), number(request["end_ms"])
            require(end <= start <= finish, "job request timings are not ordered")
            end = finish
        latencies.append(end - scheduled)

    readers = run["readers"]
    require(len(readers) == run["subscribers"], "missing readers")
    canonical_ids = {}
    for index, reader in enumerate(readers):
        seen = defaultdict(list)
        event_ids = set()
        require(len(reader["events"]) == len(jobs) * len(EVENTS), "missing or extra reader events")
        handshake = number(reader["handshake_ms"])
        for event in reader["events"]:
            session, kind, event_id = event["session_id"], event["type"], event["id"]
            require(session in jobs and kind in EVENTS, "unexpected reader event")
            start = jobs[session]["requests"][EVENT_REQUEST_INDEX[kind]]["start_ms"]
            delivery = number(event["read_ms"])
            require(delivery >= handshake and math.isclose(number(event["request_to_delivery_ms"]),
                    delivery - start, abs_tol=1e-8), "inconsistent reader timing")
            require(isinstance(event_id, str) and event_id and event_id not in event_ids,
                    "missing or duplicate event identity")
            event_ids.add(event_id)
            seen[session].append(kind)
            if kind == "session.renamed":
                require(event["title"] == f"pilot job {session} renamed", "unexpected rename event title")
            if index == 0:
                canonical_ids[session, kind] = event_id
            else:
                require(canonical_ids.get((session, kind)) == event_id, "readers disagree on event identity")
        require(set(seen) == set(jobs) and all(tuple(kinds) == EVENTS for kinds in seen.values()),
                "reader did not observe every session lifecycle in order")
    return latencies


def verify_history(history, workload):
    if "history" not in workload:
        require(history is None, "unexpected history phase")
        return None, None
    seeds = {seed["session_id"]: seed for seed in history["seeds"]}
    tiers = {tier["name"]: tier for tier in workload["history"]["tiers"]}
    require(len(seeds) == len(history["seeds"])
            and Counter(seed["tier"] for seed in seeds.values()) == {name: tier["sessions"] for name, tier in tiers.items()},
            "unexpected seeded history distribution")
    require(all(re.fullmatch(r"[0-9a-f]{64}", seed["corpus_sha256"])
                and seed["messages"] == 2 * tiers[seed["tier"]]["message_pairs"] for seed in seeds.values()),
            "unexpected history message count or missing corpus digest")
    passes = workload["history"]["passes"]
    size = workload["history"]["page_size"]
    jobs = {(job["pass"], job["session_id"]): job for job in history["jobs"]}
    require(len(jobs) == len(history["jobs"]) == history["completed_jobs"]
            and set(jobs) == {(p, seed) for p in range(1, passes + 1) for seed in seeds},
            "incomplete or duplicate history jobs")
    signatures = {}
    page_count = messages = body_bytes = 0
    for (pass_index, session), job in jobs.items():
        pages = job["pages"]
        remaining = seeds[session]["messages"]
        required_pages = min(math.ceil(remaining / size), workload["history"]["max_pages"])
        require(not job.get("error") and job["tier"] == seeds[session]["tier"] and len(pages) == required_pages,
                "history job error, tier mismatch, or invalid page count")
        signature = []
        for ordinal, page in enumerate(pages, 1):
            wanted = min(size, remaining)
            remaining -= wanted
            require(page["page"] == ordinal and page["status"] == 200 and page["first_message_id"]
                    and page["last_message_id"] and page["messages"] == wanted
                    and (remaining == 0 or page["has_next_cursor"]), "unexpected history page")
            # A final cursor does not change the timed request sequence.
            signature.append(tuple(page[key] for key in
                ("page", "status", "messages", "first_message_id", "last_message_id")))
            messages += page["messages"]
            body_bytes += natural(page["body_bytes"])
        page_count += len(pages)
        signatures[pass_index, session] = signature
    require((page_count, messages, body_bytes) == (history["completed_pages"], history["messages"],
            history["body_bytes"]), "history report totals disagree with its pages")
    audit = history["untimed_corpus_audit"]
    full_pages = sum(math.ceil(seed["messages"] / size) for seed in seeds.values())
    require(audit["sessions"] == len(seeds) and audit["messages"] == sum(seed["messages"] for seed in seeds.values())
            and full_pages <= natural(audit["pages"]) <= full_pages + len(seeds) and natural(audit["body_bytes"]) > 0,
            "incomplete untimed history corpus audit")
    # Import rows include the randomly named project directory. Keep the
    # byte counts separate from the deterministic content and page coverage.
    corpora = {session: {key: seed[key] for key in
               ("tier", "messages", "completed_tools", "text_bytes", "corpus_sha256")}
               for session, seed in seeds.items()}
    return (corpora, signatures, audit["messages"]), {
        "import_request_bytes": sum(natural(seed["import_request_body_bytes"]) for seed in seeds.values()),
        "timed_body_bytes": body_bytes, "audit_body_bytes": audit["body_bytes"], "audit_pages": audit["pages"],
    }


def verify_accounting(phase, accounting):
    samples = phase["samples"]
    times = [number(sample["at_ms"]) for sample in samples]
    require(len(times) >= 2 and all(prev < cur for prev, cur in zip(times, times[1:])),
            "missing or unordered process samples")
    require(accounting["driver_and_provider"] == "outside the daemon process group and cgroup",
            "unverified benchmark driver exclusion")
    rss = [sum(natural(p["rss_kib"]) for p in sample["processes"]) for sample in samples]
    require(all(value > 0 for value in rss), "process samples do not contain resident daemon memory")
    backend = accounting["backend"]
    if backend == "linux-cgroup-v2":
        require(not accounting.get("fallback_reason"), "cgroup accounting includes a fallback")
        counters = ("usage_usec", "user_usec", "system_usec")
        totals = []
        for name in counters:
            values = [natural(sample["cgroup_v2"][name]) for sample in samples]
            require(values == sorted(values), "cgroup CPU counters moved backwards")
            totals.append((values[-1] - values[0]) / 1e6)
        cpu, user, system = totals
        require(math.isclose(user, number(phase["cpu_user_seconds"]), abs_tol=1e-9)
                and math.isclose(system, number(phase["cpu_system_seconds"]), abs_tol=1e-9),
                "cgroup user/system CPU disagrees with raw counters")
    else:
        require(backend == "process-tree-snapshot" and all("cgroup_v2" not in sample for sample in samples),
                "unrecognized or mixed resource accounting")
        cumulative = [number(sample["attributed_cpu_seconds_cumulative"]) for sample in samples]
        cpu = max(cumulative) - cumulative[0]

    median_rss, peak_rss = statistics.median(rss), max(rss)
    require(cpu > 0 and math.isclose(cpu, number(phase["cpu_seconds_observed"]), abs_tol=1e-9)
            and median_rss == number(phase["median_rss_kib"]) and peak_rss == number(phase["peak_rss_kib"]),
            "resource counters do not reproduce the active CPU and RSS summary")
    return cpu, median_rss / 1024, peak_rss / 1024


def verify_report(report, workload, workload_digest, oracle, *, reference):
    require(report["workload"] == workload and report["workload_sha256"] == workload_digest,
            "workload settings or digest differ from the specified manifest")
    machine, daemon, provenance = report["machine"], report["daemon"], report["oracle"]
    arch = {"amd64": "x64"}.get(machine["arch"], machine["arch"])
    platform = f'{machine["os"]}-{arch}'
    require(machine.get("hostname") and machine.get("go_version") and natural(machine["num_cpu"]) > 0,
            "missing measured host or Go toolchain identity")
    require(platform in oracle["archives"] and provenance["platform"] == platform
            and provenance["tag"] == ORACLE and provenance["commit"] == oracle["commit"]
            and provenance["schema_sha256"] == oracle["openapi"]["sha256"], "unexpected oracle provenance")
    require(daemon["readiness"] == "/api/info" and daemon["arguments"] == report["server_arguments"]
            and re.fullmatch(r"[0-9a-f]{64}", daemon["binary_sha256"]), "invalid measured daemon identity")
    if reference or daemon["source"] == "pinned-release":
        pin = oracle["archives"][platform]
        require(daemon["source"] == "pinned-release" and daemon["version"] == ORACLE.removeprefix("v")
                and pin["sha256"] == provenance["archive_sha256"]
                and daemon["binary_sha256"] == provenance["binary_sha256"]
                and daemon["binary_sha256"] == pin.get("binary_sha256", provenance["binary_sha256"]),
                "reference does not match the released archive and binary")
    else:
        require(daemon["source"] == "candidate-executable", "unknown comparison daemon source")

    runs = {run["subscribers"]: run for run in report["runs"]}
    require(len(runs) == len(report["runs"]) and set(runs) == set(workload["subscribers"]),
            "subscriber lanes are incomplete or repeated")
    measurements = {}
    signatures = {}
    for readers, run in runs.items():
        try:
            require(not run.get("error") and run.get("burst") is None, "failed lane or unsupported burst phase")
            latencies = verify_requests(run, workload)
            history, byte_totals = verify_history(run.get("history"), workload)
            accounting = run["process_accounting"]
            cpu, median_rss, peak_rss = verify_accounting(run["active"], accounting)
        except (ValueError, KeyError, TypeError) as error:
            raise ValueError(f"{readers} readers: {error}") from error
        measurements[readers] = dict(zip(METRICS, (
            percentile(latencies, .50), percentile(latencies, .95), percentile(latencies, .99),
            cpu * 1000 / run["completed_jobs"], median_rss, peak_rss,
        )))
        if byte_totals is not None:
            measurements[readers]["history_transfer"] = byte_totals
        signatures[readers] = history, accounting
    return daemon, machine, signatures, measurements


def median_ratio_interval(ratios):
    ordered = sorted(ratios)
    n = len(ordered)
    # The median falls outside these order statistics in two symmetric
    # Binomial(n, .5) tails. Keep the narrowest interval with >= 95% coverage.
    tail = k = 0
    for j in range(n // 2):
        count = tail + math.comb(n, j)
        if 40 * count > 2**n:
            break
        tail, k = count, j + 1
    require(k > 0, "too few pairs for a finite median ratio interval")
    return {"median_ratio": statistics.median(ordered),
            "interval": [ordered[k - 1], ordered[n - k]], "coverage": 1 - 2 * tail / 2**n}


def compare(pair_file, workload_file):
    pairs = json.loads(pair_file.read_bytes())
    require(isinstance(pairs, list) and len(pairs) >= 10, "provide at least 10 independent report pairs")
    workload_raw = workload_file.read_bytes()
    workload = json.loads(workload_raw)
    require("burst" not in workload, "this comparison covers fixed session events and optional seeded history")
    oracle = json.loads(ORACLES.read_bytes())[ORACLE]

    inputs = set()
    raw_pairs = []
    expected = None
    for index, pair in enumerate(pairs, 1):
        validated = []
        artifacts = {}
        for role in ("reference", "comparison"):
            try:
                path = (pair_file.parent / pair[role]).resolve(strict=True)
                raw = path.read_bytes()
                digest = sha256(raw)
                require(digest not in inputs, "a report is reused across the input slots")
                inputs.add(digest)
                validated.append(verify_report(json.loads(raw), workload, sha256(workload_raw), oracle,
                                               reference=role == "reference"))
                artifacts[role] = {"path": pair[role], "sha256": digest}
            except (KeyError, TypeError, ValueError, OSError) as error:
                raise ValueError(f"pair {index} {role}: {error}") from error

        (reference, host, signatures, left), (comparison, right_host, right_sig, right) = validated
        require((host, signatures) == (right_host, right_sig),
                f"pair {index}: host, history work or accounting differs across lanes")
        identity = reference, comparison, host, signatures
        require(expected is None or expected == identity, f"pair {index}: configuration changed across repetitions")
        expected = identity
        raw_pairs.append({"reports": artifacts, "reference": left, "comparison": right})

    reference, comparison, host, signatures = expected
    result = {}
    for readers in workload["subscribers"]:
        result[readers] = {
            metric: median_ratio_interval([pair["comparison"][readers][metric] / pair["reference"][readers][metric]
                                           for pair in raw_pairs])
            for metric in METRICS
        }
    same_binary = reference["binary_sha256"] == comparison["binary_sha256"]
    return {
        "oracle": ORACLE, "workload_id": workload["id"], "workload_sha256": sha256(workload_raw),
        "machine": {key: host[key] for key in ("os", "arch", "model", "num_cpu", "go_version") if key in host},
        "comparison": "same-binary control" if same_binary else "distinct binary comparison",
        "daemon_digests": {"reference": reference["binary_sha256"], "comparison": comparison["binary_sha256"]},
        "pair_count": len(raw_pairs), "resource_accounting": {key: {
            **data[1], "cpu_snapshot_lower_bound": data[1]["backend"] == "process-tree-snapshot",
            "rss_is_sampled": True,
        } for key, data in signatures.items()},
        "interval": "exact sign/order-statistic interval of at least 95% coverage for the median paired ratio",
        "job_latency": "scheduled start to final request completion; linear percentile within each run",
        "ratios": result, "raw_pairs": raw_pairs,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("pairs", type=Path, help="JSON array of explicit reference/comparison report path pairs")
    parser.add_argument("--workload", type=Path, default=DEFAULT_WORKLOAD, help="exact workload JSON used in both lanes")
    args = parser.parse_args()
    try:
        result = compare(args.pairs, args.workload)
    except (ValueError, OSError, KeyError, TypeError, ZeroDivisionError) as error:
        parser.exit(1, f"Cannot compare V2 reports: {error}\n")
    print(json.dumps(result, indent=2, allow_nan=False))


if __name__ == "__main__":
    main()
