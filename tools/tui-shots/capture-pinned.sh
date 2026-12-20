#!/usr/bin/env bash
# Capture one shared transcript with the current Opcode TUI and OpenCode 2.4.5.
set -euo pipefail

if [[ $# != 2 ]]; then
  echo "usage: $0 <opencode-2.4.5> <output-directory>" >&2
  exit 2
fi

absolute() {
  printf '%s/%s\n' "$(cd "$(dirname "$1")" && pwd)" "$(basename "$1")"
}

V2="$(absolute "$1")"
mkdir -p "$2"
OUT="$(cd "$2" && pwd)"
HARNESS="$(cd "$(dirname "$0")" && pwd)"
REPO="$(cd "$HARNESS/../.." && pwd)"
STATE="$(mktemp -d)"
daemon=
trap 'if [[ -n "$daemon" ]]; then kill "$daemon" 2>/dev/null || true; wait "$daemon" 2>/dev/null || true; fi; rm -rf "$STATE"' EXIT

export OPENCODE_DISABLE_AUTOUPDATE=true OPENCODE_DISABLE_MODELS_FETCH=true
export OPENCODE_DISABLE_ADS=true
unset OPENCODE_PASSWORD OPENCODE_SERVER_PASSWORD OPENCODE_SERVER_USERNAME

SESSION_ID=ses_00000000000000000000000000
FIXTURE="$HARNESS/fixture-session.json"

python3 - "$REPO/conformance/rewrite/oracles.json" "$FIXTURE" "$V2" >"$OUT/oracles.json" <<'PY'
import hashlib
import json
import pathlib
import platform
import sys

manifest_path, fixture, executable = map(pathlib.Path, sys.argv[1:])
manifest = json.loads(manifest_path.read_text())
architecture = {"aarch64": "arm64", "x86_64": "x64"}.get(platform.machine(), platform.machine())
target = f"{platform.system().lower()}-{architecture}"

def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()

tag = "v2.4.5"
expected = manifest[tag]["archives"].get(target, {}).get("binary_sha256")
actual = sha256(executable)
if expected is not None and actual != expected:
    raise SystemExit(f"{tag} SHA-256 mismatch for {target}")
evidence = {"platform": target, "fixture_sha256": sha256(fixture), "oracles": {
    tag: {"binary_sha256": actual, "manifest_binary_digest_verified": expected is not None},
}}
print(json.dumps(evidence, indent=2))
PY

(cd "$REPO" && go build -o "$STATE/opcode-tui" ./cmd/opcode-tui)
cp -R "$HARNESS/fixture" "$STATE/workspace"

capture() {
  local name="$1"
  export HOME="$STATE/$name/home"
  export XDG_DATA_HOME="$STATE/$name/data" XDG_CONFIG_HOME="$STATE/$name/config"
  export XDG_STATE_HOME="$STATE/$name/state" XDG_CACHE_HOME="$STATE/$name/cache"
  mkdir -p "$HOME" "$XDG_CONFIG_HOME" "$STATE/$name"
  cd "$STATE/workspace"

  local port base
  export OPENCODE_PASSWORD=rewrite-tui-fixture
  local -a curl_args=(-fsS -u "opencode:$OPENCODE_PASSWORD")
  port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')"
  base="http://127.0.0.1:$port"
  [[ "$("$V2" --version)" == 2.4.5 ]]

  "$V2" serve --hostname 127.0.0.1 --port "$port" >"$OUT/$name-server.log" 2>&1 &
  daemon=$!
  for ((attempt=0; attempt<100; attempt++)); do
    if curl "${curl_args[@]}" --max-time 1 "$base/api/info" >"$STATE/$name/ready.json" 2>/dev/null; then
      break
    fi
    kill -0 "$daemon"
    sleep 0.1
  done
  python3 -c 'import json, sys; json.load(open(sys.argv[1]))' "$STATE/$name/ready.json"

  cd "$STATE/$name"
  python3 "$HARNESS/fixture-v2.py" "$FIXTURE" "$STATE/workspace" >fixture-v2.json
  "$V2" session import --server "$base" --directory "$STATE/workspace" fixture-v2.json >"$OUT/$name-import.log" 2>&1
  curl "${curl_args[@]}" "$base/api/session/$SESSION_ID/message" >"$STATE/$name/messages.json"
  if [[ "$name" == opcode42 ]]; then
    printf 'cd %q\nexec %q --no-anim --no-discover --url %q --dir %q --session %q --theme opcode42-dark\n' \
      "$STATE/workspace" "$STATE/opcode-tui" "$base" "$STATE/workspace" "$SESSION_ID" >launch
  else
    printf 'cd %q\nexec %q --server %q --session %q\n' \
      "$STATE/workspace" "$V2" "$base" "$SESSION_ID" >launch
  fi
  python3 - "$FIXTURE" "$STATE/$name/messages.json" >"$OUT/$name-seed.json" <<'PY'
import json
import pathlib
import sys

source, page = [json.loads(pathlib.Path(name).read_text()) for name in sys.argv[1:]]
served = page["data"]
expected_ids = [message["info"]["id"] for message in source["messages"]]
served_ids = [message["id"] for message in served]
if not expected_ids or sorted(served_ids) != sorted(expected_ids):
    raise SystemExit(f"Unexpected seeded message IDs: {served_ids}")

first = next(message for message in served if message["id"] == expected_ids[0])
tail = next(message for message in served if message["id"] == expected_ids[-1])
for stored, fixture_message in ((first, source["messages"][0]), (tail, source["messages"][-1])):
    expected = [part["text"] for part in fixture_message["parts"] if part["type"] == "text"]
    if stored["type"] == "user":
        actual = [stored["text"]]
        expected = ["\n".join(expected)]
    else:
        actual = [part["text"] for part in stored["content"] if part["type"] == "text"]
    if actual != expected:
        raise SystemExit("The daemon did not serve the first and last fixture messages intact")
print(json.dumps({"session_id": source["info"]["id"], "message_ids": expected_ids,
                  "first_and_last_text_verified": True}, indent=2))
PY

  cat >comparison.tape <<'TAPE'
Output transcript.gif
Output transcript.ascii
Set Shell "bash"
Set Width 1280
Set Height 800
Set FontSize 14
Set Padding 8

Hide
Type "bash ./launch"
Enter
Sleep 5s
Show
Ctrl+Alt+G
Sleep 1s
Screenshot transcript.png
Ctrl+G
Sleep 1s
Screenshot first-message.png
Sleep 500ms
TAPE
  env -u NO_COLOR TERM=xterm-256color COLORTERM=truecolor CLICOLOR_FORCE=1 \
    vhs comparison.tape >"$OUT/$name-vhs.log" 2>&1
  for file in transcript.png first-message.png transcript.gif transcript.ascii; do
    if [[ ! -s "$file" ]]; then
      echo "VHS did not create $file. See $OUT/$name-vhs.log" >&2
      exit 1
    fi
    cp "$file" "$OUT/$name-$file"
  done
  cp comparison.tape "$OUT/$name.tape"
  kill "$daemon"
  wait "$daemon" 2>/dev/null || true
  daemon=
}

capture opcode42
capture opencode-v2
printf 'Captured both terminals in %s\n' "$OUT"
