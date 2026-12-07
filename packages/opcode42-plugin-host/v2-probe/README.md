# OpenCode 2.4.5 server plugin feasibility probe

Run from the repository root with Go, Git, and Bun 1.4.4 on PATH.

```sh
packages/opcode42-plugin-host/v2-probe/run.sh
```

Add the [checksum-pinned archive for your host](../../../conformance/rewrite/oracles.json)
and Python 3 to also exercise the released OpenCode server.

```sh
packages/opcode42-plugin-host/v2-probe/run.sh /path/to/opencode-darwin-arm64.zip
```

The runner installs the published `@opencode/plugin@2.4.5` dependency and its
transitive dependencies from npm using the frozen [Bun lockfile](bun.lock).
Package lifecycle scripts are disabled, and the package staging directory,
package cache, and runtime state are disposable. The worker test reports the
installed SDK version and the SHA-256 of the staged lockfile. Ordinary Go test
runs skip the probe. Bun 1.4.4 matches the
[released runtime pin](https://github.com/anomalyco/opencode/blob/v2.4.5/package.json).
Bun 1.3.14 returns a different error type during optional entrypoint resolution.

## What each run verifies

- **Fixture provenance.** The vendored [worktree fixture](fixtures/worktree/index.ts)
  is Git blob `542a5e7442916f66612c61c7f7f3e91c1e65d29a` from OpenCode 2.4.5.
  Both lanes check its SHA-256 before loading it, use the same strategy option,
  and retain its [MIT license](fixtures/worktree/LICENSE).
  [Upstream fixture](https://github.com/anomalyco/opencode/blob/891bb1ba27226896e237752663fa4d9e5067ed1d/packages/server/test/fixture/worktree-plugin/index.ts)
- **Go worker.** The test starts a Bun worker on stdio, resolves and loads
  the Promise plugin with the published SDK, and waits for strategy
  registration. The unchanged fixture creates, lists, and removes a real
  Git worktree. Nested worker-to-Go requests exercise in-memory storage
  in the order `set → scan → get → remove → scan`. Shutdown removes the
  strategy handlers.
- **Released server.** The same fixture loads on the checksum-pinned server
  with a disposable project, HOME, XDG directories, and a password set through
  the pinned launch manifest. The runner verifies the launched PID and
  version at the authenticated loopback endpoint and checks anonymous rejection.
  It creates the checkout through `POST /api/worktree`, observes the
  `probe-copy` strategy in the worktree list, then verifies that removal
  restores the prior list and removes the checkout on disk. The report records
  the archive and binary digests, the worktree observations, and listener cleanup.
- **Go-worker tool and hook fixture.** The [local package](fixtures/tool-hook)
  exercises its `./server` export, setup, ready tool registration and JSON
  Schema, prompt mutation, callbacks while the hook and tool run, and cleanup.
  The test reports readiness measured from initial worker spawn and timings
  for 100 warm tool calls. These are local measurements of the probe.

The Go worker and its Promise context are test-only, with synchronous Go
calls, asynchronous Bun callbacks, and in-memory storage. The released server
control covers the unchanged worktree fixture. Production Go V2 activation,
persistent storage, concurrency, cancellation, location isolation, Effect
plugins, registry installation, and UI entrypoints remain outside this probe.
