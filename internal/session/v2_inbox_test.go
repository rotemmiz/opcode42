package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/rotemmiz/opcode42/internal/transcript"
)

func TestV2InboxAdmissionAndDelivery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inbox.db")
	store := openV2WriteTestStore(t, path)
	seedV2WriteTestProjects(t, store)
	for _, id := range []string{"ses_inbox", "ses_other"} {
		if _, err := store.CreateV2(ctx, v2WriteTestRow(id)); err != nil {
			t.Fatal(err)
		}
	}
	item := InboxItem{
		ID: "msg_inbox", SessionID: "ses_inbox", Type: "user", Delivery: "steer", Time: InboxTime{Created: 123},
		Payload: json.RawMessage(`{"text":"original","files":[],"metadata":{"flag":null}}`),
	}
	cancelAdmission := errors.New("related update failed")
	if _, changed, seq, err := store.EnqueueV2WithUpdate(ctx, item, func(*sql.Tx) error {
		return cancelAdmission
	}); !errors.Is(err, cancelAdmission) || changed || seq != 0 {
		t.Fatalf("failed related update: changed=%t seq=%d err=%v", changed, seq, err)
	}
	if _, changed, seq, err := store.EnqueueV2(ctx, item); err != nil || !changed || seq != 1 {
		t.Fatalf("enqueue: changed=%t seq=%d err=%v", changed, seq, err)
	}

	retry := item
	retry.Time.Created = 456
	retry.Payload = json.RawMessage(`{"text":"replacement"}`)
	if changed, seq, err := store.SetInboxDeliveryV2(ctx, item.SessionID, item.ID, "queue"); err != nil || !changed || seq != 2 {
		t.Fatalf("set delivery: changed=%t seq=%d err=%v", changed, seq, err)
	}
	if changed, seq, err := store.SetInboxDeliveryV2(ctx, item.SessionID, item.ID, "queue"); !errors.Is(err, ErrInboxNotFound) || changed || seq != 0 {
		t.Fatalf("set same delivery: changed=%t seq=%d err=%v", changed, seq, err)
	}
	got, changed, seq, err := store.EnqueueV2(ctx, retry)
	if err != nil || changed || seq != 0 || got.Time != item.Time || got.Delivery != "queue" || string(got.Payload) != string(item.Payload) {
		t.Fatalf("pending retry: got=%+v changed=%t seq=%d err=%v", got, changed, seq, err)
	}
	foreign := retry
	foreign.SessionID = "ses_other"
	if _, _, _, err := store.EnqueueV2(ctx, foreign); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("foreign pending retry: err=%v", err)
	}
	otherType := retry
	otherType.Type = "synthetic"
	if _, _, _, err := store.EnqueueV2(ctx, otherType); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("different-type pending retry: err=%v", err)
	}
	if changed, seq, err := store.CancelInboxV2(ctx, foreign.SessionID, item.ID); err != nil || changed || seq != 0 {
		t.Fatalf("cancel foreign: changed=%t seq=%d err=%v", changed, seq, err)
	}

	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store = openV2WriteTestStore(t, path)
	items, err := store.ListInboxV2(ctx, item.SessionID)
	if err != nil || len(items) != 1 || items[0].ID != item.ID || items[0].Delivery != "queue" {
		t.Fatalf("pending after reopen: items=%+v err=%v", items, err)
	}
	ledger := transcript.NewStore(store.db)
	if entries, err := ledger.List(ctx, item.SessionID, transcript.Filter{}); err != nil || len(entries) != 0 {
		t.Fatalf("pending item in transcript: entries=%+v err=%v", entries, err)
	}

	record := json.RawMessage(`{"id":"msg_inbox","type":"user","time":{"created":678},"text":"original","files":[],"metadata":{"flag":null}}`)
	if changed, seq, err := store.DeliverInboxV2(ctx, item.SessionID, item.ID, record); err != nil || !changed || seq != 3 {
		t.Fatalf("deliver: changed=%t seq=%d err=%v", changed, seq, err)
	}
	if entries, err := ledger.List(ctx, item.SessionID, transcript.Filter{}); err != nil || len(entries) != 1 || string(entries[0].Native) != string(record) {
		t.Fatalf("delivered transcript: entries=%+v err=%v", entries, err)
	}
	if items, err := store.ListInboxV2(ctx, item.SessionID); err != nil || len(items) != 0 || items == nil {
		t.Fatalf("delivered inbox: items=%+v err=%v", items, err)
	}
	got, changed, seq, err = store.EnqueueV2(ctx, retry)
	if err != nil || changed || seq != 0 || got.Time.Created != 678 || got.Delivery != "steer" || string(got.Payload) != string(item.Payload) {
		t.Fatalf("delivered retry: got=%+v changed=%t seq=%d err=%v", got, changed, seq, err)
	}
	if _, _, _, err := store.EnqueueV2(ctx, foreign); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("foreign delivered retry: err=%v", err)
	}
	if changed, seq, err := store.CancelInboxV2(ctx, item.SessionID, item.ID); err != nil || changed || seq != 0 {
		t.Fatalf("cancel delivered: changed=%t seq=%d err=%v", changed, seq, err)
	}
	if changed, seq, err := store.DeliverInboxV2(ctx, item.SessionID, item.ID, record); err != nil || changed || seq != 0 {
		t.Fatalf("deliver twice: changed=%t seq=%d err=%v", changed, seq, err)
	}
}

