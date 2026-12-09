#!/usr/bin/env bash
set -euo pipefail

if [[ ( $# != 4 || ${1:-} != assemble ) && ( $# != 5 || ${1:-} != sign ) ]]; then
  echo "Usage: $0 assemble <vX.Y.Z tag> <version code> <unsigned APK>" >&2
  echo "       $0 sign <vX.Y.Z tag> <version code> <unsigned APK> <output directory>" >&2
  exit 2
fi

action=$1
tag=$2
version_code=$3
unsigned=$4
tag_pattern='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'
if [[ ! $tag =~ $tag_pattern ]]; then
  echo "Expected a v-prefixed semantic version tag, got $tag" >&2
  exit 2
fi
if [[ ! $version_code =~ ^[1-9][0-9]{0,9}$ ]] || ((version_code > 2100000000)); then
  echo "Android version code must be between 1 and 2100000000" >&2
  exit 2
fi
version_name=${tag#v}

if [[ $action == assemble ]]; then
  repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
  gradle_args=("-PandroidReleaseVersionName=$version_name" "-PandroidReleaseVersionCode=$version_code")
  if [[ -n ${ANDROID_RELEASE_FIREBASE_CONFIG_JSON:-} || -n ${ANDROID_RELEASE_PUSH_RELAY_PROVISION_URL:-} ]]; then
    push_resources=$(mktemp -d)
    trap 'rm -rf -- "$push_resources"' EXIT
    python3 "$repo_root/scripts/android-release-push-config.py" "$push_resources"
    gradle_args+=("-PandroidReleasePushResDir=$push_resources")
  fi
  unset ANDROID_RELEASE_FIREBASE_CONFIG_JSON ANDROID_RELEASE_PUSH_RELAY_PROVISION_URL
  (
    cd "$repo_root/android"
    ./gradlew :app:assembleRelease --no-daemon --stacktrace "${gradle_args[@]}"
  )
  mkdir -p -- "$(dirname -- "$unsigned")"
  cp -- "$repo_root/android/app/build/outputs/apk/release/app-release-unsigned.apk" "$unsigned"
  exit
fi

: "${ANDROID_RELEASE_KEYSTORE_BASE64:?Set the base64 Android release keystore}"
: "${ANDROID_RELEASE_STORE_PASSWORD:?Set the Android release keystore password}"
: "${ANDROID_RELEASE_KEY_ALIAS:?Set the Android release key alias}"
: "${ANDROID_RELEASE_KEY_PASSWORD:?Set the Android release key password}"

sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}
: "${sdk:?Set ANDROID_HOME to the installed Android SDK}"
tools="$sdk/build-tools/35.0.0"
for tool in zipalign apksigner aapt; do
  if [[ ! -x "$tools/$tool" ]]; then
    echo "Install Android SDK Build Tools 35.0.0 to use $tool" >&2
    exit 1
  fi
done

umask 077
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
printf '%s' "$ANDROID_RELEASE_KEYSTORE_BASE64" | base64 --decode > "$work/release.keystore"
unset ANDROID_RELEASE_KEYSTORE_BASE64

"$tools/zipalign" -P 16 -f 4 "$unsigned" "$work/aligned.apk"
"$tools/apksigner" sign --ks "$work/release.keystore" --ks-key-alias "$ANDROID_RELEASE_KEY_ALIAS" \
  --ks-pass env:ANDROID_RELEASE_STORE_PASSWORD --key-pass env:ANDROID_RELEASE_KEY_PASSWORD \
  --out "$work/signed.apk" "$work/aligned.apk"
unset ANDROID_RELEASE_STORE_PASSWORD ANDROID_RELEASE_KEY_PASSWORD
"$tools/apksigner" verify --verbose --print-certs "$work/signed.apk"
"$tools/zipalign" -c -P 16 4 "$work/signed.apk"
metadata=$("$tools/aapt" dump badging "$work/signed.apk")
package="package: name='dev.opcode42.app' versionCode='$version_code' versionName='$version_name'"
if [[ $metadata != "$package"* || $metadata == *application-debuggable* ]]; then
  echo "Signed APK must carry the expected release package and version" >&2
  exit 1
fi

mkdir -p -- "$5"
asset="$5/opcode42-android-${tag//+/_}.apk"
cp -- "$work/signed.apk" "$asset"
printf 'Verified Android release asset %s\n' "$asset"
