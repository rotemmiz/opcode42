#!/usr/bin/env bash
# Package the real release variant with a key created solely for this fixture.
set -euo pipefail

if [[ $# != 3 ]]; then
    echo "Usage: $0 <vX.Y.Z tag> <version code> <output directory>" >&2
    exit 2
fi

builder="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/build-android-release.sh"
umask 077
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT

bash "$builder" assemble "$1" "$2" "$stage/unsigned.apk"
export ANDROID_RELEASE_KEY_ALIAS=packaging-fixture
export ANDROID_RELEASE_STORE_PASSWORD=packaging-fixture-password
export ANDROID_RELEASE_KEY_PASSWORD="$ANDROID_RELEASE_STORE_PASSWORD"
keytool -genkeypair -storetype PKCS12 -keystore "$stage/fixture.p12" \
    -alias "$ANDROID_RELEASE_KEY_ALIAS" -storepass:env ANDROID_RELEASE_STORE_PASSWORD \
    -keyalg RSA -keysize 2048 -validity 5 -dname 'CN=Opcode42 Packaging Fixture'
ANDROID_RELEASE_KEYSTORE_BASE64=$(base64 < "$stage/fixture.p12")
export ANDROID_RELEASE_KEYSTORE_BASE64
bash "$builder" sign "$1" "$2" "$stage/unsigned.apk" "$3"
