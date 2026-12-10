<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/logo-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/images/logo-light.svg">
    <img alt="Opcode42" src="docs/images/logo-light.svg" width="360">
  </picture>
</p>

# Opcode42

<p align="center">
  <a href="https://github.com/rotemmiz/opcode42/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/rotemmiz/opcode42/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://github.com/rotemmiz/opcode42/actions/workflows/conformance.yml"><img alt="Conformance" src="https://github.com/rotemmiz/opcode42/actions/workflows/conformance.yml/badge.svg"></a>
  <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/badge/license-MIT-blue.svg"></a>
</p>

A personal project to reimplement opencode in Go and bring coding sessions to Android.
Opcode42 includes a daemon, a Go terminal client, and a native Android app. They communicate
over the opencode HTTP, SSE, and WebSocket protocol.

## Features

**Daemon**
- HTTP/REST, SSE event bus, and WebSocket PTY. See the [pinned opencode contract](conformance/openapi-reference.json).
- Basic auth + `?auth_token=`, per-directory instance routing (`x-opencode-directory`)
- SQLite store (sessions / messages / parts), single static **CGO-free** binary
- Agent engine: LLM stream + tool loop, 14 built-in tools, permissions & questions
- Providers: Anthropic, OpenAI

**Ecosystem (opencode format)**
- MCP clients — stdio + StreamableHTTP/SSE + OAuth
- LSP servers (go.lsp.dev / jsonrpc2)
- Agents, commands, rules, skills, providers, plugins loaders
- Opt-in Node/Bun host for opencode-format TypeScript plugins

**Mobile (Android, primary client)**
- mDNS LAN discovery · streaming chat (markdown + syntax highlight + word-level diff)
- Embedded PTY terminal over WebSocket · FCM push notifications
- Adaptive triptych: phone → foldable → tablet

**SDKs** — generated from the OpenAPI contract: Go · Kotlin · Swift

**TUI** — Go Bubble Tea client for native OpenCode 2.4.5 REST, SSE and terminal WebSocket workflows

**Conformance** — self-diff gate vs real opencode; required-green on every API change

## Compatibility

| | opencode | Opcode42 |
|---|---|---|
| Wire protocol (REST/SSE/WS) | reference | targets the pinned contract |
| Config & resource formats | reference | opencode-format loaders |
| Web/desktop client | original | compatibility testing in progress |
| Mobile client | — | **Android (primary)** |
| TUI | original (TS) | Go (Bubble Tea v2) |

## Screenshots

The Material 3 Android app connects to an Opcode42 or opencode server.

[Build and install](android/BUILD.md) · [Android client guide](android/README.md)

All three screenshots show the same OpenCode coding session with its Kotlin diff expanded.
Select any image to open the full-resolution WebP.

<p align="center">
  <a href="docs/screenshots/android-redesign/tablet-chat.webp"><img src="docs/screenshots/android-redesign/tablet-chat.webp" width="760" alt="Tablet chat showing the sessions list, expanded Kotlin diff, and session details"></a>
  <br><sub>Tablet</sub>
</p>
<p align="center">
  <a href="docs/screenshots/android-redesign/phone-chat.webp"><img src="docs/screenshots/android-redesign/phone-chat.webp" width="174" alt="Phone chat showing the expanded Kotlin diff above the composer"></a>
  <a href="docs/screenshots/android-redesign/foldable-chat.webp"><img src="docs/screenshots/android-redesign/foldable-chat.webp" width="310" alt="Foldable chat showing the expanded Kotlin diff alongside session details"></a>
  <br><sub>Phone and foldable</sub>
</p>

## Architecture

```
                ┌───────────────────────────────────────┐
Android ────────┤ Opcode42 daemon (Go)                  ├── SQLite sessions and messages
Go TUI ─────────┤ HTTP, SSE, and WebSocket PTY          ├── Git and built-in tools
                │ Auth and directory routing            ├── MCP and LSP servers
                │ Model provider and tool loop          │
                │ Opt-in plugin host (Node/Bun)         ├── opencode-format plugins
                └───────────────────────────────────────┘
```

The Go daemon targets the [pinned opencode OpenAPI contract](conformance/openapi-reference.json).
The [conformance suite](conformance/) checks behavior against that baseline.

## Quick Start

**Prerequisite:** Go 1.26.3 or newer

```sh
git clone https://github.com/rotemmiz/opcode42
cd opcode42
make build          # outputs bin/opcoded
bash scripts/stage-pty-helper.sh "$(go env GOOS)_$(go env GOARCH)" bin  # persistent terminals
./bin/opcoded       # flags: --host, --port, --mdns, --version, ...
```

