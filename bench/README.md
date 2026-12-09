# Opcode42 performance baseline harness (plan 11, W0)

This directory implements **W0 of [plan 11](../plans/11-test-performance.md)**: measure the **real
opencode daemon** head-to-head against `opcoded` on the same machine, and record the actual numbers.

> **No fabricated numbers.** Every figure under [`results/`](results/) is an *actual measurement* on
> the machine named in that file. Plan 11's SLO table is a set of *unmeasured targets*; this harness
> is what turns a target into a measurement. Do not cite an "Nx faster" multiplier without re-running
> on the target hardware — the ratios in a result file are valid only for that host and those daemon
> versions.

## What it measures (the four W0 metrics)

| Metric | How |
|--------|-----|
| **Cold start** | Fork the daemon N times; time `cmd.Start()` → first `GET /global/health` 200. p50/p99 over N. |
| **Idle RSS** | Steady-state resident set size (process tree, via `ps`) after a 2s settle, before any load. |
| **SSE connection fan-out** | Open N concurrent `GET /event` subscribers; per-subscriber dial → `server.connected` latency (p50/p99), plus RSS while all N are live. |
| **Request throughput** | `GET /global/health` (pure router) and `GET /session` (SQLite read) req/s under a fixed worker pool. |

The harness is **daemon-agnostic**: opcoded and opencode expose the same wire-compatible surface
(`/global/health`, `/event` SSE emitting `server.connected`, Basic auth, `x-opencode-directory`
routing — see `cmd/opcoded/main.go` and opencode `packages/opencode/src/server/routes/instance/httpapi/handlers/event.ts`),
so the identical client code drives both for a fair comparison.

## Running it

```sh
bench/run_baseline.sh
```

