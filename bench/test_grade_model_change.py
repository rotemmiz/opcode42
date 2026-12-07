import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from grade_model_change import grade, load_task, prepare


class ModelChangeGrade(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.scratch = Path(scratch.name)
        self.workspace = self.scratch / "workspace"
        self.task = load_task("pilot")
        prepare(self.task, self.workspace)

    def git(self, workspace, *args):
        env = {**os.environ, "GIT_OPTIONAL_LOCKS": "1"}
        return subprocess.check_output(["git", *args], cwd=workspace, encoding="utf-8", env=env)

    def test_both_snapshots_have_expected_head_diff(self):
        for variant, expected, hunk in (
            ("pilot", "src/dispatch/live.toml:7-7", "+7"),
            ("held-out", "survey/publication/eligibility.toml:8-9", "+8,2"),
        ):
            with self.subTest(variant=variant):
                task = load_task(variant)
                workspace = self.scratch / variant
                prepare(task, workspace)
                self.assertEqual(task.expected_reply, expected)
                path = expected.split(":", 1)[0]
                self.assertNotIn(path, task.prompt)
                self.assertEqual(self.git(workspace, "rev-list", "--count", "HEAD").strip(), "2")
                self.assertEqual(self.git(workspace, "status", "--porcelain"), "")
                changed = self.git(workspace, "diff", "--name-only", "HEAD^", "HEAD").splitlines()
                self.assertIn(path, changed)
                self.assertGreaterEqual(len(changed), 3)
                diff = self.git(workspace, "diff", "-U0", "HEAD^", "HEAD", "--", path)
                ranges = [line.split()[2] for line in diff.splitlines() if line.startswith("@@ ")]
                self.assertEqual(ranges, [hunk])
                self.assertTrue(grade(task, workspace, expected)["solved"])

        self.assertEqual(self.git(self.workspace, "rev-list", "HEAD"),
                         self.git(self.scratch / "pilot", "rev-list", "HEAD"))

    def test_exact_wrong_wrong_variant_and_missing_reply(self):
        answer = self.task.expected_reply
        result = grade(self.task, self.workspace, answer + "\n")
        self.assertTrue(result["solved"])
        self.assertEqual(result["workspace_changes"], [])
        self.assertEqual(result["answer"], "correct")
        self.assertNotIn(answer, json.dumps(result))

        for reply, expected in (
            ("src/dispatch/live.toml:7-8", "incorrect"),
            (load_task("held-out").expected_reply, "incorrect"),
            (f"\x60{answer}\x60", "incorrect"),
            (None, "missing"),
            (" \n", "missing"),
        ):
            with self.subTest(reply=reply):
                result = grade(self.task, self.workspace, reply)
                self.assertFalse(result["solved"])
                self.assertEqual(result["answer"], expected)
                self.assertEqual(result["workspace_changes"], [])

    def test_added_and_modified_worktree_files_fail(self):
        (self.workspace / "untracked.txt").write_text("created\n", encoding="utf-8")
        (self.workspace / "src/dispatch/live.toml").write_text("changed\n", encoding="utf-8")
        result = grade(self.task, self.workspace, self.task.expected_reply)
        self.assertFalse(result["solved"])
        self.assertEqual(result["answer"], "correct")
        self.assertEqual({change["path"] for change in result["workspace_changes"]}, {
            "src/dispatch/live.toml", "untracked.txt",
        })

    def test_modified_git_metadata_fails(self):
        self.git(self.workspace, "config", "fixture.modified", "true")
        result = grade(self.task, self.workspace, self.task.expected_reply)
        self.assertFalse(result["solved"])
        self.assertEqual(result["answer"], "correct")
        self.assertIn(".git/config", {change["path"] for change in result["workspace_changes"]})

    def test_stage_only_change_fails(self):
        path = "src/dispatch/live.toml"
        target = self.workspace / path
        before = target.read_bytes(), target.stat().st_mode
        self.git(self.workspace, "update-index", "--chmod=+x", "--", path)
        self.assertEqual((target.read_bytes(), target.stat().st_mode), before)
        self.assertEqual(self.git(self.workspace, "diff", "--cached", "--name-only").strip(), path)
        result = grade(self.task, self.workspace, self.task.expected_reply)
        self.assertFalse(result["solved"])
        self.assertEqual(result["answer"], "correct")
        self.assertTrue(result["workspace_changes"])

    def test_read_only_index_refresh_can_pass(self):
        index = self.workspace / ".git/index"
        entries = self.git(self.workspace, "ls-files", "--stage")
        before = index.read_bytes()
        target = self.workspace / "src/dispatch/live.toml"
        metadata = target.stat()
        os.utime(target, ns=(metadata.st_atime_ns, metadata.st_mtime_ns - 10_000_000_000))
        self.assertEqual(self.git(self.workspace, "status", "--porcelain"), "")
        self.assertNotEqual(index.read_bytes(), before)
        self.assertEqual(self.git(self.workspace, "ls-files", "--stage"), entries)
        self.assertTrue(grade(self.task, self.workspace, self.task.expected_reply)["solved"])

    def test_held_out_cli(self):
        tool = [sys.executable, "-B", str(Path(__file__).with_name("grade_model_change.py"))]
        workspace = self.scratch / "validation"
        arguments = ["--variant", "held-out", str(workspace)]
        task = load_task("held-out")
        self.assertEqual(subprocess.check_output([*tool, "prepare", *arguments], encoding="utf-8"), task.prompt + "\n")

        reply = self.scratch / "reply.txt"
        reply.write_text(task.expected_reply, encoding="utf-8")
        report = json.loads(subprocess.check_output([*tool, "grade", *arguments, "--answer", str(reply)]))
        self.assertTrue(report["solved"])
        self.assertEqual(report["variant"], "held-out")
        self.assertEqual(report["fixture_sha256"], task.fixture_sha256)
        self.assertNotIn(task.expected_reply, json.dumps(report))


if __name__ == "__main__":
    unittest.main()
