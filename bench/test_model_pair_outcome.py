import json
from pathlib import Path
import tempfile
import unittest

from model_pair_cases import build_case
from model_pair_outcome import digest_settings, grade_outcome, grade_workspace, replay_attempt


class TaskOutcomeTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.directory = Path(scratch.name).resolve()
        self.case = build_case("read", "pilot", self.directory / "workspace", self.directory)
        self.case.prepare()
        self.model = {"providerID": "fixture", "id": "evaluated", "variant": "default"}
        permissions = [*self.case.permissions, {"action": "grep", "resource": "*", "effect": "allow"}]
        self.session = {"id": "ses_fixture", "permissions": permissions, "model": self.model,
                        "location": {"directory": str(self.case.workspace)}}
        self.admission = {"id": "msg_live", "sessionID": "ses_fixture", "type": "user",
                          "payload": {"text": self.case.prompt}}
        self.history = {"data": [
            {"id": "msg_live", "type": "user", "text": self.case.prompt},
            {"id": "msg_answer", "type": "assistant", "content": [
                {"type": "tool", "name": "grep", "id": "call_alternative",
                 "state": {"status": "completed", "input": {"pattern": "approval"}}},
                {"type": "text", "text": self.case.reply},
            ]},
            {"id": "msg_idle", "type": "idle", "outcome": "succeeded"},
        ]}

    def save(self, name, data):
        (self.directory / (name + ".json")).write_text(json.dumps(data), encoding="utf-8")

    def test_real_task_outcome_accepts_unplanned_tools_with_verified_evidence(self):
        self.save("shutdown", {"verified": True, "returncode": 0})
        workspace = grade_workspace("read", "pilot", self.directory)
        _, report = grade_outcome(self.case, self.history, self.session, self.admission, [], [], workspace)
        self.assertNotEqual(self.case.steps[0].name, "grep")
        self.assertTrue(report["solved"])
        self.assertEqual(report["task_grade"]["answer"], "correct")

        bad_admission = {**self.admission, "id": "msg_different"}
        _, report = grade_outcome(self.case, self.history, self.session, bad_admission, [], [], workspace)
        self.assertFalse(report["solved"])
        self.assertFalse(report["admitted_turn_matches"])

        wrong_workspace = {**self.session, "location": {"directory": str(self.directory / "other")}}
        _, report = grade_outcome(self.case, self.history, wrong_workspace, self.admission, [], [], workspace)
        self.assertFalse(report["solved"])
        self.assertFalse(report["session_workspace_matches"])

    def test_unverified_shutdown_and_missing_history_cannot_solve_the_task(self):
        workspace = grade_workspace("read", "pilot", self.directory)
        self.assertEqual(workspace["status"], "unknown")
        _, report = grade_outcome(self.case, self.history, self.session, self.admission, [], [], workspace)
        self.assertFalse(report["solved"])
        self.assertIsNone(report["task_grade"])

        self.save("shutdown", {"verified": True, "returncode": 0})
        workspace = grade_workspace("read", "pilot", self.directory)
        _, report = grade_outcome(self.case, None, self.session, self.admission, [], [], workspace)
        self.assertFalse(report["solved"])
        self.assertFalse(report["turn_complete"])
        self.assertEqual(report["workspace"]["status"], "clean")

    def test_replay_checks_saved_settings_and_ignores_script_outcome(self):
        settings = {"admitted_model": self.model, "permissions": self.session["permissions"]}
        self.save("attempt", {"task_id": "read", "variant": "pilot", "fixture_sha256": self.case.fixture_sha256,
                              "settings_sha256": digest_settings(settings), "status": "failure"})
        self.save("settings", settings)
        self.save("session", self.session)
        self.save("admission", self.admission)
        self.save("history", self.history)
        self.save("shutdown", {"verified": True, "returncode": 0})
        self.assertTrue(replay_attempt(self.directory)["solved"])

        self.save("settings", {**settings, "permissions": []})
        with self.assertRaisesRegex(ValueError, "settings digest"):
            replay_attempt(self.directory)


if __name__ == "__main__":
    unittest.main()
