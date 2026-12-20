# Android end-to-end tests

## Run against released OpenCode V2

Run from the repository root with JDK 17, Android SDK 35, current Android platform-tools, Python 3, and Git. Start an Android emulator or connect an unlocked device with USB debugging. Select its serial from `adb devices -l` and use the OpenCode 2.4.5 archive for your host from the [oracle manifest](../../conformance/rewrite/oracles.json). An extracted executable also works on hosts where the manifest pins its binary checksum.

```sh
ANDROID_SERIAL=emulator-5554 \
  ANDROID_E2E_V2_ORACLE=/path/to/opencode-darwin-arm64.zip \
  scripts/android-e2e.sh v2
```

Pass a test selector such as `v2` each time you run the script.

On macOS, set `JAVA_HOME=$(/usr/libexec/java_home -v 17)` if your shell selects a different JDK.

The runner verifies the release checksum and starts two authenticated loopback servers in temporary Git workspaces with separate data directories. Android emulators reach the servers through `10.0.2.2`, and physical devices use `adb reverse`. Set `ANDROID_E2E_ADB_REVERSE=1` if the emulator's host loopback route is unavailable. The app rejects a wrong password, displays `V2 · 2.4.5`, switches between projects on one endpoint, and reads both ends of a paginated transcript. It switches between saved endpoints that reuse a session ID for different content. The test runner then force-stops the app and launches it again without supplying credentials to verify that the selected endpoint and credentials survive process restart.

The same run exercises session creation, rename, archive, restore, fork, and delete from fresh app data against the same seeded servers. It creates through the installed app's session repository using the alternate project, then drives the remaining actions from the UI. Fresh server reads verify each durable change and confirm that the fork preserved history. Use `scripts/android-e2e.sh v2-write` with the same environment to run only this journey.

Use `scripts/android-e2e.sh v2-stream` with the same environment and Go installed to exercise streaming. The fixture starts one clean release server and the local scripted benchmark provider. The APK sends its first prompt from the draft, renders partial and completed text, queues and cancels a follow-up, and stops a later turn. Server reads verify the inbox, stored transcript, and turn outcomes. The results include the provider log and the workload digest and chunk delays in `v2-fixture.json`.

Use `scripts/android-e2e.sh v2-events` to exercise losing the live Chat event connection during a turn. A loopback proxy closes the APK's open SSE socket and rejects reconnects while the released server finishes the turn. The APK keeps an edited draft and shows one copy of each durable message after reconnecting. The results include the connection timeline in `event-proxy.jsonl`.

Use `scripts/android-e2e.sh v2-events-tool` to observe a paced native `shell` tool. The APK checks the command while the turn is active and expands the completed card to compare its output with durable history. The proxy records the native tool frames in `native-tool-events.jsonl` with the disposable workspace path replaced by a fixture path.

Use `scripts/android-e2e.sh v2-usability` on API 30 or later for 160% system text, Android key events and caret edits, IME Back, and an accessible Send verified in durable history. Set `ANDROID_E2E_TALKBACK=1` on a dedicated test device with TalkBack installed and its default gesture bindings. The runner drives one-finger swipes and a double tap through the touchscreen on a touch-enabled Android emulator. On a physical device, follow the runner's gesture prompts when they appear. The test checks TalkBack focus moving onto Send, away and back, then verifies that a double tap away from Send submits the draft exactly once. The test restores the device settings it changes. Set `ANDROID_E2E_RECORD=1` to save a screen recording in the output directory. Verify spoken announcements by listening on the physical device during the journey.

Use `scripts/android-e2e.sh v2-catalog` with the same environment and Go installed to verify the chat pickers. The APK opens a seeded session, selects the named model, variant, and agent, and sends one prompt to the local scripted provider. The test reads the session and completed assistant message from OpenCode to verify all three selections, the reply, and token usage.

Use `scripts/android-e2e.sh v2-decisions` with the same OpenCode archive and device configuration to exercise forms and permissions on two release servers. The fixture seeds matching session, form, and permission IDs through the captured native APIs, with different form labels and permission resources. The APK submits a typed answer and saves an approval on the first endpoint, then switches to the second endpoint with a form still pending on the first. Server reads verify that cancelling the corresponding form and denying the permission on the second endpoint preserve the first endpoint’s pending form and saved approval. While the second session stays open, the test posts a new form through the native API and the APK receives it through SSE, copies an external link, and submits a verified acknowledgment.

