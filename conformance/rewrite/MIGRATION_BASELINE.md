# Produced V1 database fixture

Run from a checkout whose Git history contains `cf91695` and `cad9121`. The fixture requires Python 3.9 or newer with SQLite support, Git, tar, and Go 1.26.3 with the dependencies of both revisions already in its module cache. Builds use the local toolchain with module downloads disabled. Use a new output directory with an existing parent.

```sh
python3 conformance/rewrite/capture_v1_migration_baseline.py /private/tmp/opcode42-v1-migration-example
```

The script builds the two committed daemons and a scripted model from the pinned Git revisions. Every process uses disposable configuration and a loopback listener. It creates projects, sessions, messages, and an inline PNG through the older daemon's V1 API. One session is archived. The workload content is deterministic and the generated session, message, and part IDs are checked across copies within each run.

The SQLite online backup runs while the old daemon is live and its WAL contains data. The script verifies the source database and WAL hashes before and after copying, then makes the backup read-only. It writes a source-only change and restarts the old daemon to check that the edit survived. The newer daemon upgrades a separate copy to schema version 2 and restarts, preserving the HTTP readback and legacy table hashes. A final copy of the unchanged backup reopens at schema version 1 with the old daemon. All inspected stores pass integrity and foreign-key checks.

`backup.sqlite` is the protected handoff artifact and `evidence.json` records digests, readback, and SQLite results. Project paths point inside the generated output directory. Keep it private and copy the backup before opening it with a writable daemon.

Pass `--candidate` to rehearse the native Go V2 upgrade with a built daemon.

```sh
go build -o /private/tmp/opcoded-v2 ./cmd/opcoded
python3 conformance/rewrite/capture_v1_migration_baseline.py /private/tmp/opcode42-v2-migration-example --candidate /private/tmp/opcoded-v2
```

The candidate upgrades a separate copy and reads both projects and sessions over V2. The fixture compares metadata, message IDs and text, and the inline PNG with the V1 readback. It restarts V2, reopens the upgraded copy with the historical V1 daemon, creates another project and session there, and verifies all three after re-upgrading.

## Bulk migration from stock OpenCode

Open a copy of the stock V1 database with OpenCode 2.4.5 and wait for `GET /api/experimental/migration/v1` to report `completed`. Save the `data` object from each `GET /api/experimental/session/{sessionID}/export` response in a JSON Lines file. Order each parent before its children. Each line contains `info` and `messages`. Add a top-level `location` with the destination's absolute `directory` when moving a session to a different workspace. Otherwise, the session keeps its exported directory.

Start the Go V2 daemon with the export file and a destination database selected with `OPCODE_DB`.

```sh
OPCODE_DB=/absolute/path/to/destination.sqlite ./opcoded --import-v1-exports /absolute/path/to/sessions.jsonl
```

The authenticated migration status route reports the committed session count, completion, or the failing export number. Restart with the same file to resume from the last committed session. Starting without the file while an import is incomplete reports `required`. Keep the original file until the import is complete. A destination ID conflict leaves the existing session intact and the checkpoint at the last successful export. Resolve the collision on the destination or restore a separate clean destination copy and resume the original file.

`v2_migration_fixture.py` runs this flow from sessions created with upstream 1.15.11. It interrupts both daemons mid-migration and checks identifiers, archive metadata, parentage, the inline attachment, destination paths and the Go journal after restart.

## Provider credentials

On its first V2 startup, Opcode42 copies supported records from OpenCode's legacy `auth.json` into the destination database. Keep that file with an offline backup if it is needed for V1 rollback. V2 leaves the original file intact. On POSIX systems the daemon opens the database and its SQLite sidecars with owner-only permissions. Backups of the V2 database contain the stored credentials.

`v2_credential_fixture.py` verifies the conversion, selection, removal and restart behavior with synthetic credentials and a loopback provider.

## Downgrade after enabling V2 session media

Stop the daemons using the destination database and take an offline backup. Run the newer daemon's media conversion on that database before restarting an older Go version.

```sh
OPCODE_DB=/absolute/path/to/destination.sqlite ./opcoded --inline-session-media
```

The conversion restores inline bytes in pending prompts and transcripts in one SQLite transaction. It exits without opening a listener. Existing inline messages and standalone uploads retain their contents. The conversion can be rerun before switching binaries.