The daemon listens on `localhost:4096` by default. Clients authenticate via HTTP Basic or `?auth_token=base64(user:pass)` and route to per-directory instances using the `x-opencode-directory` header.

By default the daemon binds loopback only. Binding a non-loopback interface (`--host 0.0.0.0`, or `--mdns` which implies it) **requires** a password — set `OPENCODE_SERVER_PASSWORD` or the daemon refuses to start.

## Deployment & Packaging

Each tagged GitHub release includes a signed Android APK and daemon archives for macOS and Linux on amd64 and arm64. Extract the archive and keep the executable `opencode-pty` beside `opcoded` when installing. The helper is bundled for persistent terminals. The `release` workflow also builds multi-arch container images. PR CI verifies the Android release build and GoReleaser snapshot packaging. [Android release configuration](android/BUILD.md#github-release-apk)

```sh
# Container (binds 0.0.0.0, so a password is required):
docker run -d -p 4096:4096 -e OPENCODE_SERVER_PASSWORD=secret \
  ghcr.io/rotemmiz/opcode42:latest --host 0.0.0.0 --port 4096
```

The container uses a shell-free image. To create a persistent terminal in a container, specify an executable available inside that container.

Service unit templates live under [`packaging/`](packaging/): a hardened systemd unit (`packaging/systemd/opcoded.service`) and a macOS launchd agent (`packaging/launchd/dev.opcode42.daemon.plist`). For remote access, prefer Tailscale, an SSH tunnel, or a TLS-terminating reverse proxy (SSE needs unbuffered proxying) over an open port — see [`plans/13-remote-ops.md`](plans/13-remote-ops.md).

## Run Opcode TUI with OpenCode V2

With a released OpenCode 2.4.5 server listening on port 4096, launch the TUI from the repository root.

```sh
go run ./cmd/opcode-tui --url http://127.0.0.1:4096
```

Use the password prompt or `OPENCODE_PASSWORD` for authentication. `/workspaces` selects a project or worktree, and `/sessions` opens saved history. The terminal capture guide has the released-server verification commands. [TUI capture guide](tools/tui-shots/README.md)

### Custom TUI themes

Place `ocean.json` in `$XDG_CONFIG_HOME/opencode/themes/` or, when `XDG_CONFIG_HOME` is unset, `~/.config/opencode/themes/`. Restart the TUI, then choose `ocean` in `/themes`, pass `--theme ocean`, or set it in `cli.json` next to the themes directory.

```json
{
  "theme": { "name": "ocean", "mode": "system" }
}
```

Use `dark` or `light` to lock the mode. An explicit `--theme` overrides the configured name. Built-in names take precedence over files with the same name.

The loader accepts the flat OpenCode `defs` and `theme` format and maps the main, diff, syntax, and Markdown colors from OpenCode 2.4.5 `base`/`dark`/`light` themes, including hue and color references. Component state and contextual surfaces such as `@dialog` stay under Opcode42's styling. Theme files are read from the client configuration directory. [OpenCode theme directories](https://opencode.ai/docs/cli/theme/) · [Pinned V2 theme schema](https://github.com/anomalyco/opencode/blob/891bb1ba27226896e237752663fa4d9e5067ed1d/packages/theme/src/tui/schema.ts)

## Testing

```sh
make test                 # unit tests
make conformance          # conformance suite against TARGET= (default: localhost:4096)
make selfdiff             # opencode-vs-opencode self-diff gate
```

Or directly:

```sh
go test ./...
scripts/run-conformance.sh self
```

For Android unit tests and emulator journeys, see the [Android testing guide](android/BUILD.md#running-tests).

## Project Status

| Works | In progress |
|---|---|
| Daemon transport, auth, instance routing | Plugin host hardening |
| Agent engine + 14 built-in tools | Perf head-to-head vs opencode |
| MCP (stdio/HTTP/SSE) + LSP | Additional providers |
| Android client (6 feature modules) | TUI visual-parity finish |
| Conformance self-diff gate | |

Passing `make selfdiff` clean is required before merging any change that touches an API endpoint.

## License

MIT — see [LICENSE](LICENSE).

## Further Reading

- [`plans/00-masterplan.md`](plans/00-masterplan.md) — vision, frozen wire contract, build sequence
- [`CONTRIBUTING.md`](CONTRIBUTING.md) — git workflow, local CI gate, code style
- [`DEPENDENCIES.md`](DEPENDENCIES.md) — vetted library choices and rationale
- [`CLAUDE.md`](CLAUDE.md) — instructions for agents
