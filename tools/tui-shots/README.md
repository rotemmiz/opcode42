# Opcode42 TUI screenshot harness

Deterministic, repeatable screenshots of `opcode-tui` for design-system
reference and visual-diff regression against the OpenCode TUI. The harness
imports `fixture-session.json` into an isolated OpenCode 2.4.5 daemon and attaches
`opcode-tui` over V2. Stored transcript scenes run without model calls.

## Architecture

```
fixture-session.json   (stored reasoning, Markdown, tools, diffs and tasks)
       │
       │   opencode session import  (isolated V2 server)
       ▼
  opencode serve  (loopback, disposable port and state)
       │
       │   V2 HTTP and SSE
       ▼
  opcode-tui --url "$OPCODE_CAPTURE_URL" --session ses_00… --theme opcode42-dark/light
       │
       │   VHS tapes
       ▼
  out/opcode42-{dark,light}/NN-scene.png
```

Each tape pins `--theme` and `--no-anim`. The splash lane opens a fresh TUI
against the same daemon. Session scenes select the seeded session explicitly.

## Quick start

Place OpenCode 2.4.5 on `PATH` before running the scene capture.

```bash
cd tools/tui-shots
./capture.sh               # dark + light, all scenes
./capture.sh dark          # dark only
./capture.sh light         # light only
```

Output lands in `out/opcode42-{dark,light}/`.

## Pinned transcript comparison

From the repository root, use the pinned OpenCode 2.4.5 executable.

```bash
bash tools/tui-shots/capture-pinned.sh /path/to/opencode-2.4.5 /path/to/output
```

Opcode and the released OpenCode TUI attach to separate instances of the same stock V2 server. Both import the same transcript fixture into isolated local state. The script checks the version and verifies the executable’s SHA-256 where the oracle manifest pins it.

Each side produces first-message and tail PNGs, a GIF, ASCII frames, the VHS input tape and log, and a JSON report verifying the served transcript. The `capture-native-v2*.py` runners cover the interactive workflows and take the pinned release archive and an output directory. The PTY and resize runners also require Pexpect. The editor and selection runner uses GNU Screen and loopback OpenSSH for its additional lanes.

## Run the terminal gate against a local daemon

The terminal journeys default to the digest-pinned OpenCode 2.4.5 archive.
Select a local daemon by passing its executable in the same position and
supplying `--candidate-config`.

| Runner | Terminal evidence |
| --- | --- |
| `capture-native-v2.py` | Attach, workspace switching, prompts and inbox, decisions, diffs and revert |
| `capture-native-v2-load.py` | Stream pacing, interruption, reconnect, resize and standard PTY |
| `capture-native-v2-connect.py` | URL validation, masked Basic auth retry and saved reconnect |
| `capture-native-v2-editor-mouse.py` | External editor, mouse scrolling and copy, Screen selection and SSH |
| `capture-native-v2-attachments.py` | Unicode file mentions and a clipboard PNG |
| `capture-native-v2-tools.py` | Tool lifecycle on screen, event ordering and durable tool result |
| `capture-native-v2-extension.py` | Portable extension discovery, invocation, and RPC |
| `persistent-pty-v2-live.py` | Detach, replay, resize, observer takeover, and shell cleanup |

```bash
python3 tools/tui-shots/capture-native-v2.py /path/to/daemon /path/to/core-output --candidate-config /path/to/daemon.json
python3 tools/tui-shots/capture-native-v2-load.py /path/to/daemon /path/to/load-output --candidate-config /path/to/daemon.json
python3 tools/tui-shots/persistent-pty-v2-live.py /path/to/daemon /path/to/opcode-tui /path/to/pty-output --candidate-config /path/to/daemon.json
```

Use `--journey text-stream` to exercise live text, resizing, reconnect and
keyboard interruption with the scripted provider. The default run also checks
the shell and PTY workflows.

The connection runner keeps its `serve --mdns` CLI observation specific to
released OpenCode. The same picker and authentication assertions run in both
modes. LAN discovery has its own acceptance check.

This example launches the stock executable as a candidate. Set `version` to the exact version that the selected daemon returns.

```json
{
  "version": "2.4.5",
  "arguments": ["serve", "--port", "<port>", "--hostname", "127.0.0.1"],
  "password_env": "OPENCODE_PASSWORD"
}
```

Use a literal `<port>` argument so the harness can supply a disposable port. Configure the launcher to bind only to loopback and to honor the disposable Basic-auth password supplied through `password_env`. If the executable is a wrapper, have it `exec` the daemon in the same process. The harness uses isolated HOME and XDG directories and verifies the authenticated JSON version and process ID at `/api/info`.

Scripted-provider lanes pass their loopback provider configuration in `OPENCODE_CONFIG_CONTENT`. A candidate launcher can translate that configuration into its daemon's settings. The runners keep the same V2 requests and workloads and record the selected daemon, expected version, and executable hashes alongside their traces.

Run the load capture with `--journey scroll` to check reading position across a
long streaming reply. A real wheel gesture moves to earlier messages, the
fixture checks that those messages stay on the same rows, and End returns to
the latest reply. Use `--journey scroll-resize` to repeat the check after
making the terminal taller while reading the first loaded rows.

## Composer and terminal timing

Use the pinned archive, a locally built `opcode-tui`, and fresh output
directories. These client pairs share one daemon and one paced model workload.
To run them against a local daemon, add `--candidate /path/to/daemon
--candidate-config /path/to/daemon.json`. The archive still supplies the pinned
OpenCode TUI. The report records both client hashes and the selected daemon hash.
The captures sample idle, streaming, and streaming with a terminal resize.

