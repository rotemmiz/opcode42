# Shared download and digest check for pinned release assets.
fetch_release_asset() {
  local url=$1 output=$2 expected=$3 checksum
  curl -q --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --retry 2 --max-time 120 --output "$output" "$url"
  if command -v sha256sum >/dev/null 2>&1; then
    checksum=$(sha256sum "$output")
  else
    checksum=$(shasum -a 256 "$output")
  fi
  if [[ ${checksum%% *} != "$expected" ]]; then
    printf 'SHA-256 mismatch for %s\n' "$url" >&2
    return 1
  fi
}
