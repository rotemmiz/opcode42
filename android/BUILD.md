# Building & installing the Android client

**Prerequisites:** JDK 17, Android SDK with `compileSdk = 35` (Platform 35 + Build Tools 35.x).

## Build

```sh
git clone https://github.com/rotemmiz/opcode42
cd opcode42/android
./gradlew assembleDebug          # outputs app/build/outputs/apk/debug/app-debug.apk
```

To build the unsigned, minified release variant locally:

```sh
./gradlew assembleRelease        # outputs app/build/outputs/apk/release/app-release-unsigned.apk
```

## Install on a device or emulator

```sh
adb install app/build/outputs/apk/debug/app-debug.apk
```

The debug `applicationId` is `dev.opcode42.app.debug` (release is `dev.opcode42.app`), so
debug and release can coexist on the same device.

## Build variants

No product flavors. Two build types (`app/build.gradle.kts`):

| | Debug | Release |
|---|---|---|
| `applicationId` | `dev.opcode42.app.debug` | `dev.opcode42.app` |
| `versionName` suffix | `-debug` | — |
| Minify / shrink resources | off | on (R8 + `proguard-rules.pro`) |

Local builds default to version name `0.1.0` and version code `1`. Java and Kotlin target 17.

## GitHub release APK

The `release` workflow builds `opcode42-android-vX.Y.Z.apk` for each version tag and verifies the signed APK on an emulator against OpenCode 2.4.5 and the Go daemon built from the tag. It attaches the APK to the GitHub release with its SHA-256 in `checksums.txt`. Android displays the tag version without `v`. Its version code is the release workflow run number, which increases for new runs and stays the same on retries. Push release tags in the order they should upgrade on Android. A retry can finish uploading to an existing draft whose title is still the tag. Promote the draft after the workflow succeeds.

Configure these GitHub Actions secrets in the `android-release` environment and restrict that environment to tags matching `v*`. The build and signing jobs use separate runners. The signing job receives the unsigned APK and the release credentials.

| Secret | Value |
| --- | --- |
| `ANDROID_RELEASE_KEYSTORE_BASE64` | Base64 of the release keystore |
| `ANDROID_RELEASE_STORE_PASSWORD` | Keystore password |
| `ANDROID_RELEASE_KEY_ALIAS` | Alias of the signing key in the keystore |
| `ANDROID_RELEASE_KEY_PASSWORD` | Signing key password |

Keep a secure offline backup of the signing key and retain the same key for APK upgrades. The build requires all four values and verifies the signer, alignment, application ID and tag version before release packaging. PR CI exercises the same script with a disposable signer. To reproduce it locally with your signing environment configured, run from the repo root.

```sh
bash scripts/build-android-release.sh assemble v1.2.3 42 /tmp/opcode42-unsigned.apk
bash scripts/build-android-release.sh sign v1.2.3 42 /tmp/opcode42-unsigned.apk /tmp/opcode42-release
```

## Running tests

```sh
./gradlew test
```

For full app journeys on a device or visible emulator, run `scripts/android-e2e.sh` from the repository root. See the [Android E2E guide](e2e/README.md) for fixture coverage, live daemon smoke tests, and the Opcode cutover plan.

## V2 push notifications

For the GitHub release APK, register `dev.opcode42.app` in Firebase and set both
GitHub Actions repository variables. Release assembly reads them together.

| Variable | Value |
| --- | --- |
| `ANDROID_RELEASE_FIREBASE_CONFIG_JSON` | The contents of the Firebase `google-services.json` for `dev.opcode42.app` |
| `ANDROID_RELEASE_PUSH_RELAY_PROVISION_URL` | The HTTPS URL that provisions callback leases for the Android app |

The five client settings are part of the APK. Keep Firebase Admin credentials
on the relay and Android signing credentials in the `android-release`
environment. [Firebase Android configuration](https://firebase.google.com/docs/android/google-services-plugin-and-file)

For a local release with push, install Python 3.9 or newer and export the same two variables before invoking
`scripts/build-android-release.sh assemble`. The build checks the app package
in the Firebase configuration and rejects an incomplete setup. With both
variables empty, the release still builds with push disabled.

For a debug build, register the exact debug package in Firebase and override
`firebase_project_id`, `firebase_application_id`, `firebase_api_key`,
`firebase_messaging_sender_id`, and `opcode42_push_relay_provision_url` in a
local `android/app/src/debug/res/values/firebase_config.xml`.

The HTTPS provisioning service accepts a POST with `deviceID`, `token`, and
`platform: "android"` and returns `callbackURL` and `expiresAt` (Unix
milliseconds). Configure the service to authenticate and authorize the clients
it provisions. It should register the FCM token against an opaque, short-lived
callback URL. OpenCode POSTs encrypted JSON with `box` plus optional `silent`
to that URL. The relay forwards `deviceID` and the unchanged `box` as
FCM data fields. The device authenticates and decrypts the box. The relay does
not need the device private key or the OpenCode password.

The native daemon registers each scoped Android device and owns its notification
rules. Android renews callback leases with network-constrained background work.
A failed native revoke can be retried from Settings before the endpoint is
removed. Use the notification permission grant and a Google Play Services phone
to verify FCM delivery. See [Android device verification](e2e/README.md) for
the released TLS callback and APK replay checks.