Use `scripts/android-e2e.sh v2-media` on a phone, foldable or tablet emulator, or an unlocked device with Android 10 or later. The APK picks a PNG through DocumentsUI and backgrounds the same activity during the active turn. The loopback provider verifies the image digest before streaming, and the test checks the stored MIME type, filename and bytes, then verifies that the foreground chat catches up and keeps its unsent draft. A seeded transcript checks the visible reading position, draft text and session identity across display rotation or foldable emulator posture changes. On emulator images that report posture while keeping one display size, the test simulates the narrower cover display and restores the original size afterward.

On a tablet emulator with Android desktop windowing enabled, set `ANDROID_E2E_MULTIWINDOW=1` to also move the open chat into a narrower freeform window. The test requires the same Android task to enter multiwindow mode and checks the session, draft and visible transcript again. This exercises Android's desktop windowing mode and requires the System UI `desktopmode moveToDesktop` test command.

Run `scripts/android-e2e.sh v2-media-active-fold` on an open foldable Android emulator to exercise the hinge during a paced image turn. The runner calls the emulator console's fold and unfold commands when the APK reaches those steps. The APK verifies the real committed Android postures and uses a temporary narrower width on images with a single display size. It checks the active session and draft in both layouts, then verifies one prompt and reply and the exact image bytes in durable history. The results include `posture-controller.log`, recording the console commands.

Use `scripts/android-e2e.sh v2-workspace` with the same OpenCode archive and device configuration, plus Go installed. The APK checks the linked Git branch, opens the working-tree diff, and runs the configured `/review-fixture` command. It checks the selected turn's changes, stages and clears the file revert, then restages and commits it while the unrelated working-tree edit stays intact. It sends a selected file mention and verifies it on the server, then exports that turn through Android Share and imports the generated JSON through DocumentsUI into the second server.

To verify the workspace fixture without a device, run the host recipe. It checks the native wire responses and files across the same revert operations and compares the exported and imported transcript.

```sh
workspace_results="$(mktemp -d)"
python3 android/e2e/v2_fixture.py /path/to/opencode-darwin-arm64.zip "$workspace_results" \
  --profile workspace --verify-workspace
```

The host run writes `workspace-evidence.json` and exits. Omit `--verify-workspace` to leave the two seeded servers available to a device runner through the `connections` file.

Use `scripts/android-e2e.sh v2-pty` to exercise the standard terminal. The test resizes the viewport, checks Unicode output across reconnect, and verifies that OpenCode retains the exit code until the app removes the terminal.

Use `scripts/android-e2e.sh v2-persistent-pty` for the session-owned terminal on a host where OpenCode advertises `persistentPty`. The test detaches and reopens the same shell, checks that output is replayed once, verifies a viewport resize, and explicitly closes the shell. A second client can view the shell without taking control from the current controller.

Use `scripts/android-e2e.sh v2-push` with the same environment to verify Android's notification shade, tap, and clear behavior. The APK replays the encrypted permission and silent clear captured from OpenCode 2.4.5 into its production delivery code using a synthetic test-only registration. Tapping the posted notification opens the matching transcript on the saved server that received it, even while a different server with the same session ID is active. Back opens a fresh draft on the notification's server. The test also clears a posted update and verifies that earlier copies stay suppressed after recreating the delivery handler. The host [capture recipe](../../conformance/rewrite/capture_android_push.py) verifies release callback delivery over trusted loopback HTTPS. The device replay uses no FCM project or external relay. To replay a Go capture, run the capture recipe with the `pair` subcommand, save the paired result’s `candidate` object as its own JSON file, and pass that file in `ANDROID_E2E_PUSH_CAPTURE`.

Use the [physical-device runbook](physical-v2.md) for LAN discovery, live
dictation, spoken TalkBack, and native Firebase delivery. The
`v2-dictation` selector guides both microphone paths and the spoken TalkBack
check on a dedicated handset.

