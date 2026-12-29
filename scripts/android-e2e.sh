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
fixture_profile=read
physical_dictation=0
case "${1:-}" in
    mock) mode=mock; test_class=OpenCodeFixtureTest ;;
    live)
        mode=live
        test_class=DaemonSmokeTest
        : "${ANDROID_E2E_PORT:?Set ANDROID_E2E_PORT to the port of a disposable local daemon}"
        ;;
    v2|v2-write|v2-stream|v2-catalog|v2-decisions|v2-workspace|v2-pty|v2-persistent-pty|v2-push|v2-media|v2-events|v2-events-tool|v2-usability|v2-dictation|v2-media-active-fold|v2-discovery)
        mode=v2
        test_class=OpenCodeV2SmokeTest
        case "$1" in
            v2-write) test_class=OpenCodeV2SessionWriteTest ;;
            v2-stream) test_class=OpenCodeV2StreamingTest; fixture_profile=stream ;;
            v2-events) test_class=OpenCodeV2EventGapTest; fixture_profile=events ;;
            v2-events-tool) test_class=OpenCodeV2ToolEventsTest; fixture_profile=events-tool ;;
            v2-catalog) test_class=OpenCodeV2CatalogTest; fixture_profile=catalog ;;
            v2-decisions) test_class=OpenCodeV2DecisionsTest; fixture_profile=decisions ;;
            v2-media) test_class=OpenCodeV2MediaTest; fixture_profile=media ;;
            v2-usability) test_class=OpenCodeV2UsabilityTest; fixture_profile=stream ;;
            v2-dictation) test_class=OpenCodeV2UsabilityTest; fixture_profile=stream; physical_dictation=1 ;;
            v2-media-active-fold) test_class=OpenCodeV2ActiveFoldTest; fixture_profile=media-active-fold ;;
            v2-workspace) test_class=OpenCodeV2WorkspaceTest; fixture_profile=workspace ;;
            v2-pty) test_class=OpenCodeV2TerminalTest ;;
            v2-persistent-pty) test_class=OpenCodeV2PersistentTerminalTest ;;
            v2-push) test_class=OpenCodeV2PushTest; fixture_profile=push ;;
            v2-discovery) test_class=OpenCodeV2DiscoveryTest; fixture_profile=lan ;;
        esac
        v2_candidate_config="${ANDROID_E2E_V2_CANDIDATE_CONFIG:-}"
        if [[ -n "${ANDROID_E2E_V2_CANDIDATE:-}" || -n "$v2_candidate_config" ]]; then
            if [[ -n "${ANDROID_E2E_V2_ORACLE:-}" ]]; then
                echo "Set either ANDROID_E2E_V2_ORACLE or the candidate settings." >&2
                exit 2
            fi
            v2_daemon="${ANDROID_E2E_V2_CANDIDATE:?Set ANDROID_E2E_V2_CANDIDATE to a local V2 executable}"
            : "${v2_candidate_config:?Set ANDROID_E2E_V2_CANDIDATE_CONFIG to the V2 candidate launch JSON}"
        else
            v2_daemon="${ANDROID_E2E_V2_ORACLE:?Set ANDROID_E2E_V2_ORACLE to the pinned OpenCode 2.4.5 release archive or binary}"
        fi
        ;;
    *) echo "Usage: $0 {v2|v2-write|v2-stream|v2-events|v2-events-tool|v2-catalog|v2-decisions|v2-workspace|v2-pty|v2-persistent-pty|v2-push|v2-media|v2-usability|v2-dictation|v2-media-active-fold|v2-discovery|mock|live} [test_method]" >&2; exit 2 ;;
esac

lan_address="${ANDROID_E2E_LAN_ADDRESS:-}"
discovery_method=
if [[ -n "$lan_address" && "$fixture_profile" != lan ]]; then
    echo "ANDROID_E2E_LAN_ADDRESS is only used by v2-discovery." >&2
    exit 2
