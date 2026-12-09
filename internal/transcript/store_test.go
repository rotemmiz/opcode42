package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/message"
	"github.com/rotemmiz/opcode42/internal/storage"
)

func TestNativeTranscriptOrderAndRetryAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.db")
	db := openTranscriptTestDB(t, path)
	seedTranscriptSessions(t, db)
	ctx := context.Background()
	store := NewStore(db)
	first := json.RawMessage(`{"id": "msg_z", "type": "user", "time":{"created":1700000000002}, "text":"first", "files":[]}`)
	second := json.RawMessage(`{"id":"msg_b","type":"idle","time":{"created":1700000000000}}`)
	third := json.RawMessage(`{"id":"msg_a","type":"user","time":{"created":1700000000001},"text":"third","files":[]}`)
	for _, record := range []json.RawMessage{first, second, third, first} {
		if err := store.AppendNative(ctx, "ses_first", record); err != nil {
			t.Fatal(err)
		}
	}
	for _, attempt := range []struct {
		session string
		record  json.RawMessage
	}{
		{"ses_other", first},
		{"ses_first", json.RawMessage(`{"id":"msg_z","type":"idle","time":{"created":0}}`)},
		{"ses_first", json.RawMessage(`{"id":"msg_new","type":"unrecognized"}`)},
		{"ses_first", json.RawMessage(`{"id":"wrong_prefix","type":"idle"}`)},
		{"ses_first", json.RawMessage(`{"id":"msg_invalid"`)},
	} {
		if err := store.AppendNative(ctx, attempt.session, attempt.record); err == nil {
			t.Fatalf("accepted invalid or conflicting record %s in %s", attempt.record, attempt.session)
		}
	}
	if _, err := db.Exec("UPDATE session_transcript SET rowid = 99 WHERE id = 'msg_z'"); err == nil {
		t.Fatal("allowed update of a transcript sequence via rowid alias")
	}
	if _, err := db.Exec(`INSERT INTO session_transcript (id, session_id, type, native)
		VALUES ('msg_wrong', 'ses_first', 'idle', '{"id":"msg_other","type":"idle"}')`); err == nil {
		t.Fatal("allowed a native record to disagree with its indexed identity")
	}
	if _, err := db.Exec(`INSERT INTO session_transcript (id, session_id, type, native)
		VALUES ('wrong_prefix', 'ses_first', 'idle', '{"id":"wrong_prefix","type":"idle"}')`); err == nil {
		t.Fatal("allowed a native record with a cursor-incompatible ID")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store = NewStore(openTranscriptTestDB(t, path))
	entries := requireTranscriptIDs(t, store, "ses_first", Filter{Order: "asc"}, "msg_z", "msg_b", "msg_a")
	if string(entries[0].Native) != string(first) || entries[0].Legacy != nil {
		t.Fatalf("native payload changed across restart: %s", entries[0].Native)
	}
	requireTranscriptIDs(t, store, "ses_first", Filter{}, "msg_a", "msg_b", "msg_z")
	requireTranscriptIDs(t, store, "ses_first", Filter{Order: "asc", Type: "user", Anchor: &Anchor{ID: "msg_b", Direction: "next"}}, "msg_a")
	requireTranscriptIDs(t, store, "ses_first", Filter{Order: "asc", Limit: 2, Anchor: &Anchor{ID: "msg_a", Direction: "previous"}}, "msg_z", "msg_b")
	requireTranscriptIDs(t, store, "ses_first", Filter{Order: "desc", Limit: 2, Anchor: &Anchor{ID: "msg_z", Direction: "previous"}}, "msg_a", "msg_b")
	requireTranscriptIDs(t, store, "ses_first", Filter{Order: "desc", Limit: 1, Anchor: &Anchor{ID: "msg_a", Direction: "next"}}, "msg_b")
	requireTranscriptIDs(t, store, "ses_first", Filter{Anchor: &Anchor{ID: "msg_z", Direction: "next"}})

	if err := store.AppendNative(ctx, "ses_other", json.RawMessage(`{"id":"msg_other","type":"idle","time":{"created":0}}`)); err != nil {
		t.Fatal(err)
	}
	requireTranscriptIDs(t, store, "ses_other", Filter{Anchor: &Anchor{ID: "msg_a", Direction: "next"}})
	requireTranscriptIDs(t, store, "ses_other", Filter{Anchor: &Anchor{ID: "msg_does_not_exist", Direction: "previous"}})
	if _, err := store.List(ctx, "ses_missing", Filter{}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("missing session: %v", err)
	}
}

