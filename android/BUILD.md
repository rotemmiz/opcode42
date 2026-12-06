# Building & installing the Android client

**Prerequisites:** JDK 17, Android SDK with `compileSdk = 35` (Platform 35 + Build Tools 35.x).

## Build

```sh
git clone https://github.com/rotemmiz/opcode42
cd opcode42/android
./gradlew assembleDebug          # outputs app/build/outputs/apk/debug/app-debug.apk
```

Release:

```sh
./gradlew assembleRelease        # needs signing config; minified + resource-shrunk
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

`versionName = "0.1.0"`, `versionCode = 1`. Java/Kotlin target 17.

## Running tests

```sh
./gradlew test
```

For full app journeys on a device or visible emulator, run `scripts/android-e2e.sh` from the repository root. See the [Android E2E guide](e2e/README.md) for fixture coverage, live daemon smoke tests, and the Opcode cutover plan.

## V2 push notifications

Add private Android string resources for `firebase_project_id`,
`firebase_application_id`, `firebase_api_key`, `firebase_messaging_sender_id`,
and `opcode42_push_relay_provision_url`. Register the exact APK application ID
with Firebase. The Firebase plugin and private resource file can stay out of
source control. Builds without a configured Firebase project and HTTPS relay
leave the messaging service disabled.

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