func TestV2CommandAdmissionConflictRollsBackSelections(t *testing.T) {
	ctx := context.Background()
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "inbox.db"))
	seedV2WriteTestProjects(t, store)
	const sessionID = "ses_command"
	if _, err := store.CreateV2(ctx, v2WriteTestRow(sessionID)); err != nil {
		t.Fatal(err)
	}
	item := InboxItem{ID: "msg_command", SessionID: sessionID, Type: "user", Delivery: "queue", Payload: json.RawMessage(`{"text":"original"}`)}
	if _, changed, seq, err := store.EnqueueV2(ctx, item); err != nil || !changed || seq != 1 {
		t.Fatalf("enqueue: changed=%t seq=%d err=%v", changed, seq, err)
	}
	model := &V2ModelRef{ID: "fixture", ProviderID: "scripted"}
	if _, _, err := store.EnqueueV2Command(ctx, item, "plan", model); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("command admission: %v", err)
	}
	row, err := store.GetV2(ctx, sessionID)
	if err != nil || row.HasAgent || row.HasModel {
		t.Fatalf("session after failed command: agent=%q model=%q err=%v", row.Agent, row.ModelID, err)
	}
	entries, err := transcript.NewStore(store.db).List(ctx, sessionID, transcript.Filter{})
	if err != nil || len(entries) != 0 {
		t.Fatalf("transcript after failed command: entries=%+v err=%v", entries, err)
	}
	item.ID = "msg_next"
	events, seq, err := store.EnqueueV2Command(ctx, item, "plan", model)
	if err != nil || seq != 4 || len(events) != 2 || events[0].Sequence != 2 || events[1].Sequence != 3 {
		t.Fatalf("command after rollback: events=%+v seq=%d err=%v", events, seq, err)
	}
}

func TestV2IdleMoveSupersedesOnlyMoveControls(t *testing.T) {
	ctx := t.Context()
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "inbox.db"))
	seedV2WriteTestProjects(t, store)
	row := v2WriteTestRow("ses_move")
	if _, err := store.CreateV2(ctx, row); err != nil {
		t.Fatal(err)
	}
	for _, item := range []InboxItem{
		{ID: "msg_move_first", Type: "move"}, {ID: "msg_keep", Type: "user"}, {ID: "msg_move_second", Type: "move"},
	} {
		item.SessionID, item.Delivery, item.Payload = row.ID, "queue", json.RawMessage(`{}`)
		if _, changed, _, err := store.EnqueueV2(ctx, item); err != nil || !changed {
			t.Fatalf("enqueue %s: changed=%t err=%v", item.ID, changed, err)
		}
	}
	move := V2Move{Location: V2Location{Directory: "/two"}, ProjectID: "missing"}
	if _, err := store.ApplyV2Move(ctx, row.ID, move, "msg_move_first", row.Directory); err == nil {
		t.Fatal("moved to an unknown project")
	}
	move.ProjectID = "two"
	events, err := store.ApplyV2Move(ctx, row.ID, move, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		if events[i].ID == "" {
			t.Fatalf("move event missing ID: %+v", events[i])
		}
		events[i].ID = ""
	}
	assertV2MutationEvents(t, events, []V2MutationEvent{
		{Type: "session.inbox.cancelled", Sequence: 4, Version: 1, Data: V2MutationData{SessionID: row.ID, InboxID: "msg_move_first"}},
		{Type: "session.inbox.cancelled", Sequence: 5, Version: 1, Data: V2MutationData{SessionID: row.ID, InboxID: "msg_move_second"}},
		{Type: "session.moved", Sequence: 6, Version: 1, Data: V2MutationData{SessionID: row.ID, V2Move: &move}},
	})
	items, err := store.ListInboxV2(ctx, row.ID)
	if err != nil || len(items) != 1 || items[0].ID != "msg_keep" {
		t.Fatalf("after move: items=%+v err=%v", items, err)
	}
}