func TestLegacyTranscriptMigrationPreservesV1AndAppendOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre-v4.db")
	legacyDB := openPreTranscriptTestDB(t, path)
	seedTranscriptSessions(t, legacyDB)
	legacy := message.NewStore(legacyDB)
	ctx := context.Background()
	for _, info := range []message.Info{
		transcriptTestUser("ses_first", "msg_first_lexically", 40),
		transcriptTestUser("ses_first", "msg_middle_after_tie", 20),
		transcriptTestUser("ses_first", "msg_middle_a_tie", 20),
		transcriptTestUser("ses_first", "msg_last_lexically", 10),
	} {
		if err := legacy.PutMessage(ctx, info); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"part_z", "part_a"} {
		part := &message.TextPart{PartBase: message.PartBase{
			ID: id, SessionID: "ses_first", MessageID: "msg_first_lexically",
		}, Type: "text", Text: id}
		if err := legacy.PutPart(ctx, part); err != nil {
			t.Fatal(err)
		}
	}
	mustTranscriptExec(t, legacyDB, "UPDATE part SET time_created = 1700000000001 WHERE id = 'part_a'")
	before, err := legacy.List(ctx, "ses_first")
	if err != nil {
		t.Fatal(err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatal(err)
	}

	db := openTranscriptTestDB(t, path)
	store := NewStore(db)
	wantIDs := []string{"msg_last_lexically", "msg_middle_a_tie", "msg_middle_after_tie", "msg_first_lexically"}
	entries := requireTranscriptIDs(t, store, "ses_first", Filter{Order: "asc"}, wantIDs...)
	if entries[3].LegacyPartTimes["part_a"] != 1700000000001 {
		t.Fatalf("legacy part creation time: %#v", entries[3].LegacyPartTimes)
	}
	for i, entry := range entries {
		if entry.Legacy == nil || entry.Native != nil || !reflect.DeepEqual(before[i], *entry.Legacy) {
			t.Fatalf("migration changed legacy message: before %#v, transcript %#v", before[i], entry)
		}
	}
	legacy = message.NewStore(db)
	after, err := legacy.List(ctx, "ses_first")
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("migration changed V1 history: after %#v, error %v", after, err)
	}
	// A part associated with a different session must stay outside this transcript.
	foreignPart := &message.TextPart{PartBase: message.PartBase{
		ID: "part_other", SessionID: "ses_other", MessageID: "msg_first_lexically",
	}, Type: "text", Text: "belongs to another session"}
	if err := legacy.PutPart(ctx, foreignPart); err != nil {
		t.Fatal(err)
	}
	entries = requireTranscriptIDs(t, store, "ses_first", Filter{Order: "asc"}, wantIDs...)
	if len(entries[3].Legacy.Parts) != 2 {
		t.Fatalf("V2 transcript includes parts outside its session: %#v", entries[3].Legacy.Parts)
	}

	if err := store.AppendNative(ctx, "ses_first", json.RawMessage(`{"id":"msg_native","type":"idle","time":{"created":0}}`)); err != nil {
		t.Fatal(err)
	}
	if err := legacy.PutMessage(ctx, transcriptTestUser("ses_first", "msg_after_native", 1)); err != nil {
		t.Fatal(err)
	}
	// Updating a V1 row can evolve its contents without taking a new position.
	updated := transcriptTestUser("ses_first", "msg_last_lexically", 80)
	updated.User.Agent = "changed"
	if err := legacy.PutMessage(ctx, updated); err != nil {
		t.Fatal(err)
	}
	wantIDs = append(wantIDs, "msg_native", "msg_after_native")
	entries = requireTranscriptIDs(t, store, "ses_first", Filter{Order: "asc"}, wantIDs...)
	if got := entries[0].Legacy.Info.User.Agent; got != "changed" {
		t.Fatalf("updated legacy metadata missing: %q", got)
	}

	// Reapply the embedded migration against the prior catalog version.
	mustTranscriptExec(t, db, "PRAGMA user_version = 3")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openTranscriptTestDB(t, path)
	store = NewStore(db)
	requireTranscriptIDs(t, store, "ses_first", Filter{Order: "asc"}, wantIDs...)
	if deleted, err := message.NewStore(db).DeleteMessage(ctx, "ses_first", "msg_last_lexically"); err != nil || !deleted {
		t.Fatalf("delete legacy message: deleted=%v, err=%v", deleted, err)
	}
	requireTranscriptIDs(t, store, "ses_first", Filter{Order: "asc"}, wantIDs[1:]...)
	mustTranscriptExec(t, db, "DELETE FROM session WHERE id = 'ses_first'")
	var remaining int
	if err := db.QueryRow("SELECT count(*) FROM session_transcript").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("session deletion left %d transcript rows, error %v", remaining, err)
	}
}