fi
if [[ ( "$fixture_profile" == lan || "$physical_dictation" == 1 ) && -z "${ANDROID_SERIAL:-}" ]]; then
    echo "Set ANDROID_SERIAL to the dedicated device for $1." >&2
    exit 2
fi

if [[ "$("${device[@]}" get-state)" != device ]]; then
    echo "Open an Android emulator or connect a device and set ANDROID_SERIAL if needed." >&2
    exit 1
fi

if [[ "$fixture_profile" == lan ]]; then
    api_level="$("${device[@]}" shell getprop ro.build.version.sdk | tr -d '\r')"
    qemu="$("${device[@]}" shell getprop ro.kernel.qemu | tr -d '\r')"
    if [[ ! "$api_level" =~ ^[0-9]+$ ]]; then
        echo "Could not read the selected device's Android API level." >&2
        exit 2
    fi
    if [[ -n "$lan_address" ]]; then
        if [[ "$ANDROID_SERIAL" =~ ^emulator-[0-9]+$ || "$qemu" == 1 ]]; then
            echo "Select a dedicated physical handset for the Wi-Fi discovery journey." >&2
            exit 2
        fi
        if ! command -v dns-sd >/dev/null; then
            echo "The Wi-Fi discovery journey needs the host dns-sd proxy registration command." >&2
            exit 2
        fi
        if ! lan_address="$(PYTHONPATH="$ROOT/android/e2e" python3 -B -c \
            'from sys import argv; from v2_fixture import lan_address; print(lan_address(argv[1]))' "$lan_address")" ||
            [[ "$lan_address" == 127.0.0.1 ]]; then
            echo "Set ANDROID_E2E_LAN_ADDRESS to the host's private IPv4 address on the test Wi-Fi." >&2
            exit 2
        fi
        discovery_method=discoversOnWifiAndConnectsToTheAdvertisedEndpoint
        if [[ -n "${2:-}" && "$2" != "$discovery_method" ]]; then
            echo "The Wi-Fi discovery journey runs $discovery_method." >&2
            exit 2
        fi
    elif [[ ! "$ANDROID_SERIAL" =~ ^emulator-[0-9]+$ || "$qemu" != 1 || "$api_level" -lt 34 ]]; then
        echo "Select a dedicated local Android API 34 or newer emulator with ANDROID_SERIAL for the discovery journey." >&2
        exit 1
    else
        discovery_method=discoversBothServiceTypesAndConnectsToTheAdvertisedEndpoint
        if [[ -n "${2:-}" && "$2" != "$discovery_method" ]]; then
            echo "The emulator discovery journey runs $discovery_method." >&2
            exit 2
        fi
    fi
fi

talkback_mode=
dictation_method=
if [[ "$physical_dictation" == 1 ]]; then
    qemu="$("${device[@]}" shell getprop ro.kernel.qemu | tr -d '\r')"
    api_level="$("${device[@]}" shell getprop ro.build.version.sdk | tr -d '\r')"
    if [[ "$ANDROID_SERIAL" == emulator-* || "$qemu" == 1 || ! "$api_level" =~ ^[0-9]+$ || "$api_level" -lt 30 ]]; then
        echo "Select a dedicated physical handset on Android API 30 or newer for v2-dictation." >&2
        exit 2
    fi
    if [[ ! -t 0 ]]; then
        echo "Run v2-dictation in an interactive terminal with someone at the handset." >&2
        exit 2
    fi
    if ! "${device[@]}" shell pm path com.google.android.marvin.talkback | grep '^package:' >/dev/null; then
        echo "Install TalkBack on the dedicated handset before running v2-dictation." >&2
        exit 2
    fi
    dictation_method=dictatesThroughKeyboardAndAppAndSendsWithTalkBack
    if [[ -n "${2:-}" && "$2" != "$dictation_method" ]]; then
        echo "The physical dictation journey runs $dictation_method." >&2
        exit 2
    fi
    talkback_mode=manual
