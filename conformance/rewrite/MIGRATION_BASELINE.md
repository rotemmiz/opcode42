# Produced V1 database fixture

Run from a checkout whose Git history contains `cf91695` and `cad9121`. The fixture requires Python 3.9 or newer with SQLite support, Git, tar, and Go 1.26.3 with the dependencies of both revisions already in its module cache. Builds use the local toolchain with module downloads disabled. Use a new output directory with an existing parent.

```sh
python3 conformance/rewrite/capture_v1_migration_baseline.py /private/tmp/opcode42-v1-migration-example
```

The script builds the two committed daemons and a scripted model from the pinned Git revisions. Every process uses disposable configuration and a loopback listener. It creates projects, sessions, messages, and an inline PNG through the older daemon's V1 API. One session is archived. The workload content is deterministic and the generated session, message, and part IDs are checked across copies within each run.

The SQLite online backup runs while the old daemon is live and its WAL contains data. The script verifies the source database and WAL hashes before and after copying, then makes the backup read-only. It writes a source-only change and restarts the old daemon to check that the edit survived. The newer daemon upgrades a separate copy to schema version 2 and restarts, preserving the HTTP readback and legacy table hashes. A final copy of the unchanged backup reopens at schema version 1 with the old daemon. All inspected stores pass integrity and foreign-key checks.

`backup.sqlite` is the protected handoff artifact and `evidence.json` records digests, readback, and SQLite results. Project paths point inside the generated output directory. Keep it private and copy the backup before opening it with a writable daemon. For future V2 acceptance, use that copy to test path remapping and interrupt/resume after a committed import batch, then compare durable V2 readback with the recorded V1 fixture. The commands here exercise V1 storage and API behavior.