func TestV2InboxTransferRollsBackAndCancelFreesID(t *testing.T) {
	ctx := context.Background()
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "inbox.db"))
	seedV2WriteTestProjects(t, store)
	const sessionID = "ses_inbox"
	if _, err := store.CreateV2(ctx, v2WriteTestRow(sessionID)); err != nil {
		t.Fatal(err)
	}
	item := InboxItem{ID: "msg_inbox", SessionID: sessionID, Type: "user", Delivery: "queue", Payload: json.RawMessage(`{"text":"original"}`)}
	if _, _, _, err := store.EnqueueV2(ctx, item); err != nil {
		t.Fatal(err)
	}
	const trigger = `CREATE TRIGGER fail_inbox_sequence BEFORE UPDATE ON session_v2_sequence
		BEGIN SELECT RAISE(ABORT, 'sequence unavailable'); END`
	if _, err := store.db.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	record := json.RawMessage(`{"id":"msg_inbox","type":"user","time":{"created":123},"text":"original"}`)
	if changed, seq, err := store.DeliverInboxV2(ctx, sessionID, item.ID, record); err == nil || changed || seq != 0 {
		t.Fatalf("failed delivery: changed=%t seq=%d err=%v", changed, seq, err)
	}
	if items, err := store.ListInboxV2(ctx, sessionID); err != nil || len(items) != 1 || items[0].ID != item.ID {
		t.Fatalf("pending after failure: items=%+v err=%v", items, err)
	}
	if entries, err := transcript.NewStore(store.db).List(ctx, sessionID, transcript.Filter{}); err != nil || len(entries) != 0 {
		t.Fatalf("transcript after failure: entries=%+v err=%v", entries, err)
	}
	if _, err := store.db.Exec("DROP TRIGGER fail_inbox_sequence"); err != nil {
		t.Fatal(err)
	}
	if changed, seq, err := store.CancelInboxV2(ctx, sessionID, item.ID); err != nil || !changed || seq != 2 {
		t.Fatalf("cancel: changed=%t seq=%d err=%v", changed, seq, err)
	}
	item.Payload = json.RawMessage(`{"text":"new admission"}`)
	got, changed, seq, err := store.EnqueueV2(ctx, item)
	if err != nil || !changed || seq != 3 || string(got.Payload) != string(item.Payload) {
		t.Fatalf("retry after cancel: got=%+v changed=%t seq=%d err=%v", got, changed, seq, err)
	}
}

func TestV2InboxPendingReceiptTakesPrecedenceOverImport(t *testing.T) {
	ctx := context.Background()
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "inbox.db"))
	seedV2WriteTestProjects(t, store)
	const sourceSessionID = "ses_inbox"
	const importSessionID = "ses_import"
	if _, err := store.CreateV2(ctx, v2WriteTestRow(sourceSessionID)); err != nil {
		t.Fatal(err)
	}
	item := InboxItem{ID: "msg_imported", SessionID: sourceSessionID, Type: "user", Delivery: "queue", Payload: json.RawMessage(`{"text":"pending"}`)}
	if _, pending, found, err := store.FindInboxReceiptV2(ctx, item); err != nil || pending || found {
		t.Fatalf("absent receipt: pending=%t found=%t err=%v", pending, found, err)
	}
	if _, _, _, err := store.EnqueueV2(ctx, item); err != nil {
		t.Fatal(err)
	}
	record := json.RawMessage(`{"id":"msg_imported","type":"user","time":{"created":123},"text":"imported","agents":[]}`)
	if _, err := store.ImportV2(ctx, v2WriteTestRow(importSessionID), []json.RawMessage{record}); err != nil {
		t.Fatal(err)
	}
	retry := item
	retry.SessionID = importSessionID
	if _, _, _, err := store.FindInboxReceiptV2(ctx, retry); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("lookup foreign pending ID: %v", err)
	}
	if changed, seq, err := store.DeliverInboxV2(ctx, sourceSessionID, item.ID, record); !errors.Is(err, ErrInboxIDConflict) || changed || seq != 0 {
		t.Fatalf("deliver occupied ID: changed=%t seq=%d err=%v", changed, seq, err)
	}
	got, pending, found, err := store.FindInboxReceiptV2(ctx, item)
	if err != nil || !pending || !found || string(got.Payload) != string(item.Payload) {
		t.Fatalf("pending receipt after failed delivery: got=%+v pending=%t found=%t err=%v", got, pending, found, err)
	}
	if changed, seq, err := store.CancelInboxV2(ctx, sourceSessionID, item.ID); err != nil || !changed || seq != 2 {
		t.Fatalf("cancel: changed=%t seq=%d err=%v", changed, seq, err)
	}
	if _, _, _, err := store.EnqueueV2(ctx, item); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("enqueue after foreign import: %v", err)
	}
	got, pending, found, err = store.FindInboxReceiptV2(ctx, retry)
	if err != nil || pending || !found || got.Time.Created != 123 || got.Delivery != "queue" || string(got.Payload) != `{"text":"imported","agents":[]}` {
		t.Fatalf("replay imported user: got=%+v pending=%t found=%t err=%v", got, pending, found, err)
	}
}
