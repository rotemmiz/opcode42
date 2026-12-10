# OpenCode V2 release verification

[operations.tsv](operations.tsv) inventories all 205 operations from the
checksum-pinned [OpenCode 2.4.5 contract](openapi/v2.4.5.json). The
[oracle manifest](oracles.json) records source revision, digests, and archives.
The vendored contract retains its [MIT license](openapi/LICENSE).

```sh
python3 conformance/rewrite/generate.py
python3 conformance/rewrite/generate.py --check
```

The ledger records declaration status codes and authentication schemes.
An empty authentication column means the OpenAPI operation declares no scheme.
Fixture evidence can show additional runtime checks. Fixture links come from
operation IDs explicitly recorded by the upstream capture. A linked capture
documents one or more observed responses. `v2-native-opt-in` identifies native
Go routes with live candidate coverage. The candidate fixture column names the paired
runner to reproduce that evidence. Release qualification still requires all
applicable operation cases and client journeys.

## Behavior outside the OpenAPI operations

| Owner | Release workflow | Verification to close |
| --- | --- | --- |
| Core | Bootstrap, authentication, pairing, and discovery | Verify authenticated and unauthenticated startup, HTTP and TLS, origin checks, service discovery, actual credential scope, and configuration precedence. Compare macOS and Linux process and connection cleanup. |
| Core | Event delivery and recovery | Compare ordering and relevant filters for committed events. Exercise a live subscriber alongside a slow reader, overflow, disconnect, and authoritative list and history reconciliation. |
| Sessions and storage | Durable admissions and state migration | Compare admission and retry identities, surviving work, and event order through interruption and restart. Verify imported session and attachment identities, migration resume and conflicts, and old-binary rollback using a copied database. [Crash and restart](#crash-and-restart) · [Migration baseline](MIGRATION_BASELINE.md) |
| Workspace | Location and Git behavior | Exercise paths with spaces and Unicode, file and project scope, agent-driven changes, worktrees, symlinks, and diff and staged revert. |
| Terminal | Normal and persistent PTY | Compare connection tokens, binary frames, input, resize, exit, disconnection, replay cursors, terminal identity, and controller takeover. |
| Providers and tools | Prompt and tool execution | Compare scripted request shapes, streamed text and reasoning, tool calls and results, subagents, permissions and forms, retries, model selection, and media. Verify external integrations using equivalent fixture accounts where required. |
| Plugins | Runtime activation and ownership | Install the same pinned packages on both daemons, compare hooks and storage, Promise and Effect, RPC, client widgets, multi-workspace isolation, worker restart, and cleanup. |
| Release and clients | Unmodified clients and installed apps | Run released terminal, mini, desktop and web, supported service, stdio and ACP flows, published SDKs, and the same APK and Opcode TUI journeys against Go. Include physical Android notifications, discovery and accessibility. |
| Extended services | Jobs, notifications and optional services | Verify enabled and unavailable states, scheduling, notification clearing and taps, relay behavior, and remote integration behavior with fixture accounts. |
| Release and performance | Resource use and lifecycle | Verify restart, rollback and soak, count the daemon and all helpers, and compare matched workloads only after baseline thresholds are ratified. |

## Published SDK parity

The [SDK smoke runner](RELEASED_SDK_SMOKE.md) checks both published SDKs
against either the pinned release or a local candidate. It covers typed
authentication, history paging, SDK-side event filtering, and plugin RPC
across two locations.

## Discovery and location

The paired bootstrap fixture checks the released daemon and a local candidate
in disposable loopback workspaces. It verifies process identity, Basic and
query authentication, browser challenge behavior, and location identity across
plain directories, symlinks and Git worktrees.

```sh
python3 -B conformance/rewrite/v2_bootstrap_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/bootstrap-evidence.json
```

For the Go development listener, set `arguments` to
`["-experimental-v2", "-host", "127.0.0.1", "-port", "<port>"]`, set
`password_env` to `OPENCODE_PASSWORD`, and set `version` to the value from
`opcoded -version` in the [shared launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate).
The paired fixture runs in the conformance workflow. The persistent PTY
fixture verifies PTY capabilities separately.

The project catalog fixture uses the same launch settings. It verifies lazy
discovery, archived query validation, stable identity across linked checkouts
and clones, and persisted catalog state across restart.

```sh
python3 -B conformance/rewrite/v2_project_catalog_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/project-catalog-evidence.json
```

## Session reads

The session fixture uses the same launch settings and disposable seeded data
on both daemons. It verifies session detail, idle status, both page directions,
timestamp ties, cursor-only limits, and project and directory filters. The Go
test exercises in-flight and canceled runs against the shared registry.

```sh
python3 -B conformance/rewrite/v2_session_reads_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/session-reads-evidence.json
```

## Transcript history

The paired transcript fixture verifies native payloads, durable insertion order,
both page directions, session-scoped anchors, and cursor reuse after restart.
It seeds disposable native histories through the stock import endpoint and the
Go transcript table.

```sh
python3 -B conformance/rewrite/v2_transcript_history_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/transcript-history-evidence.json
```

Migration 0004 backfills legacy messages in their existing history order.
New messages retain their first committed sequence across updates. Legacy
projection reads existing message and part data using the same snapshot as
the page.

## Session creation and import

The paired fixture uses both daemons' native APIs to verify authenticated
session creation and import, parent and workspace resolution, native and
legacy transcript records, conflict precedence, and durable state after a
restart. Conflicting imports leave sessions, transcripts, and the project
catalog unchanged.

```sh
python3 -B conformance/rewrite/generate_session_write_schema.py --check
python3 -B conformance/rewrite/v2_session_write_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/session-write-evidence.json
```

## Server plugin feasibility

The [server plugin probe](../../packages/opcode42-plugin-host/v2-probe/README.md)
loads the unchanged 2.4.5 worktree fixture with a test-only Go/Bun worker and
the checksum-pinned released server. A local tool and hook fixture exercises
registration, nested Go storage callbacks, and cleanup on the worker.

## Live event feed

The event fixture opens multiple authenticated streams, checks the handshake and
heartbeat cadence, and compares committed create and import events across
subscribers. It checks that conflicting or repeated writes send no events and
that reconnect delivers future events with a fresh stream identity even when
the client supplies a prior event ID.

~~~sh
python3 -B conformance/rewrite/v2_event_bootstrap_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/event-feed-evidence.json
~~~

The Android workflow runs its saved-server and pagination journey against the
Go development listener after the released-server device suite.

## Raw event filters

The event filter runner uses authenticated HTTP subscriptions and compares the
results with the [released server recording](fixtures/event-filters-v2.4.5.json).
It checks default SSE message framing, event identity and order, scalar and
repeated type parameters, invalid query errors, and authentication precedence.
A separate session's final delete bounds the read on every stream.

```sh
python3 conformance/rewrite/capture_event_filters.py /path/to/archive /path/to/stock-evidence
python3 conformance/rewrite/capture_event_filters.py /path/to/daemon /path/to/candidate-evidence \
  --candidate-config /path/to/daemon.json
```

Use the [shared launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate)
for the candidate. Add `--record` on the pinned archive run to write a fresh
observation for fixture review.

## Prompt admission and inbox

The paired runner drives both daemons over HTTP and SSE with the same local
scripted provider. It checks ID retries, pending delivery modes, cancellation,
attachment validation, consumed receipts, and the queue across a process restart.
The wait probes compare an idle session, pending input without a worker, and a
real turn held at the provider until interruption commits.

~~~sh
python3 -B conformance/rewrite/v2_prompt_admission_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/prompt-admission-evidence.json
~~~

For these workflows, the Go candidate uses the shared launch arguments
~~~json
["--experimental-v2", "--hostname", "127.0.0.1", "--port", "<port>"]
~~~

## Forms and permissions

The paired runner reuses the Android decision seeds on the released binary and
the Go candidate. It compares form and permission ownership, typed conditional
answers, settlement conflicts, and which decisions survive daemon restart.

~~~sh
python3 -B conformance/rewrite/v2_decision_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/decision-evidence.json
~~~

## Scoped shell routes and model shell tools

Compare shell ownership, creation, exit and removal events, and retained
UTF-8 output pages against the pinned release.

~~~sh
python3 -B conformance/rewrite/v2_shell_fixture.py \
  --oracle /path/to/pinned/archive \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --output /path/to/shell-evidence.json
~~~

Run the same scripted shell tool through the Opcode TUI and verify the event
sequence, active state and final durable transcript. Add `--wire-only` on
hosts dedicated to daemon conformance.

~~~sh
python3 -B tools/tui-shots/capture-native-v2-tools.py \
  /path/to/opcoded /path/to/terminal-evidence --candidate-config /path/to/daemon.json
~~~

## Crash and restart

The [pinned restart contract](fixtures/v2-crash-restart-v2.4.5.json) records
what survives a daemon crash and how clients can recover. The runner starts
the existing scripted provider behind a loopback barrier. It completes one
turn, holds a second after the first text delta, and admits a third into
the inbox with execution disabled. It then sends SIGKILL to the isolated
daemon and reopens the same state and workspace on the same port.

```sh
python3 conformance/rewrite/capture_v2_crash_restart.py /path/to/opencode-2.4.5-archive /path/to/stock-evidence
python3 conformance/rewrite/capture_v2_crash_restart.py /path/to/opencode-2.4.5-archive /path/to/go-evidence \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json
```

Use the [shared launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate)
for the candidate. Both modes check process identity, Basic authentication,
the exact committed transcript prefix, and the pending admission receipt.
The runner sends the prior JSON event ID as a `Last-Event-ID` probe
and verifies a fresh stream with advancing durable session sequences.
A same-ID prompt retry preserves the
pending receipt. An explicit inbox update wakes it, marks the interrupted
step aborted, and delivers the queued prompt once. A second reopen verifies
that the recovered transcript remains unchanged. The observer also requires
exactly one provider request for each of the three prompts.

The runner keeps wire events, histories and provider-call markers in
`evidence.json`. It uses temporary daemon data and a private test repository.

## Persistent terminal handoff across restart

Use Node.js 22 or newer and a checksum-pinned release archive or a V2
candidate. The [pinned handoff contract](fixtures/v2-persistent-restart-v2.4.5.json)
covers the native process helper and session-owned terminal.

```sh
python3 conformance/rewrite/capture_v2_persistent_restart.py /path/to/opencode-2.4.5-archive /path/to/stock-evidence
python3 conformance/rewrite/capture_v2_persistent_restart.py /path/to/daemon /path/to/candidate-evidence \
  --candidate-config /path/to/daemon.json
```

The fixture prepares the live handoff, checks that retrying preparation keeps
the same ticket, and detaches the first WebSocket before sending SIGTERM. With
the HTTP listener stopped, a file barrier releases fresh output from the live
shell. The replacement receives the handoff through `OPENCODE_PTY_HANDOFF`
and opens a ticketed socket at the original byte cursor. It replays the
detached output once, keeps the original shell and helper process identities,
and continues the shell counter at the previously resized grid. Terminal
deletion and a separate shutdown of a live shell exercise cleanup. An
ownerless handoff is checked on a separate listener because OpenCode caches
that response.

The report keeps process identities, WebSocket checkpoints and byte offsets.
Handoff and WebSocket tickets stay out of it. Use the same
[candidate launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate)
as the other live fixtures. Use `--record` with the pinned release to save a
fresh normalized contract for review.

## Unattended automations across restart

The [pinned automation contract](fixtures/v2-automations-v2.4.5.json) covers
seven experimental routes for creating, listing, getting, pausing, resuming,
running, and deleting automations. The runner uses two disposable Git workspaces
and a private listener.

```sh
python3 conformance/rewrite/capture_v2_automations.py /path/to/opencode-2.4.5-archive /path/to/stock-evidence
python3 conformance/rewrite/capture_v2_automations.py /path/to/daemon /path/to/candidate-evidence \
  --candidate-config /path/to/daemon.json
```

Use the [shared launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate)
for the candidate. The fixture checks Basic authentication and verifies that
shell permission rules set to `deny` or `ask` prevent unattended side effects.
A shell barrier separates manual run admission from completion. The allowed
run writes its marker exactly once and keeps its original timer due time.
The runner stops the daemon cleanly before a one-shot timer is due, waits for
the due time to pass, and verifies the replacement runs it exactly once. The
fixture checks persisted outcomes across restart, intersecting session and
directory filters, and the effect of setting `automations: false` in one
workspace. After deleting the completed jobs, it restarts again and checks
that the deleted rows remain absent, the secondary workspace stays disabled,
and each marker still appears exactly once.

The runner writes sanitized `evidence.json` for each run and compares the
normalized result with the pinned contract by default. Add `--record` to the
stock command to save a fresh normalized observation for fixture review.

## Released CLI journeys

Use the pinned OpenCode 2.4.5 archive for the client. The runner starts an
isolated V2 endpoint and a local scripted provider. It verifies authentication
and scoped session listing through `opencode api`, JSON turn records through
`opencode run`, and keyboard input and completion through `opencode mini`.
The run lane checks inline file content and a fork that preserves its source.

```sh
python3 conformance/rewrite/capture_released_cli.py /path/to/archive /path/to/stock-evidence
python3 conformance/rewrite/capture_released_cli.py /path/to/archive /path/to/candidate-evidence \
  --candidate /path/to/daemon --candidate-config /path/to/daemon.json
```

The [shared launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate)
selects the server for the candidate lane. Both lanes keep the released client
fixed. Go builds the local scripted provider. The Mini journey uses Python
Pexpect and records the original terminal output. Select `--journey run` to
run the noninteractive CLI checks separately.

## Released service, stdio, and ACP

The transport fixture exercises the server's `serve --stdio` and
`serve --service` modes with disposable local state. It verifies the stdio
ready record and stdin lease, the managed service registration and read-only
discovery with the released CLI, Basic authentication, and listener cleanup.

```sh
python3 conformance/rewrite/capture_released_transports.py /path/to/archive /path/to/stock-evidence
python3 conformance/rewrite/capture_released_transports.py /path/to/archive /path/to/candidate-evidence \
  --candidate /path/to/daemon --candidate-config /path/to/daemon.json
```

The [shared launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate)
provides the base server arguments, with `--port <port>` and an optional
loopback IP for `--hostname`. The fixture supplies the mode flag, requests
an ephemeral port, and defaults the hostname to `127.0.0.1`. The client
archive stays pinned for discovery in both lanes. Server and client stderr
and the service registration stay in disposable state.

The released `opencode acp` command launches its own private server. Its
reference lane checks JSON-RPC initialization, session creation, a scripted
prompt, reply chunks, usage and EOF shutdown on that released backend. Use
`--journey acp` to run this reference separately.

## Released web browser

The browser fixture opens the V2 server's own web origin using a fresh Chromium
profile. It redeems a pairing link, opens the test Git project, types a Unicode
prompt, observes a partial and complete scripted reply, and reloads the direct
session URL. A separate authenticated HTTP read verifies the durable turn.

Use Node.js 20 or newer, Playwright Core 1.59.1, and a local Chrome or Chromium
executable. The driver intercepts direct page requests and WebSocket
connections outside the fixture origin.

```sh
npm install --prefix /path/to/browser-tools --ignore-scripts playwright-core@1.59.1
python3 conformance/rewrite/capture_released_web.py /path/to/archive /path/to/stock-evidence \
  --playwright /path/to/browser-tools/node_modules/playwright-core --browser /path/to/chromium
python3 conformance/rewrite/capture_released_web.py /path/to/archive /path/to/candidate-evidence \
  --playwright /path/to/browser-tools/node_modules/playwright-core --browser /path/to/chromium \
  --candidate /path/to/daemon --candidate-config /path/to/daemon.json
```

Use the pinned release archive in both lanes and the shared launch settings for
the candidate, bound to `127.0.0.1`. The selected daemon serves the UI, including
the deep session route. The fixture compares the root, deep route, and all observed bundled
assets with the pinned release running separately in the candidate lane. The
evidence includes asset digests, observed API statuses, and a transcript
screenshot. Pairing credentials, browser profiles, and daemon logs are
disposable. Add `--journey image` to exercise the browser's file chooser
with the same PNG as the Android test. The fixture verifies exact PNG bytes
in the saved attachment, the restored browser image, and the scripted model
request. Use `--journey decisions` to answer a native two-part question and
approve a separate, pending file-read permission with Allow once. The
fixture checks both V2 reply requests, confirms the stored answer and
cleared permission independently, and requires a fresh decision when
the same file-read request repeats. Use `--journey workspace` to review
tracked and untracked Git changes and exercise the released browser's
session-owned persistent terminal. It checks the scoped V2 diff and
unchanged checkout, terminal snapshot, ticketed WebSocket, distinct shell
output, and removal from the session and by ID after closing the tab. Terminal tickets,
query values, and raw terminal output are omitted from the evidence.
Additional web and packaged desktop journeys have their own release gates.

## Released Linux ARM64 desktop

Run the packaged OpenCode Desktop 2.4.5 client against a separate stock
server launched from the package's bundled CLI. The fixture checks the
desktop's built-in daemon and native renderer, then drives the actual X11
window through password rejection, authenticated server attachment, workspace
selection, and a scripted turn in a remote-only session.

Use the [pinned Linux ARM64 .deb](https://github.com/anomalyco/opencode/releases/download/v2.4.5/opencode-desktop-linux-arm64.deb),
a local Linux ARM64 Docker engine with the `ubuntu:24.04` image available,
Python 3, and the Go version specified in `go.mod`.

```sh
python3 conformance/rewrite/capture_released_desktop.py /path/to/opencode-desktop-linux-arm64.deb /path/to/stock-evidence
python3 conformance/rewrite/capture_released_desktop.py /path/to/opencode-desktop-linux-arm64.deb /path/to/candidate-evidence \
  --candidate /path/to/linux-arm64-daemon --candidate-config /path/to/daemon.json
```

The [shared launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate)
configures the candidate. The candidate must honor the loopback hostname,
the password environment variable, and the provider supplied through
`OPENCODE_CONFIG_CONTENT`. Both modes use the same pinned desktop package and
the repository's [scripted workload](../../bench/workloads/streamed-text.v1.json).

The runner verifies the package size and SHA-256. The container installs its
Ubuntu dependencies before disconnecting its Docker bridge. The app, two
daemons, and scripted model then run with loopback as the only interface and
with separate disposable state for the two daemons. The fixture publishes no
ports or host mounts. It uses Xvfb and Openbox at a fixed geometry, OCR to
check the visible renderer transitions, and real X11 events for input. The
stock Electron launch disables its own sandbox and GPU in the disposable
Docker container. The path capture uses Docker's ordinary `CAP_NET_RAW` in
that container's network namespace.

Evidence includes native screenshots, separate daemon identities, verified
persistent history and token usage, and loopback HTTP methods and paths
observed during the desktop turn. The request capture omits query strings,
headers, and bodies. The fixture requires the prompt and model traffic to hit
the expected ports, rejects any built-in sidecar mutation during the turn,
and reads the session independently from both daemons. The container and its
private logs are removed when the run exits.

### Desktop GUI plugin and RPC

The packaged desktop gets GUI extensions and their RPC client from its own
managed service. By default it starts the bundled daemon. The offline X11
fixture exercises both bundled startup and adoption of a running service.

```sh
python3 conformance/rewrite/capture_released_desktop.py /path/to/opencode-desktop-linux-arm64.deb \
  /path/to/gui-evidence --gui-rpc
python3 conformance/rewrite/capture_released_desktop.py /path/to/opencode-desktop-linux-arm64.deb \
  /path/to/managed-gui-evidence --gui-rpc --candidate /path/to/linux-arm64-daemon \
  --candidate-config /path/to/daemon.json
```

The runner configures the local [GUI fixture](fixtures/desktop-gui-rpc/),
checks the active plugin inventory and the exact CommonJS bundle digest,
then uses a real keyboard shortcut to invoke the renderer command. Evidence
includes the visible server-generated receipt, the single RPC observed on
the desktop's own listener, and independent authenticated readback of the
stored invocation.

In managed mode the runner starts the candidate with `--service` in the
same private state directory the desktop will use. It requires a private
`opencode/service.json` pointing to the authenticated loopback listener,
then verifies that the unmodified desktop adopts that exact process and
binary. The stable 2.4.5 package expects a managed-service version
matching its bundled CLI on initial startup. The fixture supports checking
that contract with the released CLI as a control before running it on Go.
