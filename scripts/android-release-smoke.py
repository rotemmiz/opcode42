#!/usr/bin/env python3
"""Exercise the production signed APK with a separate driver on a dedicated test device."""

import argparse
from contextlib import contextmanager, suppress
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import signal
import shlex
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
PACKAGE = "dev.opcode42.app"
DRIVER = PACKAGE + ".e2e"
TEST_PACKAGE = DRIVER + ".test"
CLASS = DRIVER + ".SignedReleaseV2Probe"
RELEASE_METHOD = "signedReleaseConnectsPagesAndPrompts"
FIREBASE_METHOD = "signedReleaseVerifiesFirebaseDelivery"
RUNNER = TEST_PACKAGE + "/androidx.test.runner.AndroidJUnitRunner"
APKS = ROOT / "android/app/build/outputs/apk"
PROOF_MARKER = "Signed release authenticated and paginated its V2 session and history"
TURN_MARKER = "Signed release submitted a V2 prompt and verified the stored reply"
RELAUNCH_MARKER = "Signed release reopened the reply using the saved server after relaunch"
PUSH_DISABLED_MARKER = "Signed release verified unavailable Firebase notification settings"
FIREBASE_MARKER = "Signed release verified live Firebase registration, tap, silent clear, and revoke"
RELEASE_VERIFIED = ["authenticated V2 build", "primary project", "session pagination", "history pagination",
                    "prompt submission", "durable assistant reply", "saved server after relaunch"]
FIREBASE_VERIFIED = ["authenticated V2 build", "native Android registration", "background Firebase delivery",
                     "notification tap opens the session", "silent clear", "native revocation"]
PNG_MAGIC = b"\x89PNG\r\n\x1a\n"


def run(*args, timeout=30, check=True):
    return subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout, check=check)


def badging(aapt, path):
    return run(aapt, "dump", "badging", path).stdout.decode()


def verify_apks(args, aapt, apksigner):
    expected = f"package: name='{PACKAGE}' versionCode='{args.version_code}' versionName='{args.version_name}'"
    release = badging(aapt, args.apk)
    if not release.startswith(expected) or "application-debuggable" in release:
        raise RuntimeError("Expected the requested version of the nondebuggable production APK")
    signatures = run(apksigner, "verify", "--verbose", "--print-certs", args.apk).stdout
    if not re.search(rb"Verified using v[23] scheme[^:\n]*: true", signatures):
        raise RuntimeError("The release APK did not verify with a modern APK signature scheme")
    for path, package in ((args.driver, DRIVER), (args.test_apk, TEST_PACKAGE)):
        if not badging(aapt, path).startswith(f"package: name='{package}'"):
            raise RuntimeError(f"Expected the isolated driver package {package}")
    return signatures


def installed_packages(adb):
    response = adb("shell", "pm list packages --user 0").stdout.decode()
    return {line.removeprefix("package:") for line in response.splitlines() if line.startswith("package:")}


@contextmanager
def installed_fixture(adb, args):
    users = adb("shell", "pm list users").stdout
    if re.findall(rb"UserInfo\{(\d+):", users) != [b"0"]:
        raise RuntimeError("Use a dedicated test device with only its default Android user")
    packages = ((PACKAGE, args.apk), (DRIVER, args.driver), (TEST_PACKAGE, args.test_apk))
    if {package for package, _ in packages} & installed_packages(adb):
        raise RuntimeError("The device already has Opcode42 or its smoke driver installed. Use a fresh test device")
    attempted = []
    try:
        for package, path in packages:
            attempted.append(package)
            adb("install", str(path), timeout=90)
        if int(adb("shell", "getprop ro.build.version.sdk").stdout.strip()) >= 33:
            adb("shell", f"pm grant {PACKAGE} android.permission.POST_NOTIFICATIONS")
        yield
    finally:
        remaining = installed_packages(adb)
        failures = [package for package in reversed(attempted)
                    if package in remaining and adb("uninstall", package, check=False).returncode != 0]
        if failures:
            raise RuntimeError("Could not remove disposable fixture packages: " + ", ".join(failures))


