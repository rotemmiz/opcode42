# Released OpenCode V2 SDK smoke

Use Bun 1.4.4, the pinned OpenCode 2.4.5 server archive, and a preinstalled `node_modules` from a locked package installation. The existing V2 plugin probe's staging directory supplies compatible dependencies. Required versions are `@opencode/client`, `@opencode/protocol`, and `@opencode/schema` 2.4.5 and `effect` 4.1.0.

```sh
python3 conformance/rewrite/capture_released_sdk_smoke.py \
  /path/to/opencode-2.4.5-archive /path/to/evidence \
  --bun /path/to/bun-1.4.4 --node-modules /path/to/node_modules
```

The harness imports the published Promise and Effect entry points unchanged. It starts a private authenticated loopback server, seeds a transcript, and checks typed authentication rejection, authenticated discovery, session list and get, and exact history via opaque cursors. No package installation or model calls take place.

Evidence records the server and Bun binary hashes, installed package tree hashes, and the source lockfile hash when available. The prior locked installation records the registry tarball integrity for `@opencode/client@2.4.5` as `sha512-RSWFOP5I2EvG2FkIUp8n4Qu2sjG1pt8kb6HaAMU/KgWVWrsxjP/Xx6tzrdxKx5oGJG9go087ug4LwxdWuoXqEw==`. The tree hash identifies the unpacked files read by this fixture.
