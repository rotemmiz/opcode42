package session

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func TestV2MutationSequenceAfterImportRestartAndDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openV2WriteTestStore(t, path)
	seedV2WriteTestProjects(t, store)
	ctx := t.Context()

	root := v2WriteTestRow("ses_root")
	child := v2WriteTestRow("ses_child")
	child.ParentID = root.ID
	grandchild := v2WriteTestRow("ses_grandchild")
	grandchild.ParentID = child.ID
	message := json.RawMessage(`{"id":"msg_imported","type":"user"}`)
	if _, err := store.ImportV2(ctx, root, []json.RawMessage{message}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []ReadRow{child, grandchild, v2WriteTestRow("ses_unrelated")} {
		if _, err := store.CreateV2(ctx, row); err != nil {
			t.Fatal(err)
		}
	}

	patch := V2Patch{
		Title: new("Renamed"), Metadata: json.RawMessage(`{"key":"value"}`),
		Permissions: json.RawMessage(`[]`), Archived: new(true),
	}
	events, err := store.UpdateV2(ctx, root.ID, patch)
	if err != nil {
		t.Fatal(err)
	}
	assertV2MutationEvents(t, events, []V2MutationEvent{
		{Type: "session.renamed", Sequence: 2, Version: 1, Data: V2MutationData{SessionID: root.ID, Title: patch.Title}},
		{Type: "session.metadata.updated", Sequence: 3, Version: 1, Data: V2MutationData{SessionID: root.ID, Metadata: patch.Metadata}},
		{Type: "session.permissions", Sequence: 4, Version: 1, Data: V2MutationData{SessionID: root.ID, Permissions: patch.Permissions}},
		{Type: "session.archived", Sequence: 5, Version: 1, Data: V2MutationData{SessionID: root.ID}},
	})
	archiveTimestamp := events[3].Created
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store = openV2WriteTestStore(t, path)

	archived, err := store.GetV2(ctx, root.ID)
	if err != nil || archived.Title != "Renamed" || archived.Native == nil ||
		string(archived.Native.Metadata) != string(patch.Metadata) || string(archived.Native.Permissions) != "[]" ||
		archived.Time.Archived == nil || *archived.Time.Archived != archiveTimestamp || archived.Time.Updated != archiveTimestamp {
		t.Fatalf("archived session = %+v, native %+v, error %v", archived, archived.Native, err)
	}
	events, err = store.UpdateV2(ctx, root.ID, V2Patch{Title: new(""), Archived: new(true)})
	if err != nil || len(events) != 0 {
		t.Fatalf("no-op update returned %+v, %v", events, err)
	}
	unchanged, err := store.GetV2(ctx, root.ID)
	if err != nil || !reflect.DeepEqual(unchanged, archived) {
		t.Fatalf("no-op changed session to %+v, %v", unchanged, err)
	}
	events, err = store.UpdateV2(ctx, root.ID, V2Patch{Archived: new(false)})
	if err != nil || len(events) != 1 || events[0].Type != "session.unarchived" || events[0].Sequence != 6 {
		t.Fatalf("unarchive returned %+v, %v", events, err)
	}
	restored, err := store.GetV2(ctx, root.ID)
	if err != nil || restored.Time.Archived != nil || restored.Time.Updated != events[0].Created {
		t.Fatalf("restored session = %+v, %v", restored, err)
	}

	events, err = store.RemoveV2(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertV2MutationEvents(t, events, []V2MutationEvent{
		{Type: "session.deleted", Sequence: 7, Version: 2, Data: V2MutationData{SessionID: root.ID}, Directory: root.Directory},
		{Type: "session.deleted", Sequence: 1, Version: 2, Data: V2MutationData{SessionID: child.ID}, Directory: child.Directory},
		{Type: "session.deleted", Sequence: 1, Version: 2, Data: V2MutationData{SessionID: grandchild.ID}, Directory: grandchild.Directory},
	})
	for _, id := range []string{root.ID, child.ID, grandchild.ID} {
		if _, err := store.GetV2(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetV2(%q) after delete: %v", id, err)
		}
	}
	if _, err := store.GetV2(ctx, "ses_unrelated"); err != nil {
		t.Fatalf("unrelated session: %v", err)
	}
	if _, err := store.RemoveV2(ctx, root.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeated delete: %v", err)
	}
	// Both the imported transcript IDs and the sequence are reset on deletion.
	if _, err := store.ImportV2(ctx, root, []json.RawMessage{message}); err != nil {
		t.Fatal(err)
	}
	events, err = store.UpdateV2(ctx, root.ID, V2Patch{Title: new("Recreated")})
	if err != nil || len(events) != 1 || events[0].Sequence != 2 {
		t.Fatalf("recreated update returned %+v, %v", events, err)
	}
}

func TestV2MutationFailureRollsBackFieldsAndSequence(t *testing.T) {
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	seedV2WriteTestProjects(t, store)
	row, err := store.CreateV2(t.Context(), v2WriteTestRow("ses_rollback"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_sequence BEFORE INSERT ON session_v2_sequence
		BEGIN SELECT RAISE(ABORT, 'forced sequence failure'); END;`); err != nil {
		t.Fatal(err)
	}
	patch := V2Patch{Title: new("After failure"), Metadata: json.RawMessage(`{}`)}
	if events, err := store.UpdateV2(t.Context(), row.ID, patch); err == nil || len(events) > 0 {
		t.Fatalf("failing update returned %+v, %v", events, err)
	}
	got, err := store.GetV2(t.Context(), row.ID)
	if err != nil || !reflect.DeepEqual(got, row) {
		t.Fatalf("failed update changed session to %+v, %v", got, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER fail_sequence`); err != nil {
		t.Fatal(err)
	}
	events, err := store.UpdateV2(t.Context(), row.ID, patch)
	if err != nil || len(events) != 2 || events[0].Sequence != 1 || events[1].Sequence != 2 {
		t.Fatalf("retry returned %+v, %v", events, err)
	}
}

func assertV2MutationEvents(t *testing.T, got, want []V2MutationEvent) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("events = %+v; want %+v", got, want)
	}
	for i, event := range got {
		if event.Created <= 0 {
			t.Fatalf("event timestamp missing: %+v", event)
		}
		event.Created = 0
		if !reflect.DeepEqual(event, want[i]) {
			t.Fatalf("event %d = %+v; want %+v", i, event, want[i])
		}
	}
}

