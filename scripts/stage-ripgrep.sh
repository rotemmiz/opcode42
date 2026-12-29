#!/usr/bin/env bash
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
source "$repo_root/scripts/fetch-release-asset.sh"
destination="$repo_root/.release-assets/ripgrep"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

version=16.0.0
base_url="https://github.com/BurntSushi/ripgrep/releases/download/$version"

stage() {
  local platform=$1 target digest name archive output notice
  # OpenCode 2.4.5 selects these assets on macOS and glibc Linux.
  # https://github.com/BurntSushi/ripgrep/releases/expanded_assets/16.0.0
  case "$platform" in
    darwin_amd64) target=x86_64-apple-darwin; digest=aa9183b0e0bfac03c5818895ad18b75001c402d230063898abfe5a58cd413caa ;;
    darwin_arm64) target=aarch64-apple-darwin; digest=5a145656d5067144001bfce6648767fd3254599aa736f1ffdb7fb907760b8ca1 ;;
    linux_amd64) target=x86_64-unknown-linux-musl; digest=54268ab4643c00a290a29b0086066d64b3f56236dd805ec64629a86f9bd29fd0 ;;
    linux_arm64) target=aarch64-unknown-linux-gnu; digest=0b0bddcfaf42be1f3c56bf929d70defd1a2d96f2577aecbd7029a3734ddb4740 ;;
  esac
  name="ripgrep-$version-$target"
  archive="$work/$name.tar.gz"
  output="$work/stage/$platform"
  fetch_release_asset "$base_url/$name.tar.gz" "$archive" "$digest"
  mkdir -p "$output"
  tar -xOzf "$archive" "$name/rg" > "$output/rg"
  test -s "$output/rg"
  chmod 755 "$output/rg"

  # The four release tarballs carry byte-identical license notices.
  if [[ "$platform" == darwin_amd64 ]]; then
    mkdir -p "$work/stage/licenses"
    for notice in COPYING LICENSE-MIT UNLICENSE; do
      tar -xOzf "$archive" "$name/$notice" > "$work/stage/licenses/$notice"
      test -s "$work/stage/licenses/$notice"
      chmod 644 "$work/stage/licenses/$notice"
    done
  fi
}

for platform in darwin_amd64 darwin_arm64 linux_amd64 linux_arm64; do
  stage "$platform"
done
fetch_release_asset "https://raw.githubusercontent.com/PCRE2Project/pcre2/pcre2-10.45/LICENCE.md" \
  "$work/stage/licenses/PCRE2-LICENCE.md" 9cf7ac6976099a1d856826d3ef1b093bd6b84489dc6100628ac79e740cf9885a
chmod 644 "$work/stage/licenses/PCRE2-LICENCE.md"

mkdir -p "$(dirname "$destination")"
rm -rf -- "$destination"
mv "$work/stage" "$destination"
