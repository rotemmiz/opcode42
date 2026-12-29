# Contributing to Opcode42

## Prerequisites

- Go 1.22+
- [`golangci-lint`](https://golangci-lint.run/usage/install/) on your `$PATH`

## Building and Running

```sh
make build        # compiles bin/opcoded
./bin/opcoded serve
```

Or without Make:

```sh
go build -o bin/opcoded ./cmd/opcoded
./bin/opcoded serve
```

## Running Tests

```sh
make test
make conformance
```

## Git Workflow

1. **Branch from main.**
   ```sh
   git checkout main && git pull
   git checkout -b <feature>
   ```
2. **Build the feature.** Commit as the work warrants. No `Co-Authored-By` lines.
3. **Run the local CI gate** (see below) before pushing. If GitHub-hosted runners are unavailable, use the [Colima fallback](docs/colima-ci-runner.md) to run the GitHub checks.
4. **Push and open a PR.**
   ```sh
   git push -u origin <feature>
   gh pr create
   ```
5. **Iterate:** spin a local review subagent, apply fixes, re-run the gate, repeat until clean.
6. **Merge via GitHub:** `gh pr merge`, then sync main locally.

## Local CI Gate

Run all of the following before pushing. A PR is not ready until every check passes cleanly.

```sh
go build ./...
go vet ./...
gofmt -l .                                  # output must be empty
golangci-lint run
go test ./...
make conformance
```

For endpoint changes, run the affected paired fixture against stock OpenCode 2.4.5 and the local Go daemon. [V2 conformance guide](conformance/rewrite/README.md)

## Code Style

- Standard Go idioms. Run `gofmt` before committing.
- Comments only when the **why** is non-obvious. Don't restate what the code says.
- No fabricated performance numbers. Any perf claim requires a head-to-head measurement against opencode (see `plans/00-masterplan.md`).
- Wire compatibility is non-negotiable by default. Match opencode's endpoint shapes, SSE `{ id, type, properties }` envelope, PTY framing (`0x00` + UTF-8 JSON `{cursor}`), and auth/routing conventions. Log intentional divergences; don't silently break them.
- Vetted libraries only — additions must be justified in `DEPENDENCIES.md` and cross-checked against `plans/`.