```sh
python3 tools/tui-shots/capture-native-v2-latency.py /path/to/archive /path/to/opcode-tui /path/to/opcode-first \
  --pty-transport persistent --samples 10
python3 tools/tui-shots/capture-native-v2-latency.py /path/to/archive /path/to/opcode-tui /path/to/released-first \
  --pty-transport persistent --order released-first --samples 10
```

The default standard PTY lane measures Opcode. The persistent lane measures
both clients over the same transport. Each result includes raw samples, terminal
captures, workload and binary digests, and per-condition p50 and p95. Paint is
observed in the host terminal stream. Each run is a small calibration sample.
A failed journey makes the command exit nonzero. Its raw traces are retained
for diagnosis and the summary includes completed journeys only.

Run a separate resource capture with `--resources-only` to measure the client
process trees. It attaches each client from a fresh profile to the same
24-message transcript and records launch to its last visible marker. The
sampler then measures a two-second idle window and a two-second streaming
window with twelve resizes. CPU and RSS exclude the daemon and terminal driver.
Run equal numbers of both client orders and keep each raw report.

~~~sh
python3 tools/tui-shots/capture-native-v2-latency.py /path/to/archive /path/to/opcode-tui /path/to/resources-first \
  --resources-only --order opcode-first
python3 tools/tui-shots/capture-native-v2-latency.py /path/to/archive /path/to/opcode-tui /path/to/resources-second \
  --resources-only --order released-first
python3 tools/tui-shots/compare-native-v2-latency.py /path/to/resources-{first,second}/latency.json
~~~

The comparator checks workload and binary identity and client-order balance.
At ten or more pairs it adds an order-statistic interval for median paired
ratios. Compare startup traces on both terminals that answer the background
query and PTYs that leave it unanswered. Treat sampled CPU as a lower bound
when short-lived child processes can escape observation.

## Native OpenTUI widget

Run the widget fixture with Python, Pexpect, and the pinned release archive.

```bash
python3 tools/tui-shots/capture-native-v2-widget.py /path/to/opencode-darwin-arm64.zip /path/to/output
```

The runner verifies the archive digest and starts a local daemon with an
empty plugin catalog. To keep the pinned client and use a local daemon, add
`--candidate /path/to/daemon --candidate-config /path/to/daemon.json`. It registers the widget in the stock client's
disposable `$XDG_CONFIG_HOME/opencode/cli.json` and launches
`opencode --server "$URL" "$WORKSPACE"`.
[Oracle manifest](../../conformance/rewrite/oracles.json) · [Widget fixture](fixture-v2-widget/)

The runner sends F9 through the terminal and verifies the Solid widget updates
in the home footer. It uses a fixture password and makes no model calls. The
output includes the before and after screens, terminal input and output, and
the runtime and fixture digests.

## Side-by-side compare

```bash
./compare.sh dark    # montage opcode42 vs opencode reference for dark mode
./compare.sh light
```

Requires ImageMagick (`montage`) or `ffmpeg`. Without either, it lists path
pairs you can open manually.

## Scenes (matching opencode's numbering)

| # | file | surface |
|---|------|---------|
| 03 | home-empty | splash: wordmark + empty composer + chrome |
| 04 | prompt-text | composer with typed text |
| 06 | markdown-reasoning | top of transcript: reasoning block + markdown |
| 07 | tools-diff | edit diff (read/grep/glob/edit tools) |
| 08 | summary-table | bottom of transcript: markdown table + summary |
| 09 | write-bash-todos | write/code, bash output, todo list |
| 15 | slash-commands | `/` command menu |
| 16 | command-palette | `Ctrl+P` palette |
| 17 | model-list | `Ctrl+X m` |
| 18 | theme-list | `/themes` slash command |
| 19 | session-list | `Ctrl+X l` |
| 20 | agent-list | `Ctrl+X a` |
| 22 | timeline | `Ctrl+X g` |
| 23 | status | `Ctrl+X s` |

## opcode-tui keybindings (vs opencode's `Ctrl+X`)

opcode-tui also uses `Ctrl+X` as leader key:

| Action | opcode-tui | opencode |
|--------|-----------|---------|
| Sessions | `Ctrl+X l` | `Ctrl+X l` |
| New session | `Ctrl+X n` | `Ctrl+X n` |
| Models | `Ctrl+X m` | `Ctrl+X m` |
| Agents | `Ctrl+X a` | `Ctrl+X a` |
| Timeline | `Ctrl+X g` | `Ctrl+X g` |
| Status | `Ctrl+X s` | `Ctrl+X s` |
| Command palette | `Ctrl+P` | `Ctrl+P` |
| Theme list | `/themes` slash cmd | `Ctrl+X t` |

## Adding scenes

- New scene: add keystrokes + `Screenshot out/NN-name.png` to a tape in `tapes/`.
- New content: edit `fixture-session.json` directly. Each capture imports it into fresh state.

## Requirements

- `vhs` (+ `ttyd`, `ffmpeg`) — install with `brew install vhs`
- `opencode` 2.4.5 — see `conformance/rewrite/oracles.json`
- Go toolchain specified in `go.mod`
- `curl` — for daemon health-check polling

## Reference

- opencode's reference harness: `../../screenshots-harness/`
- plan 08c §V.1 — the mandate for this harness
- Theme --flag: `cmd/opcode-tui/main.go`, `internal/tui/model.go` `Config.Theme`
