#!/usr/bin/env python3
"""Verify the release APK's five compiled push configuration resources."""

import argparse
import json
import os
from pathlib import Path
import re
import subprocess


FIXTURE_VALUES = {
    "firebase_application_id": "1:123456789012:android:0123456789abcdef012345",
    "firebase_api_key": "AIza" + "0" * 35,
    "firebase_messaging_sender_id": "123456789012",
    "firebase_project_id": "opcode42-fixture-demo",
    "opcode42_push_relay_provision_url": "https://push-fixture.invalid/provision?path=a%2Fb&label=one%20two",
}
RESOURCE = re.compile(r"^\s+resource 0x[0-9a-fA-F]+ (\S+)")
DEFAULT = re.compile(r'^\s+\(\) ("[^"\\]*(?:\\.[^"\\]*)*")\s*$')


def values_in_apk(apk, aapt2):
    dump = subprocess.run([aapt2, "dump", "resources", apk], capture_output=True, text=True, check=True)
    values = {}
    current = None
    for line in dump.stdout.splitlines():
        resource = RESOURCE.match(line)
        if resource:
            current = resource[1].removeprefix("string/") if resource[1].startswith("string/") else None
            continue
        if current not in FIXTURE_VALUES:
            continue
        if default := DEFAULT.match(line):
            if current in values:
                raise ValueError(f"Duplicate default resource: {current}")
            values[current] = json.loads(default[1])
        elif line.lstrip().startswith("("):
            raise ValueError(f"Unexpected resource configuration or value type: {current}")
    return values


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("configuration", choices=("configured", "unconfigured"))
    parser.add_argument("apk", type=Path)
    args = parser.parse_args()

    sdk = os.environ.get("ANDROID_HOME") or os.environ.get("ANDROID_SDK_ROOT")
    if sdk is None:
        parser.error("Set ANDROID_HOME to the installed Android SDK.")
    aapt2 = Path(sdk) / "build-tools" / "35.0.0" / "aapt2"
    expected = FIXTURE_VALUES if args.configuration == "configured" else dict.fromkeys(FIXTURE_VALUES, "")
    try:
        actual = values_in_apk(args.apk, aapt2)
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        parser.error(f"Could not read compiled push resources: {error}")
    mismatches = [name for name in expected if actual.get(name) != expected[name]]
    if mismatches:
        parser.error(f"Unexpected compiled values for {', '.join(mismatches)}")
    print(f"Verified {len(expected)} compiled push resources in the {args.configuration} release APK.")


if __name__ == "__main__":
    main()