On a dedicated Android API 34 or newer emulator, run `scripts/android-e2e.sh v2-discovery`
with its `ANDROID_SERIAL` and the pinned release archive or a V2 candidate.
Both supported DNS-SD service types advertise one guest endpoint. The test
verifies the connection row stays visible after the first advertisement is
withdrawn and disappears after the last one is gone. It then reconnects
through the discovered guest address and verifies wrong and correct passwords,
the seeded session, and the server version. On a dedicated handset, set
`ANDROID_E2E_LAN_ADDRESS` to the fixture host's private address on the test
Wi-Fi network to run the direct discovery journey instead. See the
[physical runbook](physical-v2.md#lan-discovery) for setup and evidence.

The API 35 Android E2E workflow gates the V2 connection, read, session-management, and streaming journeys. Download its `android-e2e-api35` artifact for the instrumentation logs, server logs, the binary and fixture digests, and the screen recording. For a local recording, set `ANDROID_E2E_RECORD=1` and open `screen.mp4` in the printed results directory.

## Run the V2 journeys against a local candidate

Use the same test selectors with a candidate executable and a JSON launch
file. Run the pinned release journeys separately using
`ANDROID_E2E_V2_ORACLE`.

```sh
ANDROID_SERIAL=emulator-5554 \
  ANDROID_E2E_V2_CANDIDATE=/path/to/local-opencode \
  ANDROID_E2E_V2_CANDIDATE_CONFIG=/path/to/daemon.json \
  scripts/android-e2e.sh v2
```

The example command and launch file use a local copy of the released OpenCode
executable as a runner control. For an Opcode candidate, set the exact build version
reported by its `/api/info` and use its launch arguments and password
environment variable.

```json
{
  "version": "2.4.5",
  "arguments": ["serve", "--hostname", "127.0.0.1", "--port", "<port>"],
  "password_env": "OPENCODE_PASSWORD"
}
```

The runner supplies the disposable port and password, a fresh Git workspace,
and isolated HOME and XDG directories. The candidate must listen on loopback
and accept Basic authentication as `opencode`. The runner checks the version
and PID returned by authenticated `/api/info`, then verifies HTTP 401 without
credentials. A wrapper should end with `exec` to preserve the daemon PID and
apply the scripted provider configuration from `OPENCODE_CONFIG_CONTENT` for
profiles that send prompts. Launch arguments appear verbatim in test
artifacts. Use the password environment variable for credentials.

The fixture retains the 2.4.5 protocol reference in `oracle`. The
`daemon` record identifies the selected runtime and build, and
`binary_sha256` fingerprints the supplied executable. When using a wrapper,
keep the daemon binary digest with your results as well. The app must display
the verified candidate build. The APK runs the same fixtures and assertions,
including password rejection, pagination, durable writes and reconnect.
For the workspace host recipe, pass the candidate executable in place of the
archive and add `--candidate-config /path/to/daemon.json` to `v2_fixture.py`.
Use the physical procedure for configured relay and Firebase delivery.

## Signed release APK smoke

The Android E2E job uses a disposable signer to build the normal minified
release package. It tests the production package through a separate debug
instrumentation driver on an empty emulator. The release workflow runs the
same check against both daemons on the signed artifact it will publish. The emulator
job runs separately from production signing.

To reproduce the smoke on a fresh emulator, build the separate test driver
and sign a release fixture before running the host script. Go builds the
local scripted model used for the prompt check. Use the pinned
OpenCode 2.4.5 archive for the stock run. For the Go run, pass the candidate
executable in place of the archive and add `--candidate-config /path/to/daemon.json`.

```sh
(cd android && ./gradlew -PandroidE2e=true :app:assembleDebug :app:assembleDebugAndroidTest)
scripts/build-android-release-fixture.sh v0.0.1-ci 1 /path/to/release-fixture
python3 scripts/android-release-smoke.py /path/to/release-fixture/opcode42-android-v0.0.1-ci.apk \
  /path/to/pinned-opencode-archive /path/to/new-result-directory \
  --serial emulator-5554 --version-name 0.0.1-ci --version-code 1
```

The runner verifies package, version and signature before install. It records
the APK and daemon digests, the verified server build screen, and test output
for Basic authentication, project selection, session pagination, and history
pagination. It submits a prompt in the signed app and verifies the displayed
reply against the daemon's durable history. Keep the three Opcode42 packages
absent on the emulator before the test. The runner removes the packages it installs.
For a fixture built without Firebase settings, add `--verify-push-disabled`
to check the unavailable state and the server's empty device list. Use the [signed physical Firebase
journey](physical-v2.md#firebase-delivery) with a configured release APK and
a dedicated handset.

## Historical V1 fixture suite

The `mock` and `live` modes preserve V1 device scenarios pending their V2 conversion. Use a V1-compatible checkout and Go (see `go.mod`) to run them.

```sh
ANDROID_SERIAL=emulator-5554 scripts/android-e2e.sh mock
ANDROID_SERIAL=emulator-5554 scripts/android-e2e.sh mock opensAndUsesTerminalAndReviewsSession
```

The shell script starts a fresh, loopback-only OpenCode fixture, connects it to the device with `adb reverse`, installs the test APKs, and invokes `AndroidJUnitRunner`. Each run uses its own port and an isolated `dev.opcode42.app.e2e` install with clean app data. The script prints the output directory for instrumentation and backend logs and captures logcat and a device screenshot on failure. The local emulator stays visible and open.

The fixture scripts responses locally so the suite can exercise user actions and error cases without provider accounts or model variability. A real OpenCode daemon is the reference for protocol compatibility.

| Area | Automated device journeys |
| --- | --- |
| Connection and settings | First-run setup, password-only Basic auth, theme, dynamic color, add a named server and working directory, switch, remove, reconnect |
| Composer and streaming | First prompt creates a session, an existing turn receives an SSE delta, stop, recovery after a failed request, daemon slash command, model/agent/variant selection, file mention completion |
| Provider catalog | Switch sessions in one workspace during a delayed 10,001-model catalog response, verify one scoped request and model/variant selection, record sampled app heap usage |
| Android system UI | Select files through DocumentsUI, remove duplicate attachments independently, confirm the uploaded payload, deny microphone access and continue typing |
| Session navigation and management | New session, rail and search, rename, fork, archive, delete, share link, copy, unshare, summarize |
| Review and tools | Session usage, diff and timeline sheets, revert, stash/add/load/delete, Markdown and tasks, subagent navigation, terminal open/initial resize/input/output/back |
| Agent interactions | Allow once, always allow, deny with feedback, select an answer, skip |

The file-picker journey requires API 29 or newer and the system DocumentsUI provider. The microphone permission journey requires an installed speech recognition service. The release checklist still includes live dictation, mDNS on a LAN, Firebase delivery and notification taps, fold/unfold and tablet layout transitions, cross-server recovery, and PTY reconnect. Existing JVM tests cover additional component and protocol behavior.

## Legacy daemon smoke

Start OpenCode or Opcode on loopback in a disposable project with temporary daemon data. The smoke test seeds a session via the daemon, then opens, renames and deletes it through the Android UI. It checks that the deleted session returns HTTP 404 and attempts cleanup on failure. The same APK and test method work against both daemons.

```sh
ANDROID_SERIAL=emulator-5554 ANDROID_E2E_PORT=4096 \
  ANDROID_E2E_USERNAME=opencode ANDROID_E2E_PASSWORD=fixture \
  scripts/android-e2e.sh live
```

Leave the credential variables unset for an unauthenticated local daemon. For Opcode, build `go build -o /tmp/opcoded ./cmd/opcoded` and run it from the disposable project with `OPCODE_DB` pointing to a temporary database, using `/tmp/opcoded --host 127.0.0.1 --port 4096`. For the pinned OpenCode 1.15.11 reference, use the archive in the [oracle manifest](../../conformance/rewrite/oracles.json) and start it with `opencode serve --hostname 127.0.0.1 --port 4096`. Use temporary XDG config, cache, data and state directories for either daemon.

On OpenCode 1.15.11 with default sharing, the session lookup after a successful UI delete timed out in one run and returned HTTP 404 on a fresh rerun. The same device test passed with `{"share":"disabled"}` in the disposable daemon's `$XDG_CONFIG_HOME/opencode/opencode.json`. Retain the daemon log alongside instrumentation output when comparing the two configurations.

## Switch Android integration testing to Opcode

1. Keep the fixture as the deterministic regression suite and run the real-daemon smoke against pinned OpenCode and a fresh Opcode build. Compare protocol results using the repo’s conformance suite.
2. Grow the live suite with a local deterministic model provider on each daemon. Exercise prompt/abort, message deltas through idle, permissions and questions, terminal resize and cursor resume, and session lifecycle across reconnection. Assert final UI and server state for each flow.
3. Exercise the project picker, branch display and working-tree diff against the new Opcode read routes. The session snapshot diff still requires server implementation. Verify prompt and provider configuration, including explicit and default model selection and variant handling. Confirm sharing setup and validate push registration and delivery separately against Opcode.
4. Make Opcode the default backend for integration testing once the extended live suite passes against both daemons, the fixture suite is green, and phone, foldable, tablet, and physical-device coverage is signed off. Roll out through Settings by adding the Opcode endpoint alongside the existing server, then switching the active connection. Validate existing session visibility before migration. Keep the previous endpoint available for rollback and switch it back to active if any critical journey regresses.
