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
over the OpenCode V2 HTTP, SSE, and WebSocket protocol.

## Features

**Daemon**
- HTTP/REST, SSE event bus, and WebSocket PTY. See the [pinned opencode contract](conformance/rewrite/openapi/v2.4.5.json).
- Basic auth and per-location project routing
- SQLite store (sessions / messages / parts), single static **CGO-free** binary
- Streaming agent engine with built-in tools, permissions, and questions
- Providers: Anthropic, OpenAI

**Ecosystem (opencode format)**
- MCP clients — stdio + StreamableHTTP/SSE + OAuth
- Loaders for agents, commands, rules, skills, providers, and plugins
- Bun host for OpenCode V2 plugins

**Mobile (Android, primary client)**
- mDNS LAN discovery · streaming chat (markdown + syntax highlight + word-level diff)
- Embedded PTY terminal over WebSocket · FCM push notifications
- Adaptive triptych: phone → foldable → tablet

**Go client** — native OpenCode V2 in [`sdk/go/v2`](sdk/go/v2/)

**TUI** — Go Bubble Tea client for native OpenCode 2.4.5 REST, SSE and terminal WebSocket workflows

**Conformance** — paired fixtures against released OpenCode 2.4.5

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
                │ Auth and directory routing            ├── MCP servers
                │ Model provider and tool loop          │
                │ Bun plugin host                        ├── OpenCode V2 plugins
                └───────────────────────────────────────┘
```

The Go daemon targets the [pinned opencode OpenAPI contract](conformance/rewrite/openapi/v2.4.5.json).
The [conformance suite](conformance/rewrite/) checks behavior against that baseline.

## Quick Start

Verify the release archive for your platform against the matching entry in `checksums.txt`. Extract it into its own directory and start the packaged daemon from there.

```sh
./opcoded
```

The daemon serves OpenCode V2 on `127.0.0.1:4096` by default. Set `OPENCODE_PASSWORD` to enable HTTP Basic authentication with the username `opencode`. The daemon requires a password when listening on a non-loopback address, including the default address selected by `--mdns`.

### Build from source

Use Go 1.26.3 or newer.

```sh
git clone https://github.com/rotemmiz/opcode42
cd opcode42
make build          # outputs bin/opcoded
bash scripts/stage-pty-helper.sh "$(go env GOOS)_$(go env GOARCH)" bin  # persistent terminals
./bin/opcoded
```

## Deployment & Packaging

The version-tag release workflow builds a signed Android APK, multi-arch images, and archives for macOS and Linux on amd64 and arm64. Keep the extracted files together so `opcoded` can find `opencode-pty` for persistent terminals, `rg` for text search, and `bun` plus `opcode42-plugin-host` for V2 plugins and Code Mode. The bundled Linux Bun uses glibc. Linux arm64 ripgrep also needs `libgcc_s.so.1`. The macOS Bun runtime requires macOS 13 or later. [Android release configuration](android/BUILD.md#github-release-apk)

```sh
docker run -d -p 4096:4096 \
  --mount type=volume,source=opcode42-data,target=/home/nonroot \
  --workdir /home/nonroot \
  -e OPENCODE_PASSWORD=secret \
  ghcr.io/rotemmiz/opcode42:latest --hostname 0.0.0.0 --port 4096
```

Reuse the `opcode42-data` volume when replacing the container to preserve the daemon’s database, blobs, and configuration.
The container uses a shell-free image. To create a persistent terminal in a container, specify an executable available inside that container.

Point the systemd or launchd template at `opcoded` in the extracted directory. The systemd template keeps the daemon’s data and configuration under `/var/lib/opcode42`. To give the system service write access to a project outside `/home`, grant the `opcode42` user filesystem access and add the project path to `ReadWritePaths` in a service drop-in. [systemd template](packaging/systemd/opcoded.service) · [launchd template](packaging/launchd/dev.opcode42.daemon.plist)

For remote access, keep the daemon on loopback behind an SSH tunnel or HTTPS reverse proxy, or bind it to a private VPN address. Set `OPENCODE_PASSWORD` for clients connecting over the network.

### Upgrade and rollback

Stop the daemon and back up its data directory and configuration before switching releases. The database defaults to `$XDG_DATA_HOME/opcode42/opcode42.db`, or `~/.local/share/opcode42/opcode42.db` when `XDG_DATA_HOME` is unset. If you set `OPCODE_DB`, back up the directory containing that database, including its `blobs` directory. Keep the previous archive extracted separately.

Start the new daemon with the same database path, URL, and password to keep saved client connections usable. To restore a backup, open a writable copy in its own data directory with the matching prior daemon and verify session history before reconnecting clients. The migration guide covers V1 export imports and converting V2 media before a downgrade. [Migration and rollback guide](conformance/rewrite/MIGRATION_BASELINE.md)

## Run Opcode TUI with OpenCode V2

With Opcode42 or OpenCode 2.4.5 listening on port 4096, launch the TUI from the extracted archive.

```sh
./opcode-tui --url http://127.0.0.1:4096
```

From the repository root, the equivalent command is `go run ./cmd/opcode-tui --url http://127.0.0.1:4096`.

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
make test                 # Go tests
make conformance          # pinned V2 contract and operation ledger
```

Run the paired fixture for an API change against the pinned release and the local Go daemon. [V2 conformance guide](conformance/rewrite/README.md)

For Android unit tests and emulator journeys, see the [Android testing guide](android/BUILD.md#running-tests).

## Project Status

| Works | In progress |
|---|---|
| Daemon transport, auth, instance routing | Plugin host hardening |
| Agent engine and built-in tools | Performance comparison with OpenCode |
| MCP (stdio/HTTP/SSE) | Additional providers |
| Android client (6 feature modules) | TUI visual-parity finish |

## License

MIT — see [LICENSE](LICENSE).

## Further Reading

- [`plans/00-masterplan.md`](plans/00-masterplan.md) — vision, frozen wire contract, build sequence
- [`CONTRIBUTING.md`](CONTRIBUTING.md) — git workflow, local CI gate, code style
- [`DEPENDENCIES.md`](DEPENDENCIES.md) — vetted library choices and rationale
- [`CLAUDE.md`](CLAUDE.md) — instructions for agents
