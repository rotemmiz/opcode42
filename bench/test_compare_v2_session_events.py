import copy
import unittest

from compare_v2_session_events import (
    EVENTS, REQUESTS, median_ratio_interval, post_work_pss_mib, verify_accounting, verify_history, verify_requests,
)


class PairedIntervalTest(unittest.TestCase):
    def test_ten_independent_ratios_use_second_and_ninth_order_statistics(self):
        result = median_ratio_interval([.1 * i for i in range(1, 11)])
        self.assertAlmostEqual(result["median_ratio"], .55)
        self.assertEqual(result["interval"], [.2, .9])
        self.assertEqual(result["coverage"], 1 - 22 / 1024)


class MatchedWorkTest(unittest.TestCase):
    def test_equal_job_counts_do_not_hide_changed_offered_load(self):
        run = {"subscribers": 1, "completed_jobs": 2, "jobs": [], "readers": [{"handshake_ms": 0, "events": []}]}
        for i in range(2):
            start = i * 20 + 1
            session = f"ses_pilot_job_{i:04d}"
            requests = [{"operation": op, "status": status, "start_ms": start + j, "end_ms": start + j + .5}
                        for j, (op, status) in enumerate(REQUESTS)]
            run["jobs"].append({"session_id": session, "scheduled_ms": start, "requests": requests})
            for j, kind in zip((0, 3, 5), EVENTS):
                run["readers"][0]["events"].append({
                    "session_id": session, "type": kind, "id": f"event-{i}-{j}", "read_ms": start + j + .5,
                    "request_to_delivery_ms": .5, "title": f"pilot job {session} renamed",
                })
        workload = {"jobs": 2, "interval_ms": 20}
        self.assertEqual(verify_requests(run, workload), [6.5, 6.5])
        with self.assertRaisesRegex(ValueError, "workload interval"):
            verify_requests(run, {**workload, "interval_ms": 19})

    def test_path_dependent_bytes_and_empty_audit_tail_are_reported_separately(self):
        work = {"history": {"page_size": 3, "max_pages": 2, "passes": 1,
                            "tiers": [{"name": "short", "sessions": 1, "message_pairs": 1}]}}
        history = {
            "seeds": [{"session_id": "seed", "tier": "short", "messages": 2, "completed_tools": 0,
                       "text_bytes": 12, "import_request_body_bytes": 100, "corpus_sha256": "0" * 64}],
            "jobs": [{"pass": 1, "session_id": "seed", "tier": "short",
                      "pages": [{"page": 1, "status": 200, "has_next_cursor": True, "messages": 2,
                                 "body_bytes": 25, "first_message_id": "new", "last_message_id": "old"}]}],
            "completed_jobs": 1, "completed_pages": 1, "messages": 2, "body_bytes": 25,
            "untimed_corpus_audit": {"sessions": 1, "pages": 2, "messages": 2, "body_bytes": 35},
        }
        other = copy.deepcopy(history)
        other["seeds"][0]["import_request_body_bytes"] += 1
        other["jobs"][0]["pages"][0]["has_next_cursor"] = False
        other["untimed_corpus_audit"]["pages"] = 1
        left, left_transfer = verify_history(history, work)
        right, right_transfer = verify_history(other, work)
        self.assertEqual(left, right)
        self.assertNotEqual(left_transfer, right_transfer)
        other["jobs"][0]["pages"][0]["messages"] = 1
        with self.assertRaisesRegex(ValueError, "unexpected history page"):
            verify_history(other, work)


class ResourceAccountingTest(unittest.TestCase):
    def test_post_work_pss_requires_every_process_from_the_last_active_sample(self):
        processes = [{"pid": 1, "executable": "opcoded"}, {"pid": 2, "executable": "bun"}]
        report = {"active": {"samples": [{"processes": processes}]}}
        self.assertIsNone(post_work_pss_mib(report))

        rows = [{**processes[0], "pss_kib": 2048}, {**processes[1], "pss_kib": 4096}]
        report["post_work_pss"] = rows
        self.assertEqual(post_work_pss_mib(report), 6)
        del rows[1]["pss_kib"]
        self.assertIsNone(post_work_pss_mib(report))

        rows[1]["pid"] = 1
        with self.assertRaisesRegex(ValueError, "final active process sample"):
            post_work_pss_mib(report)

    def test_cgroup_cpu_and_rss_must_reconcile_with_raw_samples(self):
        accounting = {"backend": "linux-cgroup-v2", "driver_and_provider": "outside the daemon process group and cgroup"}
        phase = {
            "cpu_seconds_observed": .003, "cpu_user_seconds": .002, "cpu_system_seconds": .001,
            "median_rss_kib": 2048, "peak_rss_kib": 3072,
            "samples": [
                {"at_ms": 0, "processes": [{"rss_kib": 1024}],
                 "cgroup_v2": {"usage_usec": 3000, "user_usec": 2000, "system_usec": 1000}},
                {"at_ms": 10, "processes": [{"rss_kib": 1024}, {"rss_kib": 2048}],
                 "cgroup_v2": {"usage_usec": 6000, "user_usec": 4000, "system_usec": 2000}},
            ],
        }
        self.assertEqual(verify_accounting(phase, accounting), (.003, 2, 3))
        with self.assertRaisesRegex(ValueError, "does not reproduce|do not reproduce"):
            verify_accounting({**phase, "cpu_seconds_observed": .002}, accounting)
        with self.assertRaisesRegex(ValueError, "fallback"):
            verify_accounting(phase, {**accounting, "fallback_reason": "no delegation"})
