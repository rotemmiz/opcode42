#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "Usage: $0 [path-to-pinned-opencode-2.4.5-archive]"
}

if [[ "$#" -eq 1 && ( "$1" == "--help" || "$1" == "-h" ) ]]; then
  usage
  exit 0
fi
if [[ "$#" -gt 1 ]]; then
  usage >&2
  exit 2
fi
if ! command -v bun >/dev/null || [[ "$(bun --version)" != 1.4.4 ]]; then
  echo 'The OpenCode 2.4.5 probe requires Bun 1.4.4 on PATH.' >&2
  exit 1
fi

probe="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$probe/../../.." && pwd)"
stage="$(mktemp -d "${TMPDIR:-/tmp}/opcode42-v2-plugin.XXXXXXXX")"
trap 'rm -rf "$stage"' EXIT
cp "$probe/package.json" "$probe/bun.lock" "$probe/worker.ts" "$probe/codemode.ts" "$probe/effect-tool.ts" "$probe/browser-tunnel.ts" "$stage/"
cp -R "$probe/fixtures" "$stage/"
mkdir "$stage/home"
(
  cd "$stage"
  env -i PATH="$PATH" HOME="$stage/home" BUN_INSTALL_CACHE_DIR="$stage/cache" \
    bun install --frozen-lockfile --ignore-scripts --registry https://registry.npmjs.org
)
(
  cd "$repo"
  OPCODE42_V2_PLUGIN_PROBE="$stage" go test -count=1 -run '^TestV2(PluginProbe|PluginColdCommonJS|CodeModeWorker|BuiltinBrowserSharesProcessNotPeerLifetime)$' -v ./internal/pluginbridge
)
if [[ "$#" -eq 1 ]]; then
  python3 "$probe/upstream.py" "$1" "$stage/fixtures/worktree"
fi
