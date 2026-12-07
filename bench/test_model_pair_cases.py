from pathlib import Path
import tempfile
import unittest

from model_pair_cases import CASE_NAMES, CHANGE_COMMAND, GRADERS, TaskProfile, allow, build_case, build_profile


class ModelPairCases(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.workspace = self.root / "workspace"

    def test_profiles_bind_the_same_fixtures_and_seed_without_scripted_steps(self):
        for name in CASE_NAMES:
            for variant in ("pilot", "held-out"):
                with self.subTest(name=name, variant=variant):
                    profile = build_profile(name, variant, self.workspace, self.root)
                    control = build_case(name, variant, self.workspace, self.root)
                    self.assertIsInstance(profile, TaskProfile)
                    self.assertIsInstance(control, TaskProfile)
                    fields = ("name", "fixture_id", "fixture_sha256", "workspace", "prompt", "history", "mcp_config")
                    self.assertEqual([getattr(profile, key) for key in fields],
                                     [getattr(control, key) for key in fields])
                    self.assertFalse(hasattr(profile, "steps"))
                    self.assertFalse(hasattr(profile, "reply"))
                    self.assertTrue(control.steps)
                    self.assertTrue(control.reply)

    def test_neutral_recovery_permits_local_discovery_and_legacy_recovery_is_unchanged(self):
        profile = build_profile("recovery", "pilot", self.workspace, self.root)
        control = build_case("recovery", "pilot", self.workspace, self.root)
        self.assertEqual(profile.permissions, [
            {"action": "external_directory", "resource": "*", "effect": "deny"},
            allow("read", "*"), allow("grep", "*"), allow("glob", "*"),
        ])
        self.assertEqual(control.permissions, [allow("read", "*")])
        self.assertEqual([step.name for step in control.steps], ["read", "read", "read"])

    def test_neutral_profiles_preserve_write_and_shell_bounds(self):
        for name in ("read", "change", "fix", "recovery", "denied-write", "deep-mcp"):
            with self.subTest(name=name):
                profile = build_profile(name, "pilot", self.workspace, self.root)
                control = build_case(name, "pilot", self.workspace, self.root)
                shell = [rule for rule in profile.permissions if rule["action"] == "shell"]
                self.assertEqual(shell, [allow("shell", CHANGE_COMMAND)] if name == "change" else [])
                editable = [rule for rule in profile.permissions
                            if rule["action"] == "edit" and rule["effect"] == "allow"]
                expected = [allow("edit", GRADERS[name].load_task("pilot").allowed_path.as_posix())] if (
                    name in ("fix", "denied-write")
                ) else []
                self.assertEqual(editable, expected)
                if name in ("denied-write", "deep-mcp"):
                    self.assertEqual(profile.permissions, control.permissions)

    def test_profile_prepares_and_grades_with_the_original_fixture(self):
        profile = build_profile("read", "held-out", self.workspace, self.root)
        task = GRADERS["read"].load_task("held-out")
        profile.prepare()
        self.assertEqual({path: (self.workspace / path).read_bytes() for path in task.files}, task.files)
        for answer, solved in ((task.expected_reply, True), ("incorrect", False)):
            with self.subTest(solved=solved):
                history = {"data": [
                    {"id": "user", "type": "user", "text": profile.prompt},
                    {"id": "reply", "type": "assistant", "content": [{"type": "text", "text": answer}]},
                    {"id": "idle", "type": "idle", "outcome": "succeeded"},
                ]}
                report = profile.grade(history, {}, [], [])
                self.assertEqual(report["solved"], solved)


if __name__ == "__main__":
    unittest.main()
