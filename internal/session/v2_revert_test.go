package session

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/message"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

func TestV2RevertPersistsAndTrimsTranscriptAtomically(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openV2WriteTestStore(t, path)
	seedV2WriteTestProjects(t, store)
	row := v2WriteTestRow("ses_revert")
	row.Native.Busy = new(30.0)
	prefix := json.RawMessage(`{"id":"msg_z_saved","type":"idle","time":{"created":20},"outcome":"succeeded"}`)
	if _, err := store.ImportV2(ctx, row, []json.RawMessage{prefix}); err != nil {
		t.Fatal(err)
	}
	const legacyID = "msg_a_boundary"
	legacy := message.NewStore(store.db)
	user := &message.UserMessage{ID: legacyID, SessionID: row.ID, Role: message.RoleUser}
	user.Time.Created = 5
	if err := legacy.PutMessage(ctx, message.Info{User: user}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.PutPart(ctx, &message.TextPart{
		PartBase: message.PartBase{ID: "prt_boundary", SessionID: row.ID, MessageID: legacyID}, Type: "text", Text: "removed",
	}); err != nil {
		t.Fatal(err)
	}
	tail := json.RawMessage(`{"id":"msg_m_tail","type":"idle","time":{"created":40},"outcome":"failed"}`)
	if _, err := store.CommitV2TurnEvent(ctx, row.ID, V2TurnChange{Append: []json.RawMessage{tail}, Completed: new(int64(40)), Outcome: "failed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DROP TABLE session_v2_revert; PRAGMA user_version = 8`); err != nil {
		t.Fatal(err)
	}
	reopen := func() {
		t.Helper()
		if err := store.db.Close(); err != nil {
			t.Fatal(err)
		}
		store = openV2WriteTestStore(t, path)
	}
	reopen()
	assertHistory := func(want ...string) {
		t.Helper()
		entries, err := transcript.NewStore(store.db).List(ctx, row.ID, transcript.Filter{Order: "asc"})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, entry := range entries {
			id := entry.ID
			if entry.Type == "idle" && id != "msg_z_saved" && id != "msg_m_tail" {
				id = "generated-idle"
			}
			got = append(got, id)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("history = %v, want %v", got, want)
		}
	}
	get := func() ReadRow {
		t.Helper()
		current, err := store.GetV2(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	if got := get(); got.Native == nil || got.Native.Revert != nil {
		t.Fatalf("previous schema acquired a revert marker: %+v", got.Native)
	}
	if events, err := store.SetV2Revert(ctx, row.ID, json.RawMessage(`{"messageID":"msg_missing"}`)); !errors.Is(err, ErrV2RevertBoundaryNotFound) || len(events) != 0 {
		t.Fatalf("stage missing boundary = %+v, %v", events, err)
	}
	clearWithoutMarker, err := store.SetV2Revert(ctx, row.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertV2MutationEvents(t, clearWithoutMarker, []V2MutationEvent{
		{Type: "session.execution.started", Sequence: 3, Version: 1, Data: V2MutationData{SessionID: row.ID}},
		{Type: "session.execution.succeeded", Sequence: 4, Version: 1, Data: V2MutationData{SessionID: row.ID}},
	})
	if events, err := store.CommitV2Revert(ctx, row.ID); err != nil || len(events) != 0 {
		t.Fatalf("commit without marker = %+v, %v", events, err)
	}

	marker := json.RawMessage(`{ "messageID": "msg_a_boundary", "files": [] }`)
	stage := func(sequence int64) {
		t.Helper()
		events, err := store.SetV2Revert(ctx, row.ID, marker)
		if err != nil {
			t.Fatal(err)
		}
		assertV2MutationEvents(t, events, []V2MutationEvent{
			{Type: "session.revert.staged", Sequence: sequence, Version: 1, Data: V2MutationData{SessionID: row.ID, Revert: marker}},
		})
		if got := get(); got.Time.Updated != events[0].Created || string(got.Native.Revert) != string(marker) {
			t.Fatalf("staged session = %+v, native %+v", got, got.Native)
		}
	}
	stage(5)
	reopen()
	staged := get()
	if string(staged.Native.Revert) != string(marker) {
		t.Fatalf("persisted marker = %s, want %s", staged.Native.Revert, marker)
	}
	assertHistory("msg_z_saved", legacyID, "msg_m_tail", "generated-idle")

	events, err := store.SetV2Revert(ctx, row.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertV2MutationEvents(t, events, []V2MutationEvent{
		{Type: "session.revert.cleared", Sequence: 6, Version: 1, Data: V2MutationData{SessionID: row.ID}},
		{Type: "session.execution.started", Sequence: 7, Version: 1, Data: V2MutationData{SessionID: row.ID}},
		{Type: "session.execution.succeeded", Sequence: 8, Version: 1, Data: V2MutationData{SessionID: row.ID}},
	})
	if got := get(); got.Native.Revert != nil || got.Time.Updated != staged.Time.Updated {
		t.Fatalf("cleared session = %+v, native %+v", got, got.Native)
	}
	assertHistory("msg_z_saved", legacyID, "msg_m_tail", "generated-idle", "generated-idle")
	stage(9)

	if _, err := store.db.Exec(`CREATE TRIGGER fail_revert_sequence BEFORE UPDATE OF last_seq ON session_v2_sequence
		BEGIN SELECT RAISE(ABORT, 'forced revert failure'); END`); err != nil {
		t.Fatal(err)
	}
	if events, err := store.CommitV2Revert(ctx, row.ID); err == nil || len(events) != 0 {
		t.Fatalf("commit against forced failure = %+v, %v", events, err)
	}
	if got := get(); string(got.Native.Revert) != string(marker) || got.Native.Idle == nil || *got.Native.Idle != float64(events[2].Created) {
		t.Fatalf("failed commit changed native fields: %+v", got.Native)
	}
	assertHistory("msg_z_saved", legacyID, "msg_m_tail", "generated-idle", "generated-idle")
	if _, err := store.db.Exec(`DROP TRIGGER fail_revert_sequence`); err != nil {
		t.Fatal(err)
	}
	events, err = store.CommitV2Revert(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertV2MutationEvents(t, events, []V2MutationEvent{
		{Type: "session.revert.committed", Sequence: 10, Version: 1, Data: V2MutationData{SessionID: row.ID, To: legacyID}},
	})
	reopen()
	assertHistory("msg_z_saved")
	if got := get(); got.Time.Updated != events[0].Created || got.Native.Revert != nil ||
		got.Native.Idle == nil || *got.Native.Idle != 20 || got.Native.Busy == nil || *got.Native.Busy != 20 ||
		got.Native.Outcome == nil || *got.Native.Outcome != "succeeded" {
		t.Fatalf("committed session = %+v, native %+v", got, got.Native)
	}
	var messages, parts int
	if err := store.db.QueryRow(`SELECT (SELECT count(*) FROM message WHERE id = ?),
		(SELECT count(*) FROM part WHERE message_id = ?)`, legacyID, legacyID).Scan(&messages, &parts); err != nil || messages != 0 || parts != 0 {
		t.Fatalf("legacy rows after commit: messages %d, parts %d, error %v", messages, parts, err)
	}
}

func TestV2RevertAtUnnumberedMessageResetsInstructionBaseline(t *testing.T) {
	ctx := t.Context()
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	seedV2WriteTestProjects(t, store)
	other := v2WriteTestRow("ses_other")
	if _, err := store.ImportV2(ctx, other, []json.RawMessage{
		json.RawMessage(`{"id":"msg_other","type":"idle","time":{"created":1},"outcome":"succeeded"}`),
	}); err != nil {
		t.Fatal(err)
	}
	target := v2WriteTestRow("ses_rewind_instructions")
	if _, err := store.ImportV2(ctx, target, nil); err != nil {
		t.Fatal(err)
	}
	legacy := message.NewStore(store.db)
	if err := legacy.PutMessage(ctx, message.Info{User: &message.UserMessage{
		ID: "msg_old", SessionID: target.ID, Role: message.RoleUser,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, update, err := store.ObserveV2Instructions(ctx, target.ID, "", nil); err != nil || update == nil || update.Sequence != 1 {
		t.Fatalf("initial observation: %+v, %v", update, err)
	}
	if _, err := store.SetV2Revert(ctx, target.ID, json.RawMessage(`{"messageID":"msg_old"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitV2Revert(ctx, target.ID); err != nil {
		t.Fatal(err)
	}
	if _, update, err := store.ObserveV2Instructions(ctx, target.ID, "", nil); err != nil || update == nil || !update.Initial {
		t.Fatalf("observation after revert: %+v, %v", update, err)
	}
}
