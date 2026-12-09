# Android physical-device acceptance for OpenCode 2.4.5

Use a dedicated Android handset and a locally built APK from the revision being
qualified. Record the revision, APK SHA-256, Android release and API level, and
the tested input and accessibility service versions. The fixture writes the
pinned OpenCode version and executable digest to `v2-fixture.json`. Keep a
separate results directory for each journey.

The host needs the Android SDK, Python 3, Git, Go, curl, and jq. Set `oracle`
to the OpenCode 2.4.5 archive for the host from the
[oracle manifest](../../conformance/rewrite/oracles.json). Run the commands from
the repository root. Build a normal debug APK with JDK 17 and select the
physical handset by its ADB serial.

```sh
(cd android && ./gradlew :app:assembleDebug)
apk=android/app/build/outputs/apk/debug/app-debug.apk
shasum -a 256 "$apk"
adb -s "$serial" install "$apk"
```

Use an Android test profile without an existing `dev.opcode42.app.debug`
installation for the first-run connection. Verify the app opens on **Connect to
server**. The automated suites use the separate E2E app ID.

Run each journey in its own Bash session. Set `oracle` and `serial` in that
session, then initialize the fixture helpers. Exit the session at the end of
the journey to remove its ADB mapping and stop its host processes.

```sh
set -o pipefail
fixture_pid=
advertiser_pid=
device_port=
previous_font_scale=
cleanup() {
  if [ "$previous_font_scale" = null ]; then
    adb -s "$serial" shell settings delete system font_scale
  elif [ -n "$previous_font_scale" ]; then
    adb -s "$serial" shell settings put system font_scale "$previous_font_scale"
  fi
  if [ -n "$device_port" ]; then
    adb -s "$serial" reverse --remove "tcp:$device_port"
  fi
  if [ -n "$advertiser_pid" ]; then
    kill "$advertiser_pid" 2>/dev/null
    wait "$advertiser_pid" 2>/dev/null
  fi
  if [ -n "$fixture_pid" ]; then
    kill "$fixture_pid" 2>/dev/null
    wait "$fixture_pid" 2>/dev/null
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

start_fixture() {
  results=$(mktemp -d) || return
  python3 android/e2e/v2_fixture.py "$oracle" "$results" "$@" >"$results/fixture.log" 2>&1 &
  fixture_pid=$!
  local deadline=$((SECONDS + 180))
  while ((SECONDS < deadline)); do
    if [ -s "$results/connections" ]; then
      port=$(sed -n '1p' "$results/connections")
      password=$(sed -n '3p' "$results/connections")
      printf 'Results directory %s\n' "$results"
      return 0
    fi
    kill -0 "$fixture_pid" 2>/dev/null || break
    sleep 0.1
  done
  cat "$results/fixture.log" >&2
  return 1
}

connect_loopback() {
  start_fixture --profile stream || return
  device_port=$(adb -s "$serial" reverse tcp:0 "tcp:$port") || return
  base="http://127.0.0.1:$port"
  printf 'Connect the handset to http://127.0.0.1:%s\n' "$device_port"
}
oc() { curl --fail --silent --show-error --user "opencode:$password" "$@"; }
```

## LAN discovery

Use the host and handset on the same test Wi-Fi network. Set `lan_ip` to the
host's private IPv4 address on that network. The fixture verifies an
authenticated OpenCode process and creates **Android V2 LAN discovery fixture**.
On a macOS test host, run the automated journey with the isolated E2E app ID.

```sh
ANDROID_SERIAL="$serial" ANDROID_E2E_LAN_ADDRESS="$lan_ip" \
  ANDROID_E2E_V2_ORACLE="$oracle" ANDROID_E2E_RECORD=1 \
  scripts/android-e2e.sh v2-discovery
```

The runner uses the host's DNS-SD proxy because the released OpenCode server
rejects `serve --mdns`. The test connects over Wi-Fi and verifies the
advertised address, incorrect and correct passwords, the seeded session,
and the V2 build badge. Its results include `physical-discovery.json`, the
instrumentation and DNS-SD logs, the pinned server identity, and the recording.
The runner stops the advertisement and backend and removes the temporary
connection file on exit. Repeat with the normal debug APK using the steps
below when verifying the app ID and build intended for manual signoff.

