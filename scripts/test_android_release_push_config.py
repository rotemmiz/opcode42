"""CLI tests for the release-only Android Firebase resource generator."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
import xml.etree.ElementTree as ET


SCRIPT = Path(__file__).with_name("android-release-push-config.py")
CONFIG_ENV = "ANDROID_RELEASE_FIREBASE_CONFIG_JSON"
RELAY_ENV = "ANDROID_RELEASE_PUSH_RELAY_PROVISION_URL"
RELAY = "https://relay.example.test:443/provision?v=1&encoding=%26"
PACKAGE = "dev.opcode42.app"


def client(package=PACKAGE, app_id="1:123456789:android:abcdef", key="release-public-key"):
    return {
        "client_info": {"mobilesdk_app_id": app_id, "android_client_info": {"package_name": package}},
        "api_key": [{"current_key": key}],
    }


def config(*clients):
    return json.dumps({
        "project_info": {"project_id": "example-project", "project_number": "123456789"},
        "client": list(clients),
    })


class ReleasePushConfigTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.res = Path(directory.name)
        self.output = self.res / "values" / "opcode42_release_push.xml"

    def run_cli(self, raw, relay):
        env = os.environ.copy()
        for name, value in ((CONFIG_ENV, raw), (RELAY_ENV, relay)):
            env.pop(name, None)
            if value is not None:
                env[name] = value
        return subprocess.run([sys.executable, SCRIPT, self.res], env=env, capture_output=True, text=True)

    def assert_rejected(self, raw, relay, field):
        result = self.run_cli(raw, relay)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")
        self.assertIn(field, result.stderr)
        self.assertNotIn("TRACE-ME", result.stderr)
        self.assertFalse(self.output.exists())

    def test_selects_only_release_client_and_generates_all_resources(self):
        result = self.run_cli(config(client("dev.opcode42.app.debug", key="debug"), client()), RELAY)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout + result.stderr, "")
        root = ET.parse(self.output).getroot()
        self.assertEqual(root.tag, "resources")
        self.assertTrue(all(node.get("translatable") == "false" for node in root))
        self.assertTrue(all(node.get("formatted") == "false" for node in root))
        self.assertEqual({node.attrib["name"]: node.text for node in root}, {
            "firebase_project_id": '"example-project"',
            "firebase_application_id": '"1:123456789:android:abcdef"',
            "firebase_api_key": '"release-public-key"',
            "firebase_messaging_sender_id": '"123456789"',
            "opcode42_push_relay_provision_url": f'"{RELAY}"',
        })

    def test_rejects_debug_only_or_ambiguous_release_client(self):
        for clients in ((client("dev.opcode42.app.debug"),), (client(), client(key="TRACE-ME"))):
            with self.subTest(clients=len(clients)):
                self.assert_rejected(config(*clients), RELAY, "client")

    def test_rejects_partial_settings(self):
        self.assert_rejected(None, RELAY, CONFIG_ENV)
        self.assert_rejected(config(client()), None, RELAY_ENV)

    def test_rejects_malformed_json_and_missing_fields_without_echoing_input(self):
        self.assert_rejected('{"TRACE-ME":', RELAY, CONFIG_ENV)
        self.assert_rejected('{"TRACE-ME": 3}', RELAY, "project_info")
        self.assert_rejected(config(client(key=1)), RELAY, "current_key")

    def test_rejects_app_id_for_another_platform_or_project_number(self):
        for app_id in ("1:123456789:ios:abcdef", "1:987654321:android:abcdef"):
            with self.subTest(app_id=app_id):
                self.assert_rejected(config(client(app_id=app_id)), RELAY, "mobilesdk_app_id")

    def test_rejects_relay_uris_incompatible_with_android(self):
        for relay in (
            "http://relay.example.test/TRACE-ME",
            "/TRACE-ME",
            "https:TRACE-ME",
            "https:///TRACE-ME",
            "https://TRACE-ME@relay.example.test",
            "https://relay.example.test/#TRACE-ME",
            "https://relay.example.test:/TRACE-ME",
            "https://relay.example.test:0/TRACE-ME",
            "https://relay.example.test:65536/TRACE-ME",
            "https://relay.example.test:bad/TRACE-ME",
            "https://relay_bad.example.test/TRACE-ME",
            "https://relay.example.test/TRACE-ME%zz",
            "https://relay.example.test/TRACE-ME[",
            "https://relay.example.test/TRACE-ME now",
            " https://relay.example.test/TRACE-ME",
        ):
            with self.subTest(relay=relay):
                self.assert_rejected(config(client()), relay, RELAY_ENV)

    def test_accepts_https_ipv6_and_preserves_android_and_xml_escapes(self):
        key = """@this' key "has" a \\ and & < > é"""
        relay = "https://[2001:db8::1]:443/provision?a=1&b=2"
        result = self.run_cli(config(client(key=key)), relay)
        self.assertEqual(result.returncode, 0, result.stderr)
        by_name = {node.attrib["name"]: node.text for node in ET.parse(self.output).getroot()}
        self.assertEqual(by_name["firebase_api_key"], '"' + key.replace("\\", "\\\\").replace('"', '\\"') + '"')
        self.assertEqual(by_name["opcode42_push_relay_provision_url"], f'"{relay}"')
        self.assertIn("&amp; &lt; &gt;", self.output.read_text())


if __name__ == "__main__":
    unittest.main()