@contextmanager
def release_fixture(daemon_file, profile, candidate_config):
    with tempfile.TemporaryDirectory(prefix="opcode42-android-release-smoke-") as temp:
        state = Path(temp)
        command = [sys.executable, ROOT / "android/e2e/v2_fixture.py", daemon_file, state, "--profile", profile]
        if candidate_config is not None:
            command.extend(("--candidate-config", candidate_config))
        with (state / "fixture.log").open("wb") as log, subprocess.Popen(
            command,
            stdout=log, stderr=log, start_new_session=True,
        ) as process:
            try:
                ready = state / "connections"
                deadline = time.monotonic() + 40
                while not ready.is_file():
                    if process.poll() is not None or time.monotonic() >= deadline:
                        raise RuntimeError(f"V2 {profile} fixture failed to become ready")
                    time.sleep(.1)
                port, _, password = ready.read_text().splitlines()
                yield port, password, json.loads((state / "v2-fixture.json").read_bytes())
            finally:
                try:
                    if process.poll() is None:
                        process.terminate()
                        with suppress(subprocess.TimeoutExpired):
                            process.wait(timeout=10)
                finally:
                    # The launcher can exit before its child daemons.
                    with suppress(ProcessLookupError):
                        os.killpg(process.pid, signal.SIGKILL)
                    process.wait(timeout=5)


@contextmanager
def fixture_endpoint(adb, port, physical_push):
    if not physical_push:
        yield f"http://10.0.2.2:{int(port)}"
        return
    mapped = adb("reverse", "tcp:0", f"tcp:{int(port)}").stdout.decode().strip()
    if not mapped.isascii() or not mapped.isdecimal() or not 0 < int(mapped) < 65536:
        raise RuntimeError("ADB did not assign a valid reverse port")
    try:
        yield f"http://127.0.0.1:{mapped}"
    finally:
        adb("reverse", "--remove", f"tcp:{mapped}")


def exercise(adb, url, password, output, physical_push, verify_push_disabled, fixture):
    driver_home = adb("shell", f"run-as {DRIVER} pwd").stdout.decode().strip()
    if not re.fullmatch(r"/data/(?:user/0|data)/dev\.opcode42\.app\.e2e", driver_home):
        raise RuntimeError("The device did not resolve the separate debug driver data directory")
    filename = f"release-v2-{secrets.token_hex(6)}.png"
    method = FIREBASE_METHOD if physical_push else RELEASE_METHOD
    markers = [FIREBASE_MARKER] if physical_push else [PROOF_MARKER, TURN_MARKER, RELAUNCH_MARKER]
    args = [
        "am", "instrument", "-w", "-r", "-e", "class", f"{CLASS}#{method}", "-e", "releaseUrl", url,
        "-e", "releasePassword", password, "-e", "releaseEvidencePath", f"{driver_home}/files/{filename}",
        "-e", "serverVersion", fixture["daemon"]["version"],
    ]
    if physical_push:
        push = fixture["firebase"]
        args.extend(("-e", "firebaseSessionId", push["session_id"], "-e", "firebaseSessionTitle", push["session_title"]))
    if verify_push_disabled:
        args.extend(("-e", "verifyPushDisabled", "true"))
        markers.append(PUSH_DISABLED_MARKER)
    args.append(RUNNER)
    try:
        result = adb("shell", shlex.join(args), timeout=330 if physical_push else 175, check=False)
    except subprocess.TimeoutExpired:
        raise RuntimeError("Signed release instrumentation timed out") from None
    trace = result.stdout.decode(errors="replace").replace(password, "<fixture-password>")
    (output / "instrumentation.log").write_text(trace)
    if result.returncode != 0 or "OK (1 test)" not in trace or not all(marker in trace for marker in markers):
        raise RuntimeError("Signed release V2 smoke failed. See instrumentation.log")
    screenshot = adb("exec-out", "run-as", DRIVER, "cat", f"files/{filename}").stdout
    if not screenshot.startswith(PNG_MAGIC):
        raise RuntimeError("Missing signed release verified-server screenshot")
    (output / "verified-build.png").write_bytes(screenshot)