### Manual verification

```sh
start_fixture --profile lan --lan-address "$lan_ip" || exit 1
dns-sd -P "opencode-$port" _http._tcp local. "$port" \
  "opcode42-android-$port.local." "$lan_ip" path=/ >"$results/bonjour.log" 2>&1 &
advertiser_pid=$!
```

1. On **Connect to server**, wait for **Nearby servers**, then tap
   `opencode-$port`. Confirm it fills in the selected LAN address and port.
2. Expand **Show advanced**, try a wrong password, and verify the credential
   error. Enter the one-time fixture password from line three of
   `connections`, then connect.
3. Open **Android V2 LAN discovery fixture** and verify **V2 · 2.4.5** under
   **Settings → Servers**. Save captures of the discovered row, the credential
   error, and the verified server.
4. Record that discovery was provided by the companion advertiser and exit
   the Bash session. This lane uses the LAN address directly.

For host-only fixture validation, pass `--lan-address 127.0.0.1` and leave
DNS-SD stopped. Keep `connections` local.

## Live dictation and TalkBack

For the guided handset run, use an unlocked Android API 30 or newer handset
with an English keyboard voice input service, app speech recognition, and
TalkBack with its default gestures. Open a host terminal with someone at the
handset.

```sh
ANDROID_SERIAL="$serial" ANDROID_E2E_V2_ORACLE="$oracle" ANDROID_E2E_RECORD=1 \
  scripts/android-e2e.sh v2-dictation
```

Follow the prompts for the keyboard microphone, the app microphone, and the
TalkBack swipes and double tap. Speak the phrases shown in the terminal. Answer
`heard` only after using both microphones and hearing TalkBack announce Attach
file, the composer, and Send. The test checks the recognized drafts, verifies
actual accessibility focus, and reads both submitted messages from their
separate V2 session histories.

The results include `physical-usability.json`, the operator confirmation,
the APK and pinned server identities, and the instrumentation log. Screen
recording captures the visual interaction. The operator confirmation records
what was heard. The runner restores the system settings it changes and revokes
microphone permission from the isolated test app. Record the keyboard, speech
recognizer, and TalkBack versions with the results.

### Manual verification

Start a scripted turn fixture and connect directly to its disposable reverse
mapping.

```sh
connect_loopback || exit 1
previous_font_scale=$(adb -s "$serial" shell settings get system font_scale | tr -d '\r')
adb -s "$serial" shell settings put system font_scale 1.6
```

1. Add the printed address to the handset and connect with the password from
   line three of `$results/connections`. Check that the larger font is active.
2. In a new draft, dictate a synthetic phrase with the keyboard microphone.
   Verify the phrase appears in the composer before any editing, send it, and
   wait for the completed scripted reply.
3. Start another session and dictate a different phrase using the app's
   **Dictate** and **Stop dictation** controls. Enable microphone access when
   prompted. Check the composer text, then enable TalkBack and return to the
   draft. Use actual left and right swipes to move accessibility focus.
   Confirm spoken labels for **Attach file**, the composer, and **Send**.
   Activate **Send** with a double-tap and verify the scripted reply.
4. Compare each sent phrase with server history. Repeat the history check for
   the other session ID and phrase. Record the observed speech and gesture
   results and a capture of each draft and completed reply. Restore the
   handset's TalkBack and microphone settings after the test.

```sh
oc "$base/api/session" | jq -r '.data[] | [.id, .title] | @tsv'
oc "$base/api/session/$session/message?order=asc" |
  jq -e --arg phrase "$phrase" '[.data[] | select(.type == "user") | .text] == [$phrase]'
```