elif [[ "$test_class" == OpenCodeV2UsabilityTest && "${ANDROID_E2E_TALKBACK:-0}" == 1 ]]; then
    talkback_mode=manual
    if [[ "$("${device[@]}" shell getprop ro.kernel.qemu | tr -d '\r')" == 1 ]]; then
        talkback_mode=emulator
    fi
fi

if [[ "$test_class" == OpenCodeV2ActiveFoldTest ]]; then
    # The console changes the emulator's hinge sensor. Start only on an open foldable.
    if [[ "$("${device[@]}" shell getprop ro.kernel.qemu | tr -d '\r')" != 1 ]] ||
        ! "${device[@]}" shell cmd device_state state | grep -E "^Committed state:.*name='OPENED'" >/dev/null; then
        echo "The active fold journey needs an open foldable Android emulator." >&2
        exit 1
    fi
fi

output_dir="${ANDROID_E2E_OUTPUT_DIR:-${TMPDIR:-/tmp}}"
mkdir -p "$output_dir"
output_dir="$(cd "$output_dir" && pwd)"
results="$(mktemp -d "$output_dir/opcode42-android-e2e.XXXXXXXX")"
echo "Android E2E output: $results"
fold_size=
if [[ "$test_class" == OpenCodeV2ActiveFoldTest ]]; then
    fold_size="$("${device[@]}" shell wm size | tr -d '\r' | sed -n 's/^Override size: //p')"
    fold_size="${fold_size:-reset}"
fi
restore_fold_posture() {
    [[ -n "$fold_size" ]] || return 0
    if [[ "$instrumentation_finished" != 1 ]]; then
        "${device[@]}" shell am force-stop "$PACKAGE" >/dev/null 2>&1 || true
    fi
    local current attempt posture_restored=0 size_restored=0
    if "${device[@]}" emu unfold >> "$results/posture-controller.log" 2>&1; then
        for ((attempt = 0; attempt < 16; attempt++)); do
            if "${device[@]}" shell cmd device_state state | grep -E "^Committed state:.*name='OPENED'" >/dev/null; then
                posture_restored=1
                break
            fi
            sleep 0.25
        done
    fi
    current="$("${device[@]}" shell wm size | tr -d '\r' | sed -n 's/^Override size: //p')" || current=unavailable
    if [[ "${current:-reset}" != "$fold_size" ]]; then
        "${device[@]}" shell wm size "$fold_size" >> "$results/posture-controller.log" 2>&1 || true
    fi
    if current="$("${device[@]}" shell wm size | tr -d '\r' | sed -n 's/^Override size: //p')" &&
       [[ "${current:-reset}" == "$fold_size" ]]; then
        size_restored=1
    else
        echo "Unable to restore the foldable's original wm size override ($fold_size)." >&2
    fi
    [[ "$posture_restored" == 1 && "$size_restored" == 1 ]]
}

usability_snapshot=
instrumentation_finished=0
restore_usability_settings() {
    [[ -n "$usability_snapshot" && -f "$usability_snapshot" ]] || return 0
    if [[ "$instrumentation_finished" != 1 ]]; then
        "${device[@]}" shell am force-stop "$PACKAGE" >/dev/null 2>&1 || true
    fi
    local namespace key original current failed=0
    while IFS=$'\t' read -r namespace key original <&3; do
        if current="$("${device[@]}" shell settings get "$namespace" "$key" | tr -d '\r')" &&
           [[ "$current" == "$original" ]]; then
            continue
        fi
        if [[ "$original" == null ]]; then
            "${device[@]}" shell settings delete "$namespace" "$key" >/dev/null || failed=1
        else
            "${device[@]}" shell "settings put $namespace $key $(shell_arg "$original")" >/dev/null || failed=1
        fi
        if ! current="$("${device[@]}" shell settings get "$namespace" "$key" | tr -d '\r')" ||
           [[ "$current" != "$original" ]]; then
            echo "Unable to verify restoration of Android setting $namespace $key." >&2
            failed=1
        fi
    done 3< "$usability_snapshot"
    if [[ "$failed" == 1 ]]; then
        echo "Original Android settings are recorded in $usability_snapshot." >&2
        return 1
    fi
    rm -f "$usability_snapshot"
}

