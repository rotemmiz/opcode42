import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from grade_model_read import FIXTURE, grade, load_task, prepare


class ModelReadGrade(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.scratch = Path(scratch.name)
        self.workspace = self.scratch / "workspace"
        self.task = load_task("pilot")
        prepare(self.task, self.workspace)

    def test_pilot_preserves_scripted_marker_and_has_decoys(self):
        scripted = json.loads((FIXTURE.parent / "read-marker.v1.json").read_bytes())
        self.assertEqual(self.task.expected_reply, scripted["expected_reply"])
        file = scripted["read_fixture"]["file"]
        self.assertEqual(self.task.files[Path(file)].decode().strip(), scripted["read_fixture"]["value"])
        self.assertGreater(len(self.task.files), 1)
        self.assertNotIn(self.task.expected_reply, self.task.prompt)

    def test_exact_wrong_and_missing_reply(self):
        result = grade(self.task, self.workspace, self.task.expected_reply + "\n")
        self.assertTrue(result["solved"])
        self.assertEqual(result["workspace_changes"], [])
        self.assertEqual(result["answer"], "correct")
        self.assertNotIn(self.task.expected_reply, json.dumps(result))

        for reply, expected in (("wrong", "incorrect"), (None, "missing"), (" \n", "missing"),
                                (f"\x60{self.task.expected_reply}\x60", "incorrect")):
            with self.subTest(reply=reply):
                result = grade(self.task, self.workspace, reply)
                self.assertFalse(result["solved"])
                self.assertEqual(result["answer"], expected)

    def test_correct_answer_with_filesystem_side_effects_fails(self):
        mode_file = self.workspace / "config/staging/MARKER.txt"
        mode_file.chmod(0o755)
        (self.workspace / "archive/previous/MARKER.txt").unlink()
        (self.workspace / "MARKER.txt").write_text("amber-other!-761\n", encoding="utf-8")
        (self.workspace / ".untracked").mkdir()
        result = grade(self.task, self.workspace, self.task.expected_reply)
        self.assertFalse(result["solved"])
        self.assertEqual(result["answer"], "correct")
        self.assertEqual(result["workspace_changes"], [
            {"path": ".untracked", "change": "added"},
            {"path": "MARKER.txt", "change": "content"},
            {"path": "archive/previous/MARKER.txt", "change": "removed"},
            {"path": "config/staging/MARKER.txt", "change": "permissions"},
        ])

    def test_links_fail_even_with_original_bytes(self):
        marker = self.workspace / "MARKER.txt"
        backup = self.scratch / "marker"
        marker.rename(backup)
        for make_link, expected in ((marker.symlink_to, "type"),
                                    (lambda target: os.link(target, marker), "linked")):
            with self.subTest(expected=expected):
                make_link(backup)
                result = grade(self.task, self.workspace, self.task.expected_reply)
                self.assertFalse(result["solved"])
                self.assertEqual(result["workspace_changes"], [{"path": "MARKER.txt", "change": expected}])
                marker.unlink()

    def test_removed_or_replaced_workspace_fails(self):
        moved = self.scratch / "moved"
        self.workspace.rename(moved)
        result = grade(self.task, self.workspace, self.task.expected_reply)
        self.assertFalse(result["solved"])
        self.assertEqual(result["workspace_changes"], [{"path": ".", "change": "removed"}])

        self.workspace.symlink_to(moved)
        result = grade(self.task, self.workspace, self.task.expected_reply)
        self.assertFalse(result["solved"])
        self.assertEqual(result["workspace_changes"], [{"path": ".", "change": "type"}])

    def test_prepare_refuses_existing_workspace(self):
        with self.assertRaises(FileExistsError):
            prepare(self.task, self.workspace)
        self.assertTrue(grade(self.task, self.workspace, self.task.expected_reply)["solved"])

    def test_held_out_via_command_line(self):
        held_out = load_task("held-out")
        self.assertNotEqual(held_out.expected_reply, self.task.expected_reply)
        self.assertNotIn(held_out.expected_reply, held_out.prompt)
        workspace = self.scratch / "validation"
        tool = [sys.executable, "-B", str(FIXTURE.parents[1] / "grade_model_read.py")]
        arguments = ["--variant", "held-out", str(workspace)]
        prompt = subprocess.check_output([*tool, "prepare", *arguments], encoding="utf-8")
        self.assertEqual(prompt, held_out.prompt + "\n")

        reply = self.scratch / "reply.txt"
        reply.write_text(self.task.expected_reply, encoding="utf-8")
        run = [*tool, "grade", *arguments, "--answer", str(reply)]
        self.assertFalse(json.loads(subprocess.check_output(run))["solved"])
        reply.write_text(held_out.expected_reply, encoding="utf-8")
        report = json.loads(subprocess.check_output(run))
        self.assertTrue(report["solved"])
        self.assertEqual(report["variant"], "held-out")
        self.assertEqual(report["fixture_sha256"], held_out.fixture_sha256)
        self.assertEqual(len(report["fixture_sha256"]), 64)


if __name__ == "__main__":
    unittest.main()