def verify_device(adb, serial, physical_push):
    emulator_serial = serial.startswith("emulator-")
    qemu = adb("shell", "getprop ro.kernel.qemu").stdout.strip() == b"1"
    if physical_push:
        if emulator_serial or qemu:
            raise RuntimeError("The Firebase delivery journey requires a dedicated physical Android handset")
        play = adb("shell", "pm path --user 0 com.google.android.gms", check=False)
        if play.returncode != 0 or not play.stdout.startswith(b"package:"):
            raise RuntimeError("The Firebase delivery journey requires Google Play Services on the handset")
    elif not (emulator_serial and qemu):
        raise RuntimeError("Use a disposable Android emulator for the signed release smoke")


def stop(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("apk", type=Path, help="signed production APK")
    parser.add_argument("daemon_file", type=Path, help="pinned OpenCode 2.4.5 archive or local candidate")
    parser.add_argument("--candidate-config", type=Path, help="launch settings for a local candidate executable")
    parser.add_argument("output", type=Path, help="new directory for smoke evidence")
    parser.add_argument("--serial", required=True, help="ADB serial for the dedicated test device")
    parser.add_argument("--version-name", required=True)
    parser.add_argument("--version-code", required=True, type=int)
    parser.add_argument("--driver", type=Path, default=APKS / "debug/app-debug.apk")
    parser.add_argument("--test-apk", type=Path, default=APKS / "androidTest/debug/app-debug-androidTest.apk")
    push_mode = parser.add_mutually_exclusive_group()
    push_mode.add_argument("--physical-push", action="store_true",
                           help="verify real Firebase delivery on a dedicated handset")
    push_mode.add_argument("--verify-push-disabled", action="store_true",
                           help="also verify the unavailable state on a release built without Firebase settings")
    args = parser.parse_args()
    sdk = os.environ.get("ANDROID_HOME") or os.environ.get("ANDROID_SDK_ROOT")
    if not sdk or not shutil.which("adb"):
        parser.error("Set ANDROID_HOME or ANDROID_SDK_ROOT and make adb available on PATH")
    tools = Path(sdk) / "build-tools/35.0.0"
    signal.signal(signal.SIGTERM, stop)

    def adb(*command, **options):
        return run("adb", "-s", args.serial, *command, **options)

    try:
        verify_device(adb, args.serial, args.physical_push)
        signatures = verify_apks(args, tools / "aapt", tools / "apksigner")
        args.output.mkdir(parents=True)
        (args.output / "signature.txt").write_bytes(signatures)
        profile = "firebase" if args.physical_push else "release"
        with (
            release_fixture(args.daemon_file, profile, args.candidate_config) as (port, password, fixture),
            installed_fixture(adb, args),
            fixture_endpoint(adb, port, args.physical_push) as url,
        ):
            exercise(adb, url, password, args.output, args.physical_push, args.verify_push_disabled, fixture)
        evidence = {
            "apk_sha256": hashlib.sha256(args.apk.read_bytes()).hexdigest(),
            "application_id": PACKAGE, "version_name": args.version_name, "version_code": args.version_code,
            "device_fingerprint": adb("shell", "getprop ro.build.fingerprint").stdout.decode().strip(),
            "oracle": fixture["oracle"], "daemon": fixture["daemon"], "daemon_sha256": fixture["binary_sha256"],
            "verified": (FIREBASE_VERIFIED if args.physical_push else
                         RELEASE_VERIFIED + (["Firebase unavailable"] if args.verify_push_disabled else [])),
        }
        report = args.output / "evidence.json"
        report.write_text(json.dumps(evidence, indent=2) + "\n")
        print(report)
    except (RuntimeError, OSError, subprocess.SubprocessError, ValueError, KeyError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
