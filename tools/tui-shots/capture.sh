#!/usr/bin/env bash
# capture.sh [mode...]
#   mode: one or more of "dark" "light" (default: both)
#
# For each mode: pins theme, ensures opencode daemon + fixture session are up,
# builds opcode-tui, runs every tape in tapes/, and collects PNGs into
# out/opcode42-<mode>/. The opcode-tui attaches to a local opencode daemon seeded
# with the same fixture-session.json that opencode's reference harness uses,
# enabling honest 1:1 visual comparison (same content, two front-ends).
#
# Usage:
#   ./capture.sh                # dark + light
#   ./capture.sh dark           # dark only
#   ./capture.sh dark light     # explicit
#
# Requirements: vhs, ttyd, ffmpeg, OpenCode 2.4.5, Python and Go on PATH.
set -euo pipefail
cd "$(dirname "$0")"

MODES=("$@")
[ ${#MODES[@]} -eq 0 ] && MODES=(dark light)

REPO_ROOT="$(cd ../.. && pwd)"
HARNESS_DIR="$(pwd)"
ORACLE="$(command -v opencode || true)"
if [[ -z "$ORACLE" ]]; then
  echo "Put OpenCode 2.4.5 on PATH before running this capture" >&2
  exit 1
fi

# ── 1. Build opcode-tui ───────────────────────────────────────────────────────
echo "▶ building opcode-tui …"
mkdir -p bin
go build -o bin/opcode-tui "$REPO_ROOT/cmd/opcode-tui"
echo "  ✓ bin/opcode-tui built"

# ── 2. Start a disposable released V2 daemon ────────────────────────────────
OPCODE_CAPTURE_STATE=$(mktemp -d)
export OPCODE_CAPTURE_STATE
daemon=
trap 'if [[ -n "$daemon" ]]; then kill "$daemon" 2>/dev/null || true; wait "$daemon" 2>/dev/null || true; fi; rm -rf "$OPCODE_CAPTURE_STATE"' EXIT
# shellcheck source=tools/tui-shots/env.sh
source ./env.sh
export OPENCODE_DISABLE_AUTOUPDATE=true OPENCODE_DISABLE_MODELS_FETCH=true
export OPENCODE_PASSWORD=rewrite-tui-fixture
unset OPENCODE_SERVER_PASSWORD OPENCODE_SERVER_USERNAME
mkdir -p "$HOME" "$XDG_CONFIG_HOME" out
case "$("$ORACLE" --version)" in
  2.4.5|'opencode v2.4.5') ;;
  *)
    echo "Put OpenCode 2.4.5 on PATH before running this capture" >&2
    exit 1
    ;;
esac
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
export OPCODE_CAPTURE_URL="http://127.0.0.1:$port"
(cd "$HARNESS_DIR/fixture" && exec "$ORACLE" serve --hostname 127.0.0.1 --port "$port") >out/daemon-v2.log 2>&1 &
daemon=$!
deadline=$((SECONDS + 20))
while ! curl -fsS --max-time 1 -u "opencode:$OPENCODE_PASSWORD" "$OPCODE_CAPTURE_URL/api/info" >/dev/null 2>&1; do
  if ! kill -0 "$daemon" 2>/dev/null || ((SECONDS >= deadline)); then
    echo "The released daemon failed to start. See out/daemon-v2.log." >&2
    exit 1
  fi
  sleep 0.1
done
python3 fixture-v2.py fixture-session.json "$HARNESS_DIR/fixture" > "$OPCODE_CAPTURE_STATE/fixture-v2.json"
"$ORACLE" session import --server "$OPCODE_CAPTURE_URL" --directory "$HARNESS_DIR/fixture" "$OPCODE_CAPTURE_STATE/fixture-v2.json"

# ── 3. Capture each mode ─────────────────────────────────────────────────────
for MODE in "${MODES[@]}"; do
  echo "▶ capturing mode=$MODE"
  bash seed-state.sh "$MODE" >/dev/null

  # Export OPCODE_THEME so VHS-spawned bash sessions can use $OPCODE_THEME in Type commands.
  case "$MODE" in
    dark)  export OPCODE_THEME="opcode42-dark" ;;
    light) export OPCODE_THEME="opcode42-light" ;;
  esac
  export OPENCODE_CLI_CONFIG_CONTENT="{\"theme\":{\"mode\":\"$MODE\"}}"

  rm -f out/*.png out/_*.gif

  for tape in tapes/[0-9]*.tape; do
    echo "  · $(basename "$tape")"
    env -u NO_COLOR TERM=xterm-256color COLORTERM=truecolor CLICOLOR_FORCE=1 \
      vhs "$tape" >"out/$(basename "$tape").log" 2>&1 || {
      echo "$(basename "$tape") failed. See out/$(basename "$tape").log." >&2
      exit 1
    }
  done

  DEST="out/opcode42-${MODE}"
  mkdir -p "$DEST"
  rm -f "$DEST"/*.png
  mv out/*.png "$DEST"/
  rm -f out/_*.gif
  echo "  → $(find "$DEST" -type f -name '*.png' | wc -l | tr -d ' ') shots in $DEST/"
done

echo "done."
