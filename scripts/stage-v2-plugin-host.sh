#!/usr/bin/env bash
set -euo pipefail

version=1.4.4
base_url="https://github.com/oven-sh/bun/releases/download/bun-v$version"
repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
source "$repo_root/scripts/fetch-release-asset.sh"
worker="$repo_root/packages/opcode42-plugin-host/v2-probe"
destination="$repo_root/.release-assets/v2-plugin-host"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

stage_bun() {
  local target digest name archive output="$work/artifacts/$1"
  # https://github.com/oven-sh/bun/releases/expanded_assets/bun-v1.4.4
  case "$1" in
    darwin_amd64) target=darwin-x64-baseline; digest=d4a155adfbfd09155eb3ba05c9e3a544f39297d7a68616d3c7759f67ab5c47dc ;;
    darwin_arm64) target=darwin-aarch64; digest=c240d7f0ccb90c263a849fcdb09b7ee62630d921348ed6aafda86b9d577bc510 ;;
    linux_amd64) target=linux-x64-baseline; digest=e0446eb55995772eb9894bebae9a6be368d985a8b9271ee124486f9946eedd76 ;;
    linux_arm64) target=linux-aarch64; digest=baa6bb36f51d6e58561e02bbea825038a9df454f673d6d776e8bbf86f8c7850e ;;
  esac
  name="bun-$target"
  archive="$work/$name.zip"
  fetch_release_asset "$base_url/$name.zip" "$archive" "$digest"
  mkdir -p "$output"
  unzip -p "$archive" "$name/bun" > "$work/bun"
  test -s "$work/bun"
  install -m 755 "$work/bun" "$output/bun"
}

for platform in darwin_amd64 darwin_arm64 linux_amd64 linux_arm64; do
  stage_bun "$platform"
done
fetch_release_asset "https://raw.githubusercontent.com/oven-sh/bun/bun-v$version/LICENSE.md" \
  "$work/artifacts/Bun-LICENSE.md" 362fe32c954ec829240bd7429c53d705eef08c6bfa45ffc2d02005f857cba4dd
chmod 644 "$work/artifacts/Bun-LICENSE.md"

bun="$work/artifacts/$(go env GOHOSTOS)_$(go env GOHOSTARCH)/bun"
stage="$work/artifacts/worker"
mkdir -p "$stage" "$work/home"
cp "$worker"/{worker.ts,codemode.ts,effect-tool.ts,browser-tunnel.ts,package.json,bun.lock} "$stage/"
(
  cd "$stage"
  env -i HOME="$work/home" PATH="$PATH" TMPDIR="$work" BUN_INSTALL_CACHE_DIR="$work/cache" \
    "$bun" install --frozen-lockfile --ignore-scripts --linker=hoisted --backend=copyfile \
    --registry https://registry.npmjs.org
  git apply "$worker/lazy-effect.patch"
  # The interpreter runs in its own process. Bundle its pinned dependencies once for all targets.
  env -i HOME="$work/home" PATH="$PATH" TMPDIR="$work" \
    "$bun" build ./codemode.ts --target=bun --format=esm --outfile="$work/codemode.ts"
  mv "$work/codemode.ts" ./codemode.ts
)

mkdir -p "$(dirname "$destination")"
rm -rf -- "$destination"
mv "$work/artifacts" "$destination"
