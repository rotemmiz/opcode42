#!/usr/bin/env bash
# Run against an already open Android device or emulator, using an isolated debug package.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PACKAGE=dev.opcode42.app.e2e
TEST_PACKAGE="$PACKAGE.test"
TEST_NAMESPACE=dev.opcode42.app.e2e
ADB_BIN="${ADB:-adb}"
device=("$ADB_BIN")
if [[ -n "${ANDROID_SERIAL:-}" ]]; then device+=(-s "$ANDROID_SERIAL"); fi
if [[ "$("${device[@]}" get-state)" != device ]]; then
    echo "Open an Android emulator or connect a device and set ANDROID_SERIAL if needed." >&2
    exit 1
fi

case "${1:-mock}" in
    mock) mode=mock; test_class=OpenCodeFixtureTest ;;
    live)
        mode=live
        test_class=DaemonSmokeTest
        : "${ANDROID_E2E_PORT:?Set ANDROID_E2E_PORT to the port of a disposable local daemon}"
        ;;
    *) echo "Usage: $0 [mock|live] [test_method]" >&2; exit 2 ;;
esac

output_dir="${ANDROID_E2E_OUTPUT_DIR:-${TMPDIR:-/tmp}}"
mkdir -p "$output_dir"
output_dir="$(cd "$output_dir" && pwd)"
results="$(mktemp -d "$output_dir/opcode42-android-e2e.XXXXXXXX")"
echo "Android E2E output: $results"
mock_pid=
device_port=
recorder_bridge_pid=
recording_path="/data/local/tmp/${results##*/}.mp4"
recorder_pid=
cleanup() {
    if [[ -n "$recorder_bridge_pid" ]]; then
        if [[ "$recorder_pid" =~ ^[0-9]+$ ]]; then
            "${device[@]}" shell kill -INT "$recorder_pid" >/dev/null 2>&1 || true
        else
            kill "$recorder_bridge_pid" 2>/dev/null || true
        fi
        wait "$recorder_bridge_pid" 2>/dev/null || true
        if ! "${device[@]}" pull "$recording_path" "$results/screen.mp4"; then
            echo "Could not save the emulator recording. See $results/recorder.log." >&2
        fi
        "${device[@]}" shell rm -f "$recording_path" >/dev/null 2>&1 || true
    fi
    if [[ -n "$device_port" ]]; then
        "${device[@]}" reverse --remove "tcp:$device_port" >/dev/null 2>&1 || true
    fi
    if [[ -n "$mock_pid" ]]; then
        kill "$mock_pid" 2>/dev/null || true
        wait "$mock_pid" 2>/dev/null || true
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ "${ANDROID_E2E_SKIP_BUILD:-0}" != 1 ]]; then
    (cd "$ROOT/android" && ./gradlew -PandroidE2e=true :app:assembleDebug :app:assembleDebugAndroidTest)
fi
if [[ "$mode" == mock ]]; then
    (cd "$ROOT" && go build -buildvcs=false -o "$results/open-code-fixture" ./android/e2e/mock)
    "$results/open-code-fixture" -port-file "$results/port" >"$results/backend.log" 2>&1 &
    mock_pid=$!
    for ((i = 0; i < 100; i++)); do
        [[ -s "$results/port" ]] && break
        kill -0 "$mock_pid" 2>/dev/null || break
        sleep 0.1
    done
    if [[ ! -s "$results/port" ]]; then
        cat "$results/backend.log" >&2
        exit 1
    fi
    host_port="$(cat "$results/port")"
    username=
    password=fixture
else
    host_port="$ANDROID_E2E_PORT"
    username="${ANDROID_E2E_USERNAME:-}"
    password="${ANDROID_E2E_PASSWORD:-}"
fi

device_port="$("${device[@]}" reverse tcp:0 "tcp:$host_port" | tr -d '\r')"
if [[ ! "$device_port" =~ ^[0-9]+$ ]]; then
    echo "ADB reverse did not return an allocated device port." >&2
    exit 1
fi

"${device[@]}" install -r "$ROOT/android/app/build/outputs/apk/debug/app-debug.apk"
"${device[@]}" install -r "$ROOT/android/app/build/outputs/apk/androidTest/debug/app-debug-androidTest.apk"
"${device[@]}" shell pm clear "$PACKAGE" | grep -qx Success

if [[ "${ANDROID_E2E_RECORD:-0}" == 1 ]]; then
    recording_limit=180
    if [[ "$("${device[@]}" shell screenrecord --help 2>&1)" == *"remove the time limit"* ]]; then
        recording_limit=0
    fi
    "${device[@]}" shell "screenrecord --time-limit $recording_limit --bit-rate 2500000 '$recording_path' & pid=\$!; echo \$pid; wait \$pid" \
        >"$results/recorder.log" 2>&1 &
    recorder_bridge_pid=$!
    for ((i = 0; i < 50; i++)); do
        [[ -s "$results/recorder.log" ]] && break
        kill -0 "$recorder_bridge_pid" 2>/dev/null || break
        sleep 0.1
    done
    recorder_pid="$(head -n 1 "$results/recorder.log" | tr -d '\r')"
fi

selector="$TEST_NAMESPACE.$test_class"
if [[ -n "${2:-}" ]]; then selector="$selector#$2"; fi
# adb passes a single command line to Android's shell. Quote each value for that shell.
shell_arg() {
    local escaped="${1//\'/\'\\\'\'}"
    printf "'%s'" "$escaped"
}

app_test_started="$(date '+%m-%d %H:%M:%S.000')"
if ! "${device[@]}" shell "am instrument -w -r --no-window-animation \
    -e class $(shell_arg "$selector") -e url http://127.0.0.1:$device_port \
    -e username $(shell_arg "$username") -e password $(shell_arg "$password") \
    $TEST_PACKAGE/androidx.test.runner.AndroidJUnitRunner" | tee "$results/instrumentation.log" ||
    ! grep -Eq '^OK \([1-9][0-9]* tests?\)' "$results/instrumentation.log"; then
    "${device[@]}" exec-out screencap -p > "$results/device.png" || true
    "${device[@]}" logcat -d -t "$app_test_started" > "$results/logcat.txt" || true
    exit 1
fi