fixture_pid=
advertiser_pid=
device_port=
second_device_port=
recorder_bridge_pid=
recording_path="/data/local/tmp/${results##*/}.mp4"
recorder_pid=
dictation_ready=0
cleanup() {
    local status=$?
    if [[ "$talkback_mode" == emulator && "$instrumentation_finished" != 1 && -f "$results/talkback-controller.log" ]]; then
        talkback_touch 0 0 0 >> "$results/talkback-controller.log" 2>&1 || true
    fi
    restore_usability_settings || status=1
    if [[ "$dictation_ready" == 1 ]]; then
        "${device[@]}" shell run-as "$PACKAGE" rm -f files/talkback-spoken.ok >/dev/null || status=1
        "${device[@]}" shell pm revoke "$PACKAGE" android.permission.RECORD_AUDIO >/dev/null || status=1
    fi
    if ! restore_fold_posture; then
        echo "Unable to restore foldable geometry and posture. See $results/posture-controller.log." >&2
        status=1
    fi
    if [[ -n "$recorder_bridge_pid" ]]; then
        if [[ "$recorder_pid" =~ ^[0-9]+$ ]]; then
            "${device[@]}" shell kill -INT "$recorder_pid" >/dev/null 2>&1 || true
        else
            kill "$recorder_bridge_pid" 2>/dev/null || true
        fi
        wait "$recorder_bridge_pid" 2>/dev/null || true
        if ! "${device[@]}" pull "$recording_path" "$results/screen.mp4"; then
            echo "Could not save the device recording. See $results/recorder.log." >&2
        fi
        "${device[@]}" shell rm -f "$recording_path" >/dev/null 2>&1 || true
    fi
    if [[ -n "$device_port" ]]; then
        "${device[@]}" reverse --remove "tcp:$device_port" >/dev/null 2>&1 || true
    fi
    if [[ -n "$second_device_port" ]]; then
        "${device[@]}" reverse --remove "tcp:$second_device_port" >/dev/null 2>&1 || true
    fi
    if [[ -n "$advertiser_pid" ]]; then
        kill "$advertiser_pid" 2>/dev/null || true
        wait "$advertiser_pid" 2>/dev/null || true
    fi
    if [[ -n "$fixture_pid" ]]; then
        kill "$fixture_pid" 2>/dev/null || true
        wait "$fixture_pid" 2>/dev/null || true
    fi
    if [[ -n "$lan_address" || "$physical_dictation" == 1 ]]; then
        rm -f "$results/connections"
    fi
    if [[ "$physical_dictation" == 1 && "$status" != 0 ]]; then
        rm -f "$results/physical-usability.json"
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ "${ANDROID_E2E_SKIP_BUILD:-0}" != 1 ]]; then
    (cd "$ROOT/android" && ./gradlew -PandroidE2e=true :app:assembleDebug :app:assembleDebugAndroidTest)
fi

wait_for_fixture() {
    local filename="$1"
    local attempts="${2:-100}"
    local i
    for ((i = 0; i < attempts; i++)); do
        [[ -s "$filename" ]] && return
        kill -0 "$fixture_pid" 2>/dev/null || break
        sleep 0.1
    done
    cat "$results/backend.log" >&2
    echo "Fixture failed to become ready. See $results." >&2
    exit 1
}