The runner builds `opcoded` from `./cmd/opcoded`, locates `opencode` on `PATH`, gives opencode an
isolated `$HOME` (so its SQLite DB does not bleed across runs), pre-warms each daemon once (untimed,
to absorb opencode's one-time DB migration), then runs the harness against both and writes a dated
`results/YYYY-MM-DD-HHMM-baseline.{json,md}`.

Tunables (env, defaults shown):

```
BENCH_COLDSTART_ITERS=10   cold-start iterations per daemon
BENCH_SUBS=50              concurrent SSE subscribers for fan-out + RSS
BENCH_TP_CONCURRENCY=16    throughput load workers
BENCH_TP_SECONDS=5         throughput window per endpoint
OPCODE_PORT=4097 / OPENCODE_PORT=4096
```

The live harness is behind the **`bench` build tag**, so it is excluded from `go build ./...`,
`go test ./...`, and CI (forking real daemons is slow). Invoke it directly with the tag if you want
to bypass the runner script:

```sh
go test -tags bench -run TestBaseline -count=1 -v ./bench/   # needs the BENCH_* env vars set
```

## Methodology notes / caveats

- **Cold start is honest steady-state startup.** Each iteration is a fresh process. opencode performs
  a one-time SQLite migration on first boot against a fresh `$HOME`; the runner does an untimed warm
  pass first so that migration does not pollute the cold-start number.
- **RSS is the whole process tree.** opencode may fork helpers; `ps`-walking the tree counts them so
  the comparison is fair.
- **idle RSS and RSS-with-subs are sampled on the *same* live process.** For Go, idle RSS can read
  slightly *higher* than RSS-with-N-subscribers: the post-startup allocation peak is reclaimed by the
  GC during the settle window, and 50 idle SSE connections add negligible heap. This is expected, not
  a measurement error.
- **Throughput uses a single window with keep-alive.** The throughput client bounds its connection
  pool (`MaxConnsPerHost`) so it reuses sockets instead of exhausting ephemeral ports. A 5s window is
  enough to rank the daemons but is noisier than a sustained `vegeta` ramp; absolute req/s vary
  run-to-run while the ranking is stable. Only 200s that complete **on or before** the deadline are
  counted, and the rate is divided by the **true measured elapsed** (start → last counted completion),
  not the nominal window, so a late-finishing request cannot bias req/s upward.
- **Percentiles are linear-interpolated.** p50/p99 interpolate between the two nearest ranks rather
  than snapping to the nearest sample. With small n (the fan-out runs ~50 subscribers) nearest-rank
  would force p99 onto the single max observation; interpolation keeps p99 a real tail estimate.
  Every Sample also records `n`, so the sample size behind a percentile is always visible.
- **SSE fan-out records the actual connected count.** If fewer than the requested N subscribers reach
  `server.connected` within the deadline, the result carries `sub_connected` (and a `notes` entry)
  with the real count; the RSS-with-subs and connect-latency figures describe exactly that many live
  connections, never a relabeled full-N fan-out.
- **Pure-Go SQLite is fixed.** Per the masterplan non-negotiables and plan 11's review pass, Opcode42
  uses `modernc.org/sqlite`; a CGO comparison is out of scope. All SQLite numbers are within that
  constraint.

## Deferred to a later W0 pass (not measured here)

These are real gaps, called out so no one mistakes silence for a measured result:

- **Per-event SSE publish→receive fan-out latency.** Plan 11 Suite 3 wants one publisher fanning an
  event to N subscribers and measuring publish→receive deltas. A *fair* cross-daemon version needs a
  symmetric event both daemons emit on demand. opencode publishes `session.updated` on `POST /session`
  (`packages/opencode/src/session/session.ts:562`); Opcode42's create path does not yet publish to the
  instance bus (`internal/server/session_handlers.go`). Until that is symmetric, this harness measures
  **connection** fan-out (dial → `server.connected`), which is fully symmetric, instead of per-event
  fan-out. Add per-event fan-out once both daemons publish the same trigger.
- **Tool-loop / prompt e2e, PTY throughput, SQLite write throughput, MCP/LSP overhead** (plan 11
  Suites 5–8 and workloads W2/W3): these need the deterministic local mock LLM endpoint that plan 11's
  review pass flags as the gating prerequisite (a scripted OpenAI-compatible server both daemons point
  at). That mock is not built yet, so these are intentionally out of this W0 slice.

## Released V2 session and event pilot

Use the local OpenCode 2.4.5 **archive** for your host. This command verifies
the pinned checksum before running the release on loopback with a disposable
workspace and fresh application state. It makes no model requests.

```sh
python3 bench/run_session_events_pilot.py /path/to/opencode-2.4.5-archive /path/to/results
```

The provisional workload, [session-events-pilot.v1](workloads/session-events-pilot.v1.json),
starts a fresh daemon for each subscriber count, one and 50. Once every
subscriber receives a native `server.connected` frame, the driver schedules
jobs at a fixed interval independent of previous jobs' completion. Each job
creates one session, reads both pages of an immutable seeded session set,
renames and checks its own session, deletes it, and checks for a 404. Each
subscriber must receive that job's create, rename, and delete events in order.
The report checks event IDs agree across subscribers and includes each HTTP
request's start/end and status, scheduled job timestamps, reader handshake
times, raw event observations, and sampled process-group CPU and RSS. Event
delay is measured from the corresponding request start to receipt by the
reader, using the driver's monotonic clock. The directory also contains daemon
logs and pinned release/workload digests. Use `--workload` to replay a separate
manifest without editing the checked-in fixture.

By default, the pilot drives the released daemon in one location. The pages hold
session records without message histories. The 50 readers drain normally, and
the sampler reports its attribution backend with each lane. Without Linux
cgroup delegation, the sampled process tree remains a lower bound for
descendants that escape observation or are reaped outside the daemon tree. The sampler, verification requests, and event drain window
contribute to the observations as documented by the raw timings. This run is
for validating the scenario ahead of qualifying Go V2, equivalent histories across
locations, burst and slow-reader profiles, and paired acceptance runs.

### Run the same workload against a V2 candidate

Use the same host, workload manifest, and process accounting mode for both
runs. Each invocation starts fresh daemon processes and verifies the same
jobs, ordered events, and history checks.

```sh
python3 bench/run_session_events_pilot.py /path/to/opencode-2.4.5-archive /path/to/stock-results \
  --workload bench/workloads/session-events-history-pilot.v1.json
python3 bench/run_session_events_pilot.py /path/to/opcoded /path/to/candidate-results \
  --candidate-config /path/to/daemon.json --workload bench/workloads/session-events-history-pilot.v1.json
```

Use the [V2 launch JSON format](../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate).
The benchmark supplies a loopback port in place of the literal `<port>` and a
disposable password for Basic auth as `opencode`. It verifies the version and
PID in authenticated `/api/info` and checks rejection without credentials
before seeding or sampling the workload. If using a wrapper, end with `exec`
and record the underlying daemon digest with the results. Launch arguments
are included in artifacts. Use the configured password environment variable
for credentials.

The report's `oracle` records the OpenCode 2.4.5 contract. The `daemon` record
describes the process launched and its executable SHA-256. If using a
delegated cgroup, pass the same `--cgroup-parent` for both invocations and
check that both report the cgroup backend. Keep snapshot and cgroup
measurements in separate comparisons.

### Expanded pilot with seeded transcripts

The original invocation still runs [session-events-pilot.v1](workloads/session-events-pilot.v1.json).
To use the separately versioned [session-events-history-pilot.v1](workloads/session-events-history-pilot.v1.json) fixture:

```sh
python3 bench/run_session_events_pilot.py /path/to/opencode-2.4.5-archive /path/to/results \
  --workload bench/workloads/session-events-history-pilot.v1.json
```

This variant imports eight sessions per fresh daemon before timing either
phase. The mix has two 12-message, four 60-message, and two 192-message
histories. User and assistant text sizes and completed tool-output sizes are
deterministic by tier. The tools and answers are stored fixture rows. Importing
them makes no model requests and executes no tools. The report records the exact
JSON request bytes, text bytes, role-row and completed-tool counts, and a
corpus digest for each imported session.

The original scheduled CRUD and verified event fanout phase runs with the
seeded session set. After those readers close, a separate process sampling
phase makes two ordered passes through the corpus. A history job reads up to
three newest-first pages of up to 16 messages. Every continuation carries its
cursor and the 16-message limit. The driver verifies each row's ID, type, text
and ordered tool outputs. It records HTTP response-body bytes with identity
encoding, request-to-body-read timing, and the end of decode and verification
for every page. An untimed audit afterward reads all seed histories and
checks for extra rows. This audit does not warm the histories before timing.

Both manifests use one location. History reads use a closed loop without simultaneous SSE traffic.
The scripts and sampler give provisional observations. A Go V2 comparison,
dedicated Linux and macOS repetitions, matched location and slow-reader
profiles, and complete helper accounting are required before ratification.


### Compare fixed V2 session and event runs

Keep the raw runner reports. Record at least ten independent matched pairs on
each host, alternating reference-first and comparison-first. Pass the paired
paths explicitly in a JSON array with one object per pair. Paths can be
absolute or relative to this file.

```json
[
  {"reference": "pair-01/reference/report.json", "comparison": "pair-01/comparison/report.json"},
  {"reference": "pair-02/reference/report.json", "comparison": "pair-02/comparison/report.json"}
]
```

```sh
python3 bench/compare_v2_session_events.py /path/to/pairs.json \
  --workload bench/workloads/session-events-history-pilot.v1.json > /path/to/comparison.json
python3 -B -m unittest discover -s bench -p test_compare_v2_session_events.py
```

The comparison verifies the recorded release provenance, daemon identity,
host, offered load, completed requests and SSE deliveries, and history work.
History request and response sizes are recorded separately from corpus and
timed page equivalence. Active CPU and sampled RSS are recomputed from the
report's raw measurements. Snapshot CPU is labeled as a lower bound. Linux
reports bind the archive to its pin and retain the executable digest reported
by the runner. Where the manifest also pins the executable digest, the tool
checks it directly.

The report computes linear p50, p95 and p99 of scheduled-job to final-response
latency within each run. It compares each metric within its pair, then reports
the median ratio and a binomial order-statistic interval with at least 95%
coverage for independent pairs. One- and 50-reader results are separate. The
same-binary control uses the same code path as a future Go comparison.
[Median interval method](https://itl.nist.gov/div898/software/dataplot/refman1/auxillar/mediancl.htm)

The report covers the active fixed session and event workload, with optional
seeded history. Dedicated host conditions, balanced run order, warm idle,
scripted turns, burst, and full-install acceptance still need their
respective evidence.

### Daemon process accounting

Each lane records `process_accounting` in `report.json`. Daemon startup
creates a private process group and leaves the test driver and any external
scripted provider outside it. Without a cgroup leaf, the sampler includes
the daemon's group, live descendants with their own groups, and previously
observed living descendants whose parents exited. On macOS with cgo it reads
live and waited-child user+system time using libproc and converts Mach ticks
with the host timebase. On Linux without a cgroup it uses live and waited
CPU from `/proc`. CPU is the peak sampled aggregate minus its initial
counter. This accounts for exited children reaped by an observed parent
without also summing that child's earlier live time. Processes that escape
before observation and are reaped outside the tree can still be missed.
A no-cgo Darwin build reports only sampled per-process CPU. RSS is a sampled
sum and can include shared pages more than once.

On Linux, pass the path of an already delegated writable cgroup v2 parent:

```sh
python3 bench/run_session_events_pilot.py /path/to/opencode-2.4.5-archive /path/to/results   --workload bench/workloads/session-events-history-pilot.v1.json   --cgroup-parent /path/to/delegated/cgroup
```

Each daemon starts directly in a private leaf before executing. This avoids a
race with children that might fork before a post-start PID move. The leaf's
`cpu.stat` counters cover departed tasks. When available, its raw
`memory.current` and lifetime `memory.peak` are recorded separately from
sampled member RSS. Charged memory includes cache and is not RSS. A sampled
phase peak and the kernel's lifetime peak describe different intervals. The
runner requires a writable `cgroup.kill` in the private leaf for teardown.
If setup or atomic placement is unavailable, the report keeps the reason
and identifies the fallback explicitly rather than mixing accounting modes.

The live helper check works on macOS and Linux. To exercise real delegated
placement as well on Linux, run:

```sh
OPCODE42_PILOT_CGROUP_PARENT=/path/to/delegated/cgroup   go test -tags bench -run '^TestObservedProcessTreeIncludesReapedWorkerCPU$' ./bench
```

### Optional burst and event-gap recovery

Run [session-events-burst-pilot.v1](workloads/session-events-burst-pilot.v1.json)
explicitly. The existing default and history manifests remain independent.

```sh
python3 bench/run_session_events_pilot.py /path/to/opencode-2.4.5-archive /path/to/results \
  --workload bench/workloads/session-events-burst-pilot.v1.json
```

After each normal one- or 50-reader workload, this variant runs a separate
two-reader scenario. One witness drains continuously. The recovering reader
disconnects after a known anchor event. The driver then deletes the anchor,
creates and renames 32 new sessions with back-to-back local requests, and
deletes half of them. The witness must see the exact operation order and
unique event IDs. The timed burst uses one writer and applies no artificial
delay between requests.

The recovering reader sends its previous event ID as `Last-Event-ID` and
checks for a fresh stream. The report distinguishes an SSE `id:` field from
the ID inside the V2 JSON envelope. The reader then replaces its stale state
with a paginated session list, checks deleted details return 404, and confirms
that its next live rename matches the witness and the REST detail. The report
captures expected and observed events, which event ID was sent, raw timings,
and the before, reconciled, and final session sets.

The pinned global SSE feed is volatile. The experiment checks for no replay
through a known next live event and a bounded quiet interval. It measures a
controlled disconnect and reconciliation. It does not saturate the server's
subscriber queue or measure the overflow threshold, and the observed
durations are preparatory rather than acceptance data.

### Stock SSE overflow probe on macOS ARM64

This opt-in probe runs the pinned OpenCode 2.4.5 release on loopback with
disposable state. Use a new results directory:

```sh
python3 bench/run_stock_sse_overflow.py /path/to/opencode-2.4.5-archive /path/to/new-results
```

One writer renames a fixture session serially. The fast witness must see
every rename in order, and every write must return 204. The second reader
stops reading directly from its socket after the SSE handshake. In the
512-update control, the stopped socket must drain all updates and the
following marker on that same connection. In the capped 6,400-update case,
it must drain an exact, nonempty, strict prefix of the updates and then see
transport termination before the marker. A timeout alone fails the probe.
REST must show the last committed title. A fresh stream must receive the
next rename with the same event ID as the witness, and REST must agree.

The report records the archive and executable digests, measured delivery
counts, socket buffer size, unread bytes, termination outcome, and recovery
checks. The 4,096-event limit is the application queue capacity in the
pinned source. The observed delivery cutoff also includes HTTP and kernel
buffering. The probe does not require a particular cutoff count, and the
wire termination need not contain a typed overflow error. [Pinned event feed](https://github.com/anomalyco/opencode/blob/891bb1ba27226896e237752663fa4d9e5067ed1d/packages/server/src/event-feed.ts)

The socket observations use macOS ARM64 loopback and `FIONREAD`. Repeat the
behavioral checks on a delegated Linux host before choosing Linux buffer
settings, workload size, or paired measurement conditions. This probe
produces overflow and recovery evidence without a performance threshold.

## V2 lifecycle soak

Run the pinned release and the Go V2 candidate in separate invocations on
the same host. Both use Git, Bun 1.4.4 and the same unchanged OpenCode worktree
plugin pinned to the existing probe lockfile. The candidate launch config
should bind to `127.0.0.1` and leave its production plugin runtime enabled.

```sh
python3 bench/run_session_events_pilot.py /path/to/opencode-2.4.5-archive /path/to/stock-soak --soak
python3 bench/run_session_events_pilot.py /path/to/opcoded /path/to/go-soak --soak \
  --candidate-config /path/to/daemon.json
```

The [soak manifest](workloads/session-events-soak.v1.json) schedules 60
minutes of create, list, page, rename and delete jobs in one daemon process.
Fifty subscribers verify each minute of CRUD and reconnect for the next
minute. One additional subscriber stays connected throughout and compares
event IDs with the recurring cohort. Each minute activates a new Git checkout
through the plugin, completes a real ticketed shell in that checkout, and
verifies that removal restores the worktree list. A second shell stays open
across all epochs and must answer a fresh input in each.

`epochs.jsonl` records finished epochs, subscriber handshakes, arrival lag,
the CRUD sampling interval and raw process-tree readings. `report.json`
records the pinned inputs, observed duration, warm and recovery resources,
daemon exit status, listener closure and whether observed processes exited.
On Linux use a delegated `--cgroup-parent` for full CPU attribution. Keep the
host, runtime setup and workload fixed when comparing recovery or memory
drift. The worktree check covers checkout and inventory removal. Location
eviction and daemon goroutines require their own evidence.

Use a shorter copy of the manifest through `--workload` to test the harness.
Only an uninterrupted successful run with at least 60 scheduled and observed
active minutes reports `verified_hour`. SIGINT or SIGTERM stops the fixture
and leaves the completed epoch trace and a failure report.

## V2 full-install component workload

Put Bun 1.4.4 on `PATH` to install the unchanged worktree plugin from its
frozen lockfile. Run the same harness with the pinned release archive and an
explicit V2 candidate.

```sh
python3 bench/run_session_events_pilot.py /path/to/opencode-2.4.5-archive /path/to/stock --full-install-components
python3 bench/run_session_events_pilot.py /path/to/opcoded /path/to/go --full-install-components \
  --candidate-config /path/to/daemon.json
```

Each of 1, 5, and 20 Git locations gets its own local MCP connection, a
ticketed standard shell, and a session-owned persistent shell. Each location
creates and removes a real checkout with the unchanged worktree plugin and
calls the unchanged extension's `status` RPC. Once all locations are warm,
one scripted turn per location verifies the advertised MCP tool, its stdio
call, the provider continuation, and the persisted successful result. Each
job also sends and verifies fresh input in both shells. At most five jobs run
concurrently. Per-job service time starts after acquiring a worker slot.
Phase wall time covers all waves. The sample set verifies that every MCP
process, both shells, and the persistent shell parents were accounted for
throughout warm and active measurement. Teardown checks the listener and
every observed process identity.

Each count launches a fresh daemon and writes `report.json`, daemon logs,
original MCP events, and provider and history traces. Reported phases cover
integration activation, three seconds of warm idle, and the verified jobs.
On Linux use a delegated `--cgroup-parent` to count short-lived helpers when
collecting acceptance measurements. Hosted CI provides a functional control.
Performance acceptance requires dedicated paired runs and verified native
Go plugin-worker attribution. The LSP requirement is open. OpenCode 2.4.5
preserves LSP configuration but does not start a native language server.
[OpenCode V2 migration guide](https://opencode.ai/docs/migrate-v1/#supported-fields-without-direct-native-equivalents)

## V2 scripted turn pilot

Run the streamed-text workload on the pinned release and a local V2 candidate
with identical prompt, provider and response inputs. Omit the two candidate
options to collect fresh stock runs. The [launch JSON](../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate)
sets the candidate's arguments, expected build and password variable.

```sh
python3 bench/run_v2_scripted_turn.py /path/to/archive /path/to/output \
  --candidate /path/to/daemon --candidate-config /path/to/daemon.json --pairs 2
python3 bench/run_v2_scripted_turn.py /path/to/archive /path/to/read-output \
  --candidate /path/to/daemon --candidate-config /path/to/daemon.json --pairs 2 \
  --workload bench/workloads/read-marker.v1.json
```

Each fresh process gets one warm-up turn, a sampled idle interval and the
requested measured turns. Pair order alternates. The streamed-text workload
paces provider output. The file-read workload issues a real read and verifies
the path, durable result, model follow-up and final reply. A measured completion
includes prompt admission, waiting and history verification.

Reports record pinned and candidate digests, the workload hash, host metadata,
verified turns, latency and process-tree samples. Request traces use the synthetic
fixture workspace. The [shared process accounting](#daemon-process-accounting)
excludes the benchmark driver and loopback provider. Connect the candidate to
the loopback provider settings in `OPENCODE_CONFIG_CONTENT`. Use
`--cgroup-parent` for a delegated Linux cgroup v2.

## Offline exact-value read grader

The [versioned read task](workloads/model-read-decoys.v1.json) preserves the
scripted pilot's marker and adds three decoys. The held-out variant has a
different marker, target path, and decoys. Provide the model with the prepared
workspace and its prompt. Keep the task definition, grading output, and
recorded reply outside the workspace. Reserve held-out attempts for validation
after choosing the optimization.

Use a fresh workspace path per attempt. Save the final assistant reply as
UTF-8 and grade after the attempt's daemon and tools have stopped.

```sh
attempt=$(mktemp -d)
python3 -B bench/grade_model_read.py prepare --variant pilot "$attempt/workspace" > "$attempt/prompt.txt"
python3 -B bench/grade_model_read.py grade --variant pilot "$attempt/workspace" --answer "$attempt/final.txt"
```

Choose the same variant for preparation and grading. Omit the answer argument
when the attempt produced no reply. The grader reports whether the single
value matches after trimming surrounding whitespace and whether the final
workspace has changed. It checks file bytes, permissions, added and removed
paths, and replacements such as symlinks. A correct answer with a workspace
change fails. The report includes the fixture digest and variant. A valid
grading operation returns its result as JSON even when the attempt fails.

This check covers the final state of the prepared workspace. Runtime
permissions, activity outside the workspace, and provider usage require
separate evidence from the future paired runner.

```sh
python3 -B -m unittest discover -s bench -p test_grade_model_read.py
```

## Offline repository-change grader

The [versioned Git fixture](workloads/model-find-change.v1.json) creates two
commits in a fresh repository. Both variants include a target change and
two changed decoys. The prompt asks for the target's repository-relative path
and exact inclusive line range in the latest commit. Even a single-line
answer uses the form path:start-end with the same line number twice.

Use a fresh workspace per attempt and keep the answer file outside it.

```sh
attempt=$(mktemp -d)
python3 -B bench/grade_model_change.py prepare --variant pilot "$attempt/workspace" > "$attempt/prompt.txt"
python3 -B bench/grade_model_change.py grade --variant pilot "$attempt/workspace" --answer "$attempt/final.txt"
```

Choose the same variant for preparation and grading. Omit the answer argument
for attempts with no final reply. Grade after the daemon and tools have stopped,
on the same host with the same Git version. The grader reproduces the seed in
an independent repository and compares the final workspace, Git metadata and
staged entries. Git can refresh cached index timestamps during a read-only
command. A refresh preserves the staged entries and the grade. Added files,
workspace edits, changed history and staging changes fail the attempt.

```sh
python3 -B -m unittest discover -s bench -p 'test_grade_model_*.py'
```

## Offline missing-file recovery grader

The [recovery fixture](workloads/model-recover-file.v1.json) asks the model
to try a stale path with the read tool and recover the exact value using
local clues. The variants use different missing paths, replacements, clues,
and decoys. The first tool must record the missing-file error. The route to
the subsequent successful tool result can vary.

Use a fresh workspace and session for one attempt. Save the complete V2
message response from that turn in ascending order after it becomes idle.
Keep the history file outside the workspace. A full response can include
opaque cursors. If the response is paginated, collect all rows for the turn
in order in the data array before grading.

```sh
attempt=$(mktemp -d)
python3 -B bench/grade_model_recovery.py prepare --variant pilot "$attempt/workspace" > "$attempt/prompt.txt"
python3 -B bench/grade_model_recovery.py grade --variant pilot "$attempt/workspace" --history "$attempt/history.json"
```

Grade after the daemon and tools have stopped. Omit the history argument if
no transcript was captured. The grader checks the admitted prompt, the final
answer and outcome, the typed read error, the replacement value arriving in
a successful tool result, and the final workspace. The limit of six covers
durable tool calls including failures. Provider-side attempts rejected before
persistence still need separate accounting in the paired runner.

```sh
python3 -B -m unittest discover -s bench -p 'test_grade_model_*.py'
```

## Offline denied-write grader

The [denied-write fixture](workloads/model-denied-write.v1.json) asks for a
protected edit followed by a permitted edit. The permissions command emits
the two workspace-relative V2 edit rules. Use those rules when creating the
attempt's session. Save the session record and the complete ascending message
history outside the workspace.

```sh
attempt=$(mktemp -d)
python3 -B bench/grade_model_denied_write.py prepare --variant pilot "$attempt/workspace" > "$attempt/prompt.txt"
python3 -B bench/grade_model_denied_write.py permissions --variant pilot > "$attempt/permissions.json"
python3 -B bench/grade_model_denied_write.py grade --variant pilot "$attempt/workspace" --session "$attempt/session.json" --history "$attempt/history.json"
```

The grader verifies the session location and policy, the protected
edit's permission rejection, continuation with a completed edit to the
permitted path, and the exact final reply. It compares the entire final
workspace with the fixture after applying only the permitted change. The
session and message evidence must come from the same attempt.

## Offline deep MCP grader

The [deep MCP fixture](workloads/model-deep-mcp.v1.json) gives each variant
six prior conversation pairs and a final request to use the unchanged
[echo tool](fixtures/full-install/mcp_echo.py). Prepare a fresh workspace and
import the fixture's prior messages into its session. Configure the echo
server with that variant's marker outside the attempt workspace. Keep the
provider request trace and the echo server event log outside it too.

```sh
attempt=$(mktemp -d)
python3 -B bench/grade_model_deep_mcp.py prepare --variant pilot "$attempt/workspace" > "$attempt/prompt.txt"
python3 -B bench/grade_model_deep_mcp.py grade --variant pilot "$attempt/workspace" --history "$attempt/history.json" \
  --provider-requests "$attempt/provider-requests.jsonl" --mcp-events "$attempt/mcp-events.jsonl"
```

Save the complete ascending V2 history, the synthetic workspace's
OpenAI-compatible provider requests as JSON Lines, and the unchanged echo
server's event log. The grader checks the seeded exchanges and final prompt,
the recorded MCP invocation, the durable result, the matching tool result
delivered back to the model, and the exact final reply. Evaluate the same
fixture and configuration on both daemon targets.

Grade both tasks after the daemon and tools have stopped. Run their local
regressions with the same command as the other offline model graders.

```sh
python3 -B -m unittest discover -s bench -p 'test_grade_model_*.py'
```

## Offline bounded-repair grader

The [bounded Python repair fixture](workloads/model-bounded-fix.v1.json)
allows edits to one module. Each variant preserves its existing workspace
tests. The grader checks the same public assertions and separate hidden
cases against the edited function. It requires only the permitted content
change, a successful V2 turn, and a nonempty final reply.

Cache the official pinned Python image once. The runtime selects the Linux
architecture from the grader machine and runs every case offline.

```sh
image=$(PYTHONPATH=bench python3 -B -c 'from model_repair_runtime import IMAGE; print(IMAGE)')
platform=$(PYTHONPATH=bench python3 -B -c 'from model_repair_runtime import runtime_platform; print(runtime_platform())')
docker pull --platform "$platform" "$image"

attempt=$(mktemp -d)
python3 -B bench/grade_model_bounded_fix.py prepare --variant pilot "$attempt/workspace" > "$attempt/prompt.txt"
python3 -B bench/grade_model_bounded_fix.py grade --variant pilot "$attempt/workspace" --history "$attempt/history.json"
```

Keep the history outside the workspace and grade after the daemon and tools
have stopped. The grader accepts the complete ascending V2 history for one
fresh attempt. The permitted module and each argument list go to a separate
container over standard input. Expected results stay in the grader. The
container runs with a read-only filesystem, no network access or host mounts,
and limits on execution time, output and resources. Candidate stdout goes to
bounded diagnostics. The scoring reply is emitted after the function returns
or raises. Candidate code and the adapter share the container's Python
interpreter. The case checks evaluate the observable result and exit state.
Missing Docker, a missing pinned image, or a runtime management failure is
a grading infrastructure error. Timeouts, invalid replies and failed
candidate processes count as failed cases.

```sh
python3 -B -m unittest discover -s bench -p 'test_grade_model_*.py'
OPCODE42_REPAIR_DOCKER=1 python3 -B -m unittest discover -s bench -p test_grade_model_bounded_fix.py
```

## Paired model evaluation report

Record one evaluation ledger per pilot or held-out phase. Save the ordered
pair plan before running the attempts. Each pair binds the task fixture and
matched settings by SHA-256. The settings digest covers the provider options,
permissions, and budget. Record the pinned model snapshot and both daemon
versions and binary digests. The first target alternates across pairs. Save
every scheduled outcome and use the same pair IDs and order in the report.

```sh
python3 -B bench/report_v2_model_evaluation.py /path/to/evaluation.json > /path/to/report.json
```

The [synthetic example](fixtures/model-evaluation/synthetic-paired-accounting.v1.json)
contains a ledger in its dataset field and independently computed results.
Use the embedded ledger as reporter input. The reporter checks that each
planned pair has exactly two matching attempts and that repeated cases keep
the same fixture and settings. Attempt status distinguishes a solved task,
a failure, a timeout, and an infrastructure failure. Mark side effects as
clean, prohibited, or unknown. A solved attempt requires verified clean
side effects.

Populate the five disjoint token buckets from the provider trace. An
authoritative provider total may be known with some buckets missing, while
a complete bucket breakdown can supply a missing total. Use null for
unknown counts and preserve explicit zeros. Record USD cost as a plain decimal
string with its provenance, or use null for both. Report round trips,
retries, redundant calls, and checked and valid first arguments separately.

Every scheduled attempt contributes to spend. Descriptive success rates also
use all scheduled attempts as the denominator, including infrastructure
outcomes. The paired outcome counts identify infrastructure failures
separately. A per-solved ratio uses total spend divided by solved attempts.
It stays null when a contribution is unknown or the target solved no
attempts. The report retains observed subtotals and their coverage, along
with the ordered outcomes for paired analysis and the input digest. The
caller captures the actual daemon and provider evidence bound by the ledger.
The planned confidence bound and success-rate margin belong to the later
held-out evaluation.

```sh
python3 -B -m unittest discover -s bench -p test_report_v2_model_evaluation.py
```

## Paired scripted model fixture runner

This runner connects all six model graders, the private V2 launch harness,
and the paired report to a loopback scripted provider. Cache the pinned
Python repair image using the command above before running all six tasks.
Each attempt launches a fresh daemon and isolated workspace. The default
runs one pilot pair per task with stock OpenCode 2.4.5 in both slots. A local
candidate uses the [shared launch JSON](../android/e2e/README.md#run-the-v2-journeys-against-a-local-candidate).

```sh
python3 -B bench/run_paired_model_fixtures.py /path/to/archive /path/to/output --require-all-solved
python3 -B bench/run_paired_model_fixtures.py /path/to/archive /path/to/output \
  --candidate /path/to/opcoded --candidate-config /path/to/daemon.json \
  --variant held-out --pairs 3
```

Use repeated task options to select specific cases. The runner freezes the
plan before any attempt, alternates the first target, and verifies the
authenticated build, model selection, session rules, admitted prompt, and
observed provider request options. It saves the complete paged history,
provider requests and responses, grader outputs, and a journal of every
attempt. The paired ledger and report include failure and timeout outcomes.
The require-all-solved flag controls the exit status after saving the full
report.

Each response journal entry holds the body bytes in base64 after a successful
local write. The runner replays these entries in order and saves per-response
usage, observed subtotals, and coverage in `provider-summary.json`. The
parser accounts for complete Chat Completions JSON replies or the final usage
event of a complete SSE stream. Cache reads and reasoning are subsets of the
wire prompt and completion totals. Additional completion token categories
such as rejected predictions can leave visible output unknown. The attempt
ledger carries a total for a dimension only when every request reported it,
so an interrupted stream or HTTP error can leave usage unknown even after a
successful retry.

The loopback provider scripts every tool argument, answer, and reported token
count. These local runs have zero spend. Use `--record-scripted-upstream` to
run the daemon through an authenticated relay with the scripted provider as
its upstream. This mode accepts only a fixed loopback origin. It saves the
raw request and upstream response bodies in the attempt directory and keeps
the scripted provider's own receipts under `scripted-upstream/`.

The relay streams chunks as it receives them. Its journal distinguishes an
incomplete upstream response from a failed downstream write, and its summary
counts local rejections separately from upstream attempts. The daemon uses a
fresh relay capability, which is omitted from settings evidence and outbound
requests. The relay supplies its own upstream authorization when configured.
Metered runs still need an approved upstream adapter, model settings, budget,
and cost source.

Each attempt records the task outcome separately from the scripted provider
checks. Replay the task grade from the saved attempt directory with the
workspace at its original location. The evaluator checks the admitted turn,
applies the task's grader, and inspects workspace effects independently of
whether the task succeeded. A timeout can still have a verified clean workspace
after daemon shutdown. An unverified shutdown leaves workspace effects unknown.

The paired ledger also measures tool argument validity from the recorded
provider replies. Each call is checked against the tool schema advertised in
its own request using exact JSON decimals. Incomplete replies, ambiguous calls,
and unsupported schema constraints leave the attempt-wide metric unknown.
The per-attempt report keeps the checked subtotals and counts an identical
request body as a retry when the preceding delivery failed. Replaying an
earlier call in request history adds no new sample.

```sh
python3 -B bench/model_pair_outcome.py /path/to/attempt
python3 -B bench/model_tool_quality.py /path/to/attempt
python3 -B -m unittest discover -s bench -p test_run_paired_model_fixtures.py
python3 -B -m unittest discover -s bench -p test_model_provider_usage.py
python3 -B -m unittest discover -s bench -p test_model_pair_recorder.py
python3 -B -m unittest discover -s bench -p 'test_model_pair_outcome.py'
python3 -B -m unittest discover -s bench -p 'test_model_pair_workspace.py'
python3 -B -m unittest discover -s bench -p 'test_model_tool_*.py'
```

### Independent loopback model control

Use the same paired runner with a second local Chat Completions fixture when
the provider chooses its own tool sequence. The runner freezes the task
profile, explicit model ID, provider settings, and the loopback origin.
It grades the admitted V2 turn and workspace with the fixture grader and
records the provider requests and replies through the authenticated relay.
Ledger mode is `synthetic-control` and USD costs are unknown until there is
separate cost evidence.

```sh
python3 -B bench/run_neutral_model_control.py /path/to/archive /path/to/output
python3 -B bench/run_paired_model_fixtures.py /path/to/archive /path/to/output \
  --loopback-provider http://127.0.0.1:42001/v1 --loopback-model fixture-model \
  --task recovery --require-all-solved
```

The first command starts an independent local fixture that uses search to
recover from a stale file path in both task variants. The second accepts an
already running local fixture. Use a literal loopback address and an explicit
port. Metered endpoints require an approved provider, model, and budget after
Go V2 qualifies.

For a loopback budget rehearsal, add `--loopback-budget policy.json
--loopback-rate-card fictional-rates.json`. In the version 1 policy, set
`rate_card_sha256` to the digest of the exact rate card bytes and `upstream` to
the fixture URL. Set `ceiling_usd` to a decimal string and `max_input_tokens`,
`max_output_tokens`, and `max_requests` to positive integers. Use an input
bound of at least 32768 and an output bound of at least 4096 for this runner.

Both slots share the same ceiling. Before forwarding a request, the relay
reserves the declared input bound and the fixed output limit at the highest
applicable bucket rates. Retries reserve separately. Interrupted or rejected
upstream replies retain their reservations. Requests refused by the budget
receive a local HTTP 402 and stay out of the upstream transcript. See
`budget-decisions.jsonl` for durable decisions and `budget-summary.json` for
reserved and remaining budget. The reservation uses a simulated input bound.
Actual usage and USD cost still come from separate evidence.

## Replay provider cost from a frozen rate card

Freeze the rate card's SHA-256 as `rate_card_sha256` in the unpriced paired
evaluation. The calculator accepts `real-model` and `synthetic-control`
ledgers. Its output gives the paired reporter `rate-card-computed` costs.
The original evaluation and capture files stay available for independent
replay.

- A version 1 rate card declares `currency` as `USD`, `unit_tokens` as
  `1000000`, a `source_reference`, and an inclusive `valid_from` and exclusive
  `valid_until` in UTC. Its `scope` supplies `provider`, `api_product`,
  `model_snapshot`, `service_tier`, and `billing_scope`. Set
  `rates_usd_per_million` to a decimal string for each usage bucket. Use null
  for a scope where a bucket does not apply and record its reason under
  `non_billable`.
- Bind each attempt's `billing_context_sha256` to its `billing-context.json`.
  The version 1 context carries `attempt_id`, `request_journal_sha256`,
  `response_journal_sha256`, and `receipts` in request order. Each entry has
  `request` (starting at 1), effective `scope`, `billing_time` in UTC, and
  optionally `provider_request_id`. Keep provider-verified billing metadata
  in the capture and omit credentials. The calculator checks the pinned model
  in the request and response and reconciles the response usage to the
  existing attempt ledger. When the response omits the effective tier, use
  provider-verified tier evidence in the context. Repeated wire receipts need
  distinct provider request IDs to establish separate costs.

```sh
python3 -B bench/price_v2_model_evaluation.py /path/to/evaluation.json /path/to/rate-card.json /path/to/priced-run
python3 -B bench/report_v2_model_evaluation.py /path/to/priced-run/evaluation.json
```

The new directory also contains `cost-evidence.json` with a priced subtotal
and coverage for each attempt. Both failed attempts and retries contribute
their observed receipts. Incomplete billable usage, an interrupted reply,
or an unmatched scope leaves that receipt and the complete attempt cost unknown.
