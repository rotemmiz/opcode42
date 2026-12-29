"""Checks for the signed release runner's physical-device boundary."""

from pathlib import Path
import runpy
import shlex
from subprocess import CompletedProcess
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, call


RUNNER = runpy.run_path(str(Path(__file__).with_name("android-release-smoke.py")))


def outcome(stdout, code=0):
    return CompletedProcess([], code, stdout)


class ReleaseSmokeTests(unittest.TestCase):
    def test_physical_push_rejects_emulators_and_devices_without_play_services(self):
        for serial, props in (("emulator-5554", b"1\n"), ("lab-alias", b"1\n")):
            with self.subTest(serial=serial), self.assertRaisesRegex(RuntimeError, "physical"):
                RUNNER["verify_device"](Mock(return_value=outcome(props)), serial, True)
        adb = Mock(side_effect=[outcome(b"\n"), outcome(b"", 1)])
        with self.assertRaisesRegex(RuntimeError, "Google Play Services"):
            RUNNER["verify_device"](adb, "test-handset", True)

    def test_regular_release_smoke_still_requires_an_emulator(self):
        adb = Mock(return_value=outcome(b"\n"))
        with self.assertRaisesRegex(RuntimeError, "emulator"):
            RUNNER["verify_device"](adb, "test-handset", False)

    def test_physical_reverse_only_removes_the_owned_port_after_failure(self):
        adb = Mock(return_value=outcome(b"47000\n"))
        with self.assertRaisesRegex(RuntimeError, "test failed"):
            with RUNNER["fixture_endpoint"](adb, "8080", True) as url:
                self.assertEqual(url, "http://127.0.0.1:47000")
                raise RuntimeError("test failed")
        self.assertEqual(adb.call_args_list, [call("reverse", "tcp:0", "tcp:8080"),
                                              call("reverse", "--remove", "tcp:47000")])

    def test_physical_selector_and_success_marker_are_required(self):
        password = "test-only-fixture-password"
        fixture = {"daemon": {"version": "0.0.1"},
                   "firebase": {"session_id": "ses_test", "session_title": "Firebase check"}}
        home = outcome(b"/data/user/0/dev.opcode42.app.e2e\n")
        with TemporaryDirectory() as directory:
            output = Path(directory)
            adb = Mock(side_effect=[home, outcome(f"{password}\nOK (1 test)\n".encode())])
            with self.assertRaisesRegex(RuntimeError, "smoke failed"):
                RUNNER["exercise"](adb, "http://127.0.0.1:47000", password, output, True, False, fixture)
            command = shlex.split(adb.call_args_list[1].args[1])
            extra = {command[i + 1]: command[i + 2] for i, item in enumerate(command) if item == "-e"}
            self.assertTrue(extra["class"].endswith("#signedReleaseVerifiesFirebaseDelivery"))
            self.assertEqual(extra["releaseUrl"], "http://127.0.0.1:47000")
            self.assertEqual(extra["firebaseSessionId"], "ses_test")
            self.assertEqual(extra["serverVersion"], "0.0.1")
            self.assertNotIn(password, (output / "instrumentation.log").read_text())
            self.assertFalse((output / "verified-build.png").exists())

    def test_signed_smoke_requires_saved_server_relaunch_evidence(self):
        fixture = {"daemon": {"version": "2.4.5"}}
        home = outcome(b"/data/user/0/dev.opcode42.app.e2e\n")
        old_trace = "\n".join([RUNNER["PROOF_MARKER"], RUNNER["TURN_MARKER"], "OK (1 test)"])
        with TemporaryDirectory() as directory:
            adb = Mock(side_effect=[home, outcome(old_trace.encode())])
            with self.assertRaisesRegex(RuntimeError, "smoke failed"):
                RUNNER["exercise"](
                    adb, "http://10.0.2.2:8080", "fixture-password", Path(directory), False, False, fixture,
                )
            self.assertEqual(adb.call_count, 2)


if __name__ == "__main__":
    unittest.main()
