package session

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/rotemmiz/opcode42/internal/media"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

func TestV2MediaOwnershipSurvivesPromotionAndFork(t *testing.T) {
	ctx := t.Context()
	writeMedia := media.WithSessionExternalization(ctx)
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "media.db"))
	seedV2WriteTestProjects(t, store)
	const sessionID = "ses_media"
	if _, err := store.CreateV2(ctx, v2WriteTestRow(sessionID)); err != nil {
		t.Fatal(err)
	}
	const file = `{"data":"YWJj","mime":"text/plain","source":{"type":"inline"}}`
	const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	item := InboxItem{ID: "msg_first", SessionID: sessionID, Type: "user", Delivery: "steer",
		Payload: json.RawMessage(`{"text":"first","files":[` + file + `]}`)}
	if _, changed, _, err := store.EnqueueV2(writeMedia, item); err != nil || !changed {
		t.Fatalf("enqueue first: changed=%v, err=%v", changed, err)
	}
	second := item
	second.ID = "msg_second"
	if _, changed, _, err := store.EnqueueV2(writeMedia, second); err != nil || !changed {
		t.Fatalf("enqueue second: changed=%v, err=%v", changed, err)
	}
	native := json.RawMessage(`{"id":"msg_first","type":"user","text":"first","time":{"created":1},"files":[` + file + `]}`)
	if changed, _, err := store.DeliverInboxV2(ctx, sessionID, item.ID, native); err != nil || !changed {
		t.Fatalf("deliver with flag disabled: changed=%v, err=%v", changed, err)
	}
	fork, err := store.ForkV2(ctx, sessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	history := transcript.NewStore(store.db)
	for _, id := range []string{sessionID, fork.Session.ID} {
		records, err := history.List(ctx, id, transcript.Filter{Type: "user", Media: transcript.MediaStored})
		if err != nil || len(records) != 1 || !bytes.Contains(records[0].Native, []byte(media.SessionURI+hash)) {
			t.Fatalf("stored %s history = %+v, err=%v", id, records, err)
		}
	}
	var blobs, refs int
	if err := store.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM session_v2_media),
		(SELECT count(*) FROM session_v2_media_ref)`).Scan(&blobs, &refs); err != nil || blobs != 1 || refs != 3 {
		t.Fatalf("deduplicated media: blobs=%d, refs=%d, err=%v", blobs, refs, err)
	}
	if err := store.InlineMediaV2(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.InlineMediaV2(ctx); err != nil {
		t.Fatalf("repeat inline: %v", err)
	}
	if _, err := store.ReadMediaV2(ctx, hash, true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("inlined blob was retained: %v", err)
	}
	for _, id := range []string{sessionID, fork.Session.ID} {
		records, err := history.List(ctx, id, transcript.Filter{Type: "user", Media: transcript.MediaStored})
		if err != nil || len(records) != 1 || !bytes.Contains(records[0].Native, []byte(`"data":"YWJj"`)) {
			t.Fatalf("restored %s history = %+v, err=%v", id, records, err)
		}
	}
	pending, err := store.ListInboxMediaV2(ctx, sessionID, true)
	if err != nil || len(pending) != 1 || !bytes.Contains(pending[0].Payload, []byte(`"data":"YWJj"`)) {
		t.Fatalf("restored inbox = %+v, err=%v", pending, err)
	}
}
