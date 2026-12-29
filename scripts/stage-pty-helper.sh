#!/usr/bin/env bash
set -euo pipefail

# The OpenCode v2.4.5 server pins @opencode/pty 0.6.0 (protocol 9).
# https://github.com/anomalyco/opencode/releases/expanded_assets/process-daemon-v0.6.0
version=0.6.0
base_url="https://github.com/anomalyco/opencode/releases/download/process-daemon-v$version"
repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

stage() {
  local target digest name archive checksum destination=$2
  case "$1" in
    darwin_amd64)
      target=x86_64-apple-darwin
      digest=2556704be7fad12750eed7b38d634386462897d6aeae5ad6cc735a2f9d03d6a5
      ;;
    darwin_arm64)
      target=aarch64-apple-darwin
      digest=e6cf840d0a680f530ce1c7b9302907d4b4a11c76bb598c76a0fa27a29fb64181
      ;;
    linux_amd64)
      target=x86_64-unknown-linux-musl
      digest=4b81a36832bc8b5c5e8b66ae13b75e16078d0e0e2a8ce11de58ea6f62aa2ef65
      ;;
    linux_arm64)
      target=aarch64-unknown-linux-musl
      digest=39de05542477fbeb7f1aef8f160b246fb86cc00bb69211be35e0a9e492c40ec2
      ;;
    *)
      printf 'Unsupported PTY helper target: %s\n' "$1" >&2
      return 2
      ;;
  esac
  name=opencode-pty-$version-$target
  archive=$work/$name.tar.gz
  curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --retry 2 --max-time 60 --output "$archive" "$base_url/$name.tar.gz"
  if command -v sha256sum >/dev/null 2>&1; then
    checksum=$(sha256sum "$archive")
  else
    checksum=$(shasum -a 256 "$archive")
  fi
  if [[ ${checksum%% *} != "$digest" ]]; then
    printf 'SHA-256 mismatch for %s\n' "$name.tar.gz" >&2
    return 1
  fi
  tar -xOzf "$archive" "$name/opencode-pty" > "$work/opencode-pty"
  tar -xOzf "$archive" "$name/LICENSE" > "$work/opencode-pty-LICENSE"
  test -s "$work/opencode-pty"
  test -s "$work/opencode-pty-LICENSE"
  mkdir -p "$destination"
  install -m 755 "$work/opencode-pty" "$destination/opencode-pty"
  install -m 644 "$work/opencode-pty-LICENSE" "$destination/opencode-pty-LICENSE"
}

case "$#" in
  0)
    for platform in darwin_amd64 darwin_arm64 linux_amd64 linux_arm64; do
      stage "$platform" "$repo_root/.release-assets/pty-helper/$platform"
    done
    ;;
  2) stage "$1" "$2" ;;
  *) echo "Usage: $0 [<goos>_<goarch> <output-directory>]" >&2; exit 2 ;;
esac
