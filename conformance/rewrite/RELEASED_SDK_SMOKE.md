# Released OpenCode V2 SDK smoke

Use Go, Bun 1.4.4, the pinned OpenCode 2.4.5 server archive, and a preinstalled `node_modules` from a locked package installation. The existing V2 plugin probe's staging directory supplies compatible dependencies. Required versions are `@opencode/client`, `@opencode/protocol`, and `@opencode/schema` 2.4.5 and `effect` 4.1.0.

```sh
python3 conformance/rewrite/capture_released_sdk_smoke.py \
  /path/to/opencode-2.4.5-archive /path/to/evidence \
  --bun /path/to/bun-1.4.4 --node-modules /path/to/node_modules
```

For a local candidate, pass its executable in the same position and provide
the [launch JSON](../../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate).
For Go, stage the companion worker alongside the candidate executable and put
Bun 1.4.4 on `PATH`. The same lockfile supplies both the worker dependencies
and the published SDKs used by this check.

```sh
host=/path/to/opcode42-plugin-host
mkdir -p "$host"
cp packages/opcode42-plugin-host/v2-probe/{worker.ts,package.json,bun.lock} "$host/"
(cd "$host" && bun install --frozen-lockfile --ignore-scripts)
python3 conformance/rewrite/capture_released_sdk_smoke.py \
  /path/to/daemon /path/to/evidence --candidate-config /path/to/daemon.json \
  --node-modules "$host/node_modules"
```

The harness imports the published Promise and Effect entry points unchanged.
It verifies the selected daemon's authenticated version and launched PID,
seeds a transcript, and checks typed authentication rejection, discovery,
session list and get, and exact history through opaque cursors.

Each SDK's local event filter delivers create and delete in order while an
unfiltered witness sees the intervening rename. The portable TUI extension
runs one scripted turn in the alternate workspace against a loopback provider.
Both SDKs read the persisted plugin marker from two distinct Git projects,
matching the pinned release's shared state for this fixture. They also verify
typed errors for an extra argument and an explicit directory that does not exist.

Evidence records the server and Bun binary hashes, installed package tree and fixture hashes, and the source lockfile hash when available. The prior locked installation records the registry tarball integrity for `@opencode/client@2.4.5` as `sha512-RSWFOP5I2EvG2FkIUp8n4Qu2sjG1pt8kb6HaAMU/KgWVWrsxjP/Xx6tzrdxKx5oGJG9go087ug4LwxdWuoXqEw==`. The tree hash identifies the unpacked files read by this fixture.