if [[ "$mode" == mock ]]; then
    (cd "$ROOT" && go build -buildvcs=false -o "$results/open-code-fixture" ./android/e2e/mock)
    "$results/open-code-fixture" -port-file "$results/port" >"$results/backend.log" 2>&1 &
    fixture_pid=$!
    wait_for_fixture "$results/port"
    host_port="$(cat "$results/port")"
    username=
    password=fixture
elif [[ "$mode" == v2 ]]; then
    fixture_command=(python3 "$ROOT/android/e2e/v2_fixture.py" "$v2_daemon" "$results" --profile "$fixture_profile")
    if [[ "$fixture_profile" == lan ]]; then fixture_command+=(--lan-address "${lan_address:-127.0.0.1}"); fi
    if [[ -n "$v2_candidate_config" ]]; then fixture_command+=(--candidate-config "$v2_candidate_config"); fi
    "${fixture_command[@]}" >"$results/backend.log" 2>&1 &
    fixture_pid=$!
    wait_for_fixture "$results/connections" 300
    {
        read -r host_port
        read -r second_host_port
        read -r password
    } < "$results/connections"
    server_version="$(python3 - "$results/v2-fixture.json" <<'PYDATA'
import json
import sys
from pathlib import Path

print(json.loads(Path(sys.argv[1]).read_bytes())["daemon"]["version"])
PYDATA
)"
    username=
else
    host_port="$ANDROID_E2E_PORT"
    username="${ANDROID_E2E_USERNAME:-}"
    password="${ANDROID_E2E_PASSWORD:-}"
fi

reverse_port() {
    local port
    port="$("${device[@]}" reverse tcp:0 "tcp:$1" | tr -d '\r')"
    if [[ ! "$port" =~ ^[0-9]+$ ]]; then
        echo "ADB reverse did not return an allocated device port." >&2
        return 1
    fi
    printf '%s\n' "$port"
}

second_url=
if [[ -n "$lan_address" ]]; then
    base_url="http://$lan_address:$host_port"
    lan_details="$(python3 - "$results/v2-fixture.json" <<'PYDATA'
import json
import sys
from pathlib import Path

lan = json.loads(Path(sys.argv[1]).read_bytes())["lan"]
print(lan["service_name"], lan["service_type"], lan["session_id"], sep="\t")
PYDATA
)"
    IFS=$'\t' read -r lan_service_name lan_service_type lan_session_id <<< "$lan_details"
elif [[ "$mode" == v2 && "${ANDROID_E2E_ADB_REVERSE:-0}" != 1 &&
      "$("${device[@]}" shell getprop ro.kernel.qemu | tr -d '\r')" == 1 ]]; then
    # The Android emulator exposes the host's loopback through this address.
    base_url="http://10.0.2.2:$host_port"
    if [[ -n "$second_host_port" ]]; then second_url="http://10.0.2.2:$second_host_port"; fi
else
    device_port="$(reverse_port "$host_port")"
    base_url="http://127.0.0.1:$device_port"
    if [[ -n "${second_host_port:-}" ]]; then
        second_device_port="$(reverse_port "$second_host_port")"
        second_url="http://127.0.0.1:$second_device_port"
    fi
fi

"${device[@]}" install -r "$ROOT/android/app/build/outputs/apk/debug/app-debug.apk"
"${device[@]}" install -r "$ROOT/android/app/build/outputs/apk/androidTest/debug/app-debug-androidTest.apk"
"${device[@]}" shell pm clear "$PACKAGE" | grep -qx Success
if [[ "$physical_dictation" == 1 ]]; then dictation_ready=1; fi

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
method="${discovery_method:-${dictation_method:-${2:-}}}"
if [[ "$test_class" == OpenCodeV2UsabilityTest && "$physical_dictation" != 1 ]]; then
    method="${method:-editsUsingKeysDismissesImeAndSendsAtLargeFont}"
    if [[ "$method" == dictatesThroughKeyboardAndAppAndSendsWithTalkBack ]]; then
        echo "Run the assisted handset test with v2-dictation." >&2
        exit 2
    fi