func TestTranscriptPageUsesSequenceIndexes(t *testing.T) {
	db := openTranscriptTestDB(t, filepath.Join(t.TempDir(), "indexed.db"))
	for _, tc := range []struct {
		filter, index string
	}{
		{"", "session_transcript_order_idx"},
		{" AND type = 'idle'", "session_transcript_type_order_idx"},
	} {
		var id, parent, unused int
		var detail string
		err := db.QueryRow(`EXPLAIN QUERY PLAN SELECT id FROM session_transcript
			WHERE session_id = 'ses_first'`+tc.filter+` ORDER BY sequence DESC LIMIT 10`).Scan(&id, &parent, &unused, &detail)
		if err != nil || !strings.Contains(detail, "USING INDEX "+tc.index) {
			t.Fatalf("paging filter %q uses %q, expected index %s (error %v)", tc.filter, detail, tc.index, err)
		}
	}
}

func TestLegacyTranscriptMigrationRollsBackOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid-v3.db")
	db := openPreTranscriptTestDB(t, path)
	seedTranscriptSessions(t, db)
	mustTranscriptExec(t, db, `INSERT INTO message (id, session_id, role, data, time_created, time_updated)
		VALUES ('old_good','ses_first','user','{"id":"old_good","sessionID":"ses_first","role":"user"}',1,1),
		       ('msg_bad','ses_first','invalid','{"id":"msg_bad","sessionID":"ses_first","role":"user"}',2,2)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if migrated, err := storage.Open(path); err == nil {
		_ = migrated.Close()
		t.Fatal("migration accepted a legacy row with an invalid role")
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db = &storage.DB{DB: raw}
	t.Cleanup(func() { _ = db.Close() })
	var version, transcriptTables, legacyRows int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("migration changed prior user_version to %d, error %v", version, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'session_transcript'").Scan(&transcriptTables); err != nil || transcriptTables != 0 {
		t.Fatalf("failed migration left %d transcript tables, error %v", transcriptTables, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM message").Scan(&legacyRows); err != nil || legacyRows != 2 {
		t.Fatalf("failed migration affected legacy rows: have %d, error %v", legacyRows, err)
	}
	mustTranscriptExec(t, db, "UPDATE message SET role = 'user' WHERE id = 'msg_bad'")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	requireTranscriptIDs(t, NewStore(openTranscriptTestDB(t, path)), "ses_first", Filter{Order: "asc"}, "old_good", "msg_bad")
}

func openTranscriptTestDB(t *testing.T, path string) *storage.DB {
	t.Helper()
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openPreTranscriptTestDB(t *testing.T, path string) *storage.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = raw.Close() })
	db := &storage.DB{DB: raw}
	migrations, err := filepath.Glob("../storage/migrations/000[1-3]_*.sql")
	if err != nil || len(migrations) != 3 {
		t.Fatalf("expected three prior migrations, got %v, error %v", migrations, err)
	}
	for _, path := range migrations {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		mustTranscriptExec(t, db, string(body))
	}
	mustTranscriptExec(t, db, "PRAGMA user_version = 3")
	return db
}

func seedTranscriptSessions(t *testing.T, db *storage.DB) {
	t.Helper()
	mustTranscriptExec(t, db, "INSERT INTO project (id, worktree, time_created, time_updated) VALUES ('proj_test', '/test', 0, 0)")
	mustTranscriptExec(t, db, `INSERT INTO session (id, project_id, slug, directory, time_created, time_updated)
		VALUES ('ses_first', 'proj_test', 'first', '/test', 0, 0), ('ses_other', 'proj_test', 'other', '/test', 0, 0)`)
}

func transcriptTestUser(sessionID, id string, created int64) message.Info {
	user := &message.UserMessage{ID: id, SessionID: sessionID, Role: message.RoleUser}
	user.Time.Created = created
	return message.Info{User: user}
}

func requireTranscriptIDs(t *testing.T, store *Store, sessionID string, filter Filter, want ...string) []Entry {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entries, err := store.List(ctx, sessionID, filter)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ID
	}
	if entries == nil || !slices.Equal(ids, want) {
		t.Fatalf("list %s with %+v: got %v, want %v", sessionID, filter, ids, want)
	}
	return entries
}

func mustTranscriptExec(t *testing.T, db *storage.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}