func TestV2MutationBackfillsExistingImportSequences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openV2WriteTestStore(t, path)
	seedV2WriteTestProjects(t, store)
	row := v2WriteTestRow("ses_pre_migration")
	transcript := []json.RawMessage{
		json.RawMessage(`{"id":"msg_first","type":"user"}`),
		json.RawMessage(`{"id":"msg_second","type":"synthetic"}`),
	}
	if _, err := store.ImportV2(t.Context(), row, transcript); err != nil {
		t.Fatal(err)
	}
	// Migration 5 already persisted native transcript records but had no
	// durable session counter to reserve their sequences.
	if _, err := store.db.Exec("DROP TABLE session_v2_sequence; PRAGMA user_version = 5"); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store = openV2WriteTestStore(t, path)
	events, err := store.UpdateV2(t.Context(), row.ID, V2Patch{Title: new("First edit")})
	if err != nil || len(events) != 1 || events[0].Sequence != 3 {
		t.Fatalf("first edit after migration returned %+v, %v", events, err)
	}
}

func TestV2MutationReservesOldImportSequencesWithoutCounter(t *testing.T) {
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	seedV2WriteTestProjects(t, store)
	ctx := t.Context()
	root := v2WriteTestRow("ses_rollback_import_root")
	child := v2WriteTestRow("ses_rollback_import_child")
	child.ParentID = root.ID
	if _, err := store.ImportV2(ctx, root, []json.RawMessage{
		json.RawMessage(`{"id":"msg_rollback_root","type":"user"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ImportV2(ctx, child, []json.RawMessage{
		json.RawMessage(`{"id":"msg_rollback_child_first","type":"user"}`),
		json.RawMessage(`{"id":"msg_rollback_child_second","type":"synthetic"}`),
	}); err != nil {
		t.Fatal(err)
	}
	// Reproduce an import written by the previous binary against a migrated
	// database. It stores the transcript without inserting sequence rows.
	if _, err := store.db.ExecContext(ctx, "DELETE FROM session_v2_sequence"); err != nil {
		t.Fatal(err)
	}
	events, err := store.UpdateV2(ctx, root.ID, V2Patch{Title: new("Edited")})
	if err != nil || len(events) != 1 || events[0].Sequence != 2 {
		t.Fatalf("update after old import returned %+v, %v", events, err)
	}
	events, err = store.RemoveV2(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertV2MutationEvents(t, events, []V2MutationEvent{
		{Type: "session.deleted", Sequence: 3, Version: 2, Data: V2MutationData{SessionID: root.ID}, Directory: root.Directory},
		{Type: "session.deleted", Sequence: 3, Version: 2, Data: V2MutationData{SessionID: child.ID}, Directory: child.Directory},
	})
}