fi
if [[ -n "$method" ]]; then selector="$selector#$method"; fi
# adb passes a single command line to Android's shell. Quote each value for that shell.
shell_arg() {
    local escaped
    escaped="$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"
    printf "'%s'" "$escaped"
}

talkback_touch() {
    # The console's mouse command produces touchscreen contacts on touch-enabled AVDs.
    local reply
    reply="$("${device[@]}" emu event mouse "$1" "$2" 0 "$3" | tr -d '\r')" || return 1
    printf '%s\n' "$reply"
    [[ "$reply" == OK ]]
}

relay_talkback_gesture() (
    local gesture="$1" start_x="$2" end_x="$3" y="$4" step x
    if [[ "$talkback_mode" == manual ]]; then
        if [[ "$gesture" == double-tap ]]; then
            printf 'Double tap once near the middle of the screen, away from Send.\n'
        else
            printf 'Swipe %s once with one finger on the device.\n' "$gesture"
        fi
        return
    fi
    printf '%s %s %s %s\n' "$gesture" "$start_x" "$end_x" "$y"
    trap 'gesture_status=$?
        if [[ "$gesture_status" != 0 ]]; then talkback_touch 0 0 0 || true; fi
        exit "$gesture_status"' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    if [[ "$gesture" == double-tap ]]; then
        talkback_touch "$start_x" "$y" 1 && talkback_touch "$start_x" "$y" 0 || return 1
        sleep 0.08
        talkback_touch "$start_x" "$y" 1 && talkback_touch "$start_x" "$y" 0
    else
        for ((step = 0; step <= 6; step++)); do
            x=$((start_x + (end_x - start_x) * step / 6))
            talkback_touch "$x" "$y" 1 || return 1
            sleep 0.015
        done
        talkback_touch "$end_x" "$y" 0
    fi
)

relay_dictation_prompt() {
    local answer
    case "$1" in
        'E2E request keyboard dictation')
            printf 'Tap the keyboard microphone and say: The blue kite crossed the garden.\n' >&2
            ;;
        'E2E request microphone permission')
            printf 'Allow microphone access when Android shows the permission dialog.\n' >&2
            ;;
        'E2E request app dictation')
            printf 'Say: A green boat crossed the river. The test will stop the app microphone after recognition.\n' >&2
            ;;
        'E2E request TalkBack attach focus')
            printf 'Touch Attach file once to give it TalkBack focus, and listen for its announcement.\n' >&2
            ;;
        'E2E request spoken TalkBack confirmation')
            printf 'Type heard if you used both microphones and heard TalkBack announce Attach file, the composer, and Send.\n' >&2
            if ! IFS= read -r -t 60 answer </dev/tty || [[ "$answer" != heard ]]; then
                echo "Physical dictation and spoken TalkBack confirmation was declined or timed out." >&2
                return 1
            fi
            "${device[@]}" shell run-as "$PACKAGE" touch files/talkback-spoken.ok >/dev/null || return 1
            printf 'Operator confirmed both microphones and the spoken TalkBack controls.\n' > "$results/spoken-confirmation.txt"
            ;;
    esac
}

relay_instrumentation() {
    if [[ "$test_class" != OpenCodeV2ActiveFoldTest && -z "$talkback_mode" ]]; then
        cat
        return
    fi
    local line command talkback_request='^E2E request TalkBack (left|right|double-tap) ([0-9]+) ([0-9]+) ([0-9]+)$'
    while IFS= read -r line; do
        printf '%s\n' "$line"
        line="${line%$'\r'}"
        if [[ -n "$talkback_mode" ]]; then
            if [[ "$physical_dictation" == 1 ]]; then relay_dictation_prompt "$line" || return 1; fi
            if [[ "$line" =~ $talkback_request ]]; then
                if [[ "$talkback_mode" == emulator ]]; then
                    relay_talkback_gesture "${BASH_REMATCH[@]:1}" >> "$results/talkback-controller.log" 2>&1 || return 1
                else
                    relay_talkback_gesture "${BASH_REMATCH[@]:1}"
                fi
            fi
            continue
        fi
        case "$line" in
            'E2E request emulator fold') command=fold ;;
            'E2E request emulator unfold') command=unfold ;;
            *) continue ;;
        esac
        {
            printf '%s %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$command"
            "${device[@]}" emu "$command"
        } >> "$results/posture-controller.log" 2>&1
    done
}