Set `session` and `phrase` for each history check. After both checks, exit
the Bash session.
The automated [usability profile](README.md#run-against-released-opencode-v2)
provides repeatable large-font and keyboard evidence alongside this pass.

## Firebase delivery

Use a dedicated, unlocked handset with Google Play Services and only its
default Android user. For signed release acceptance, use an APK built with the
Firebase client for `dev.opcode42.app` and a configured test relay. Follow
the [release configuration instructions](../BUILD.md#v2-push-notifications)
and build the separate instrumentation driver from the tested revision.

```sh
(cd android && ./gradlew -PandroidE2e=true :app:assembleDebug :app:assembleDebugAndroidTest)
python3 scripts/android-release-smoke.py "$signed_apk" "$oracle" "$results" \
  --serial "$serial" --version-name "$version_name" --version-code "$version_code" --physical-push
```

Use a fresh results path and a handset without Opcode42 or its test driver
installed. The runner installs the separate driver and signed APK, grants
notification permission, and starts an authenticated, isolated OpenCode
fixture. It verifies native registration, a notification delivered while the
APK is backgrounded, the deep link to the seeded session, a silent clear, and
revocation. On exit it removes its temporary ADB mapping and apps. Keep the
relay's acceptance timestamps alongside the test evidence and omit tokens,
callback URLs, and ciphertext.

### Manual verification

For a normal debug build, use the private test Firebase and HTTPS relay
configuration from the [Android build instructions](../BUILD.md#v2-push-notifications).
The test Firebase Android app must match `dev.opcode42.app.debug`. The app
provisions with JSON `deviceID`, `token`, and `platform`. The relay must
accept that request under the test configuration and forward the unchanged
encrypted `box` and `deviceID` as FCM data, including silent clears.

Run `connect_loopback || exit 1` and add the printed address to the APK.
Open **Settings → Notifications**, leave **Pause this device** off,
and set **Notification level** to **Needs attention**. Wait until registration and the selected notification level appear in
Settings. The test session must appear in the app before triggering the
permission.

```sh
oc "$base/api/experimental/push" |
  jq -e '.data.devices | length == 1 and .[0].platform == "android" and (.[0].paused | not)'
workspace=$(oc "$base/api/location" | jq -er '.directory')
session=$(oc -H 'Content-Type: application/json' \
  -d '{"title":"Android FCM physical fixture","permissions":[{"action":"read","resource":"*","effect":"ask"}]}' \
  "$base/api/session" | jq -er '.data.id')
permission="$base/api/session/$session/permission"
resource="$workspace/fcm-fixture.txt"

ask() {
  jq -nc --arg id "$1" --arg resource "$resource" \
    '{id:$id,action:"read",resources:[$resource],save:[$resource]}' |
    oc -H 'Content-Type: application/json' --data-binary @- "$permission" |
    jq -e '.data.effect == "ask"'
}
settle() {
  status=$(oc -o /dev/null -w '%{http_code}' \
    -H 'Content-Type: application/json' -d '{"decision":"once"}' "$permission/$1/reply") || return
  [ "$status" = 204 ]
}
```

1. Open the test session once, then press **Home** to background the APK.
   Run `ask per_android_fcm_tap`. On the physical handset, verify the system
   shade contains the permission notification. Tap it and confirm the app
   opens **Android FCM physical fixture** on the saved endpoint. Settle that
   request with `settle per_android_fcm_tap`.
2. Background the app again and run `ask per_android_fcm_clear`. Verify the
   notification is present. From the host, run `settle per_android_fcm_clear`
   and verify that it disappears without opening the app. In **Settings →
   Servers**, remove the disposable endpoint while the fixture is still
   running so the app revokes its native registration. Verify the device list
   is empty using `oc "$base/api/experimental/push" | jq -e '.data.devices | length == 0'`.
3. Record the notification tap, correct endpoint and session, silent clear,
   and corresponding relay acceptance timestamps. Keep the Firebase
   credentials, callback URLs, tokens, ciphertext and fixture password out
   of artifacts. Exit the Bash session after the device has been revoked.
   The [loopback HTTPS capture](../../conformance/rewrite/capture_android_push.py)
   and the APK replay test remain reproducible separately from this journey.
