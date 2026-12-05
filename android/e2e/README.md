# Android end-to-end tests

Run from the repository root with JDK 17, Android SDK 35, Go (see `go.mod`), and current Android platform-tools. Open an emulator window or connect an unlocked Android device with USB debugging. With multiple devices, select one using the serial from `adb devices -l`.

```sh
ANDROID_SERIAL=emulator-5554 scripts/android-e2e.sh
ANDROID_SERIAL=emulator-5554 scripts/android-e2e.sh mock opensAndUsesTerminalAndReviewsSession
```

On macOS, set `JAVA_HOME=$(/usr/libexec/java_home -v 17)` if your shell selects a different JDK.

AndroidX `AndroidJUnitRunner` runs the Kotlin JUnit tests on the device. AndroidX UI Automator drives the installed app through its normal UI, HTTP client, SSE stream and terminal WebSocket, and interacts with Android system screens.

The shell script starts a fresh, loopback-only OpenCode fixture, connects it to the device with `adb reverse`, installs the test APKs, and invokes `AndroidJUnitRunner`. Each run uses its own port and an isolated `dev.opcode42.app.e2e` install with clean app data. The script prints the output directory for instrumentation and backend logs and captures logcat and a device screenshot on failure. The local emulator stays visible and open.

The fixture scripts responses locally so the suite can exercise user actions and error cases without provider accounts or model variability. A real OpenCode daemon is the reference for protocol compatibility.

GitHub Actions boots an API 35 phone emulator in a virtual display while Gradle builds the APKs. The fixture suite starts when both are ready. Open the **Android E2E** workflow run and download the **android-e2e-api35** artifact to replay the Android screen and inspect the test logs. For a local recording, run the suite with `ANDROID_E2E_RECORD=1` and open `screen.mp4` in the printed output directory.

| Area | Automated device journeys |
| --- | --- |
| Connection and settings | First-run setup, password-only Basic auth, theme, dynamic color, add a named server and working directory, switch, remove, reconnect |
| Composer and streaming | First prompt creates a session, an existing turn receives an SSE delta, stop, recovery after a failed request, daemon slash command, model/agent/variant selection, file mention completion |
| Android system UI | Select files through DocumentsUI, remove duplicate attachments independently, confirm the uploaded payload, deny microphone access and continue typing |
| Session navigation and management | New session, rail and search, rename, fork, archive, delete, share link, copy, unshare, summarize |
| Review and tools | Session usage, diff and timeline sheets, revert, stash/add/load/delete, Markdown and tasks, subagent navigation, terminal open/initial resize/input/output/back |
| Agent interactions | Allow once, always allow, deny with feedback, select an answer, skip |

The file-picker journey requires API 29 or newer and the system DocumentsUI provider. The microphone permission journey requires an installed speech recognition service. The release checklist still includes live dictation, mDNS on a LAN, Firebase delivery and notification taps, fold/unfold and tablet layout transitions, cross-server recovery, and PTY reconnect. Existing JVM tests cover additional component and protocol behavior.

## Run against a real daemon

Start OpenCode or Opcode on loopback in a disposable project with temporary daemon data. The smoke test seeds a session via the daemon, then opens, renames and deletes it through the Android UI. It cleans up its session if the test fails. The same APK and test method work against both daemons.

```sh
ANDROID_SERIAL=emulator-5554 ANDROID_E2E_PORT=4096 \
  ANDROID_E2E_USERNAME=opencode ANDROID_E2E_PASSWORD=fixture \
  scripts/android-e2e.sh live
```

Leave the credential variables unset for an unauthenticated local daemon. For Opcode, build `go build -o /tmp/opcoded ./cmd/opcoded` and run it from the disposable project with `OPCODE_DB` pointing to a temporary database, using `/tmp/opcoded --host 127.0.0.1 --port 4096`. For the pinned OpenCode reference, see `OPENCODE_VERSION` in the conformance workflow and start it with `opencode serve --hostname 127.0.0.1 --port 4096`. Use temporary XDG config, cache, data and state directories for either daemon.

## Switch Android integration testing to Opcode

1. Keep the fixture as the deterministic regression suite and run the real-daemon smoke against pinned OpenCode and a fresh Opcode build. Compare protocol results using the repo’s conformance suite.
2. Grow the live suite with a local deterministic model provider on each daemon. Exercise prompt/abort, message deltas through idle, permissions and questions, terminal resize and cursor resume, and session lifecycle across reconnection. Assert final UI and server state for each flow.
3. Close the known API gaps. The current Opcode daemon returns HTTP 501 for `/project`, which Android uses to discover worktrees, and for `/vcs`, `/vcs/status`, and `/vcs/diff`, which power branch display and working-tree changes. Verify prompt and provider configuration, including explicit and default model selection and variant handling. Confirm sharing setup and validate push registration and delivery separately against Opcode.
4. Make Opcode the default backend for integration testing once the extended live suite passes against both daemons, the fixture suite is green, and phone, foldable, tablet, and physical-device coverage is signed off. Roll out through Settings by adding the Opcode endpoint alongside the existing server, then switching the active connection. Validate existing session visibility before migration. Keep the previous endpoint available for rollback and switch it back to active if any critical journey regresses.