run_instrumentation() {
    local selected_class="$1" log="$2" extra_args="${3:-}"
    local started
    started="$(date '+%m-%d %H:%M:%S.000')"
    if ! "${device[@]}" shell "am instrument -w -r --no-window-animation \
        -e class $(shell_arg "$selected_class") -e url $(shell_arg "$base_url") \
        $extra_args $TEST_PACKAGE/androidx.test.runner.AndroidJUnitRunner" | relay_instrumentation | tee "$log" ||
        ! grep -Eq '^OK \([1-9][0-9]* tests?\)' "$log"; then
        "${device[@]}" exec-out screencap -p > "$results/device.png" || true
        "${device[@]}" logcat -d -t "$started" > "$results/logcat.txt" || true
        exit 1
    fi
}

connection_args="-e username $(shell_arg "$username") -e password $(shell_arg "$password")"
if [[ "$mode" == v2 ]]; then connection_args+=" -e serverVersion $(shell_arg "$server_version")"; fi
verify_advertisement() {
    local target="$1" attempt
    for ((attempt = 0; attempt < 3; attempt++)); do
        kill -0 "$advertiser_pid" 2>/dev/null || break
        if dns-sd -t 2 -L "$lan_service_name" "$lan_service_type" local. > "$results/bonjour-resolve.log" 2>&1 &&
            grep -Fq "can be reached at $target:$host_port " "$results/bonjour-resolve.log" &&
            grep -Fq 'path=/' "$results/bonjour-resolve.log" &&
            dns-sd -t 2 -Q "$target" A IN > "$results/bonjour-address.log" 2>&1 &&
            awk -v host="$target" -v ip="$lan_address" '$2 == "Add" && $5 == host && $NF == ip {found=1} END {exit !found}' \
                "$results/bonjour-address.log"; then
            return 0
        fi
    done
    echo "The host DNS-SD advertisement did not resolve to $base_url. See $results/bonjour*.log." >&2
    return 1
}
if [[ -n "$lan_address" ]]; then
    lan_target="opcode42-android-$host_port.local."
    dns-sd -P "$lan_service_name" "$lan_service_type" local. "$host_port" \
        "$lan_target" "$lan_address" path=/ > "$results/bonjour.log" 2>&1 &
    advertiser_pid=$!
    verify_advertisement "$lan_target"
    connection_args+=" -e lanServiceName $(shell_arg "$lan_service_name") -e lanSessionId $(shell_arg "$lan_session_id")"
elif [[ "$fixture_profile" == lan ]]; then
    connection_args+=" -e nativeDiscovery true"
fi
if [[ -n "$second_url" ]]; then connection_args+=" -e secondUrl $(shell_arg "$second_url")"; fi
if [[ "$test_class" == OpenCodeV2PushTest ]]; then
    push_fixture="$(python3 - "${ANDROID_E2E_PUSH_CAPTURE:-$ROOT/conformance/rewrite/fixtures/android-push-v2.4.5.json}" <<'PYDATA'
import base64
import json
import sys
from pathlib import Path

fixture = json.loads(Path(sys.argv[1]).read_bytes())
relay = fixture["relay"]
register = next(record["request"] for record in fixture["http"] if record["name"] == "register")
relay["phonePublicKey"] = register["publicKey"]
print(base64.b64encode(json.dumps(relay, separators=(",", ":")).encode()).decode())
PYDATA
)"
    connection_args+=" -e pushFixture $(shell_arg "$push_fixture")"
fi
if [[ "$test_class" == OpenCodeV2MediaTest && "${ANDROID_E2E_MULTIWINDOW:-0}" == 1 ]]; then
    connection_args+=" -e multiwindow true"
fi
if [[ "$test_class" == OpenCodeV2UsabilityTest ]]; then
    usability_keys=("system font_scale" "secure show_ime_with_hard_keyboard")
    if [[ -n "$talkback_mode" ]]; then
        connection_args+=" -e talkback true"
        usability_keys+=("secure enabled_accessibility_services" "secure accessibility_enabled")
    fi
    if [[ "$physical_dictation" == 1 ]]; then connection_args+=" -e physicalDictation true"; fi
    for item in "${usability_keys[@]}"; do
        read -r namespace key <<< "$item"
        original="$("${device[@]}" shell settings get "$namespace" "$key" | tr -d '\r')"
        printf '%s\t%s\t%s\n' "$namespace" "$key" "$original"
    done > "$results/android-settings-before.state"
    usability_snapshot="$results/android-settings-before.state"
fi
run_instrumentation "$selector" "$results/instrumentation.log" "$connection_args"
instrumentation_finished=1

write_physical_evidence() {
    local name="$1" journey="$2" android_release
    android_release="$("${device[@]}" shell getprop ro.build.version.release | tr -d '\r')"
    python3 - "$ROOT" "$results/$name" "$android_release" "$api_level" "$journey" <<'PYDATA'
import hashlib
import json
import subprocess
import sys
from pathlib import Path

root, evidence, release, api, journey = sys.argv[1:]
apk = Path(root) / "android/app/build/outputs/apk/debug/app-debug.apk"
record = {
    "revision": subprocess.check_output(["git", "-C", root, "rev-parse", "HEAD"], text=True).strip(),
    "apk_sha256": hashlib.sha256(apk.read_bytes()).hexdigest(),
    "android_release": release,
    "api_level": int(api),
    "journey": journey,
    "instrumentation": "instrumentation.log",
    "server": "v2-fixture.json",
}
if journey == "physical-dictation-talkback":
    record["spoken_confirmation"] = "spoken-confirmation.txt"
Path(evidence).write_text(json.dumps(record, indent=2) + "\n")
PYDATA
}

if [[ -n "$lan_address" ]]; then
    if ! grep -q '^E2E Verified direct LAN discovery ' "$results/instrumentation.log"; then
        echo "The APK did not verify direct Wi-Fi discovery. See $results." >&2
        exit 1
    fi
    write_physical_evidence physical-discovery.json direct-wifi-discovery
elif [[ "$physical_dictation" == 1 ]]; then
    if ! grep -q '^E2E verified physical dictation and spoken TalkBack' "$results/instrumentation.log" ||
        [[ ! -s "$results/spoken-confirmation.txt" ]]; then
        echo "The APK did not verify physical dictation and spoken TalkBack. See $results." >&2
        exit 1
    fi
    write_physical_evidence physical-usability.json physical-dictation-talkback
fi

if [[ "$test_class" == OpenCodeV2SmokeTest && -z "${2:-}" ]]; then
    # Exercise a fresh app process against the settings saved by the first phase.
    "${device[@]}" shell am force-stop "$PACKAGE"
    run_instrumentation "$TEST_NAMESPACE.OpenCodeV2SavedConnectionTest" "$results/instrumentation-reopen.log"
    # Give the independent mutation journey a clean app install while keeping the seeded servers.
    "${device[@]}" shell pm clear "$PACKAGE" | grep -qx Success
    run_instrumentation "$TEST_NAMESPACE.OpenCodeV2SessionWriteTest" "$results/instrumentation-write.log" "$connection_args"
fi
