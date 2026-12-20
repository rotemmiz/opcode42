package session

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/message"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

func TestForkV2ProjectsSettledHistory(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	seedV2WriteTestProjects(t, store)
	source := v2WriteTestRow("ses_source")
	source.Title = "Source (fork #2)"
	source.Agent, source.HasAgent = "build", true
	source.ModelID, source.ProviderID, source.HasModel = "model", "provider", true
	source.Cost, source.Tokens.Input = 1.25, 13
	source.Native = &NativeFields{
		TitlePresent: true, Variant: new("custom"), Archived: new(10.0), Busy: new(3.0), Idle: new(4.0), Viewed: new(4.0),
		Outcome: new("completed"), Metadata: json.RawMessage(`{"scope":"shared"}`), Permissions: json.RawMessage(`[]`),
	}
	if _, err := store.CreateV2(ctx, source); err != nil {
		t.Fatal(err)
	}
	history := transcript.NewStore(store.db)
	legacy := message.NewStore(store.db)
	const messageID = "msg_legacy"
	user := &message.UserMessage{ID: messageID, SessionID: source.ID, Role: message.RoleUser}
	user.Time.Created = 1
	if err := legacy.PutMessage(ctx, message.Info{User: user}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.PutPart(ctx, &message.TextPart{
		PartBase: message.PartBase{ID: "prt_legacy", SessionID: source.ID, MessageID: messageID},
		Type:     "text", Text: "legacy text",
	}); err != nil {
		t.Fatal(err)
	}
	const compaction = `{"id":"msg_summary","type":"compaction","status":"completed","summary":"summary","metadata":{"keepID":"msg_legacy","subagents":["ses_agent"],"background":["job_pending"],"numeric":9007199254740995}}`
	for _, raw := range []string{
		`{"id":"msg_open","type":"assistant","time":{"created":2},"content":[]}`,
		`{"id":"msg_shell","type":"shell","status":"running"}`,
		compaction,
		`{"id":"msg_tail","type":"compaction","status":"running"}`,
	} {
		if err := history.AppendNative(ctx, source.ID, json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
	}
	pending := InboxItem{ID: "msg_pending", SessionID: source.ID, Type: "user", Delivery: "queue", Payload: json.RawMessage(`{"text":"pending"}`)}
	if _, _, _, err := store.EnqueueV2(ctx, pending); err != nil {
		t.Fatal(err)
	}
	sourceBefore, err := store.GetV2(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}

	result, err := store.ForkV2(ctx, source.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	child, event := result.Session, result.Event
	boundary := V2ForkBoundary{Type: "through", MessageID: "msg_tail"}
	if child.ParentID != "" || child.ID == source.ID || child.Title != "Source (fork #3)" ||
		child.Directory != source.Directory || child.Agent != source.Agent || child.ModelID != source.ModelID ||
		child.Cost != 0 || child.Tokens.Input != 0 || child.Time.Archived != nil || child.Native.Busy != nil ||
		child.Native.Idle != nil || child.Native.Viewed != nil || child.Native.Outcome != nil ||
		!reflect.DeepEqual(child.Native.Fork, &V2Fork{SessionID: source.ID, Boundary: boundary}) ||
		!reflect.DeepEqual(child.Native.Variant, source.Native.Variant) ||
		!reflect.DeepEqual(child.Native.Metadata, source.Native.Metadata) ||
		!reflect.DeepEqual(child.Native.Permissions, source.Native.Permissions) {
		t.Fatalf("unexpected fork row: %+v, native %+v", child, child.Native)
	}
	if event.Type != "session.forked" || event.Sequence != 0 || event.Version != 2 || event.Data.SessionID != child.ID ||
		event.Data.ParentID != source.ID || string(event.Data.InstructionEntries) != "[]" || !reflect.DeepEqual(event.Data.Boundary, &boundary) {
		t.Fatalf("unexpected fork event: %+v", event)
	}
	if child.Time.Updated != child.Time.Created || result.Notice.Time.Created <= child.Time.Updated {
		t.Fatalf("fork snapshot updated at %d, created at %d, notice at %d", child.Time.Updated, child.Time.Created, result.Notice.Time.Created)
	}
	expected := child
	expected.Time.Updated = result.Notice.Time.Created
	if saved, err := store.GetV2(ctx, child.ID); err != nil || !reflect.DeepEqual(saved, expected) {
		t.Fatalf("stored fork = %+v, %v; want %+v", saved, err, expected)
	}
	entries, err := history.List(ctx, child.ID, transcript.Filter{Order: "asc"})
	if err != nil || len(entries) != 2 {
		t.Fatalf("fork history = %+v, %v", entries, err)
	}
	prefix := "msg_" + strings.TrimPrefix(event.ID, "evt_") + "_"
	if entries[0].ID != prefix+"1" || !strings.Contains(string(entries[0].Native), `"text":"legacy text"`) ||
		entries[1].ID != prefix+"4" || !strings.Contains(string(entries[1].Native), `"metadata":{"keepID":"`+prefix+`1","numeric":9007199254740995}`) {
		t.Fatalf("rekeyed records = %s, %s", entries[0].Native, entries[1].Native)
	}
	if items, err := store.ListInboxV2(ctx, child.ID); err != nil || len(items) != 1 || !reflect.DeepEqual(items[0], result.Notice) ||
		items[0].ID != "msg_fork_notice_"+child.ID || items[0].Type != "synthetic" || items[0].Delivery != "steer" || result.NoticeSequence != 6 {
		t.Fatalf("fork inbox = %+v, %v", items, err)
	}
	if items, err := store.ListInboxV2(ctx, source.ID); err != nil || len(items) != 1 || items[0].ID != pending.ID {
		t.Fatalf("source inbox = %+v, %v", items, err)
	}
	if saved, err := store.GetV2(ctx, source.ID); err != nil || !reflect.DeepEqual(saved, sourceBefore) {
		t.Fatalf("source changed: %+v, %v", saved, err)
	}
	if entries, err := history.List(ctx, source.ID, transcript.Filter{MessageID: "msg_summary"}); err != nil || len(entries) != 1 || string(entries[0].Native) != compaction {
		t.Fatalf("source compaction changed: %+v, %v", entries, err)
	}
	events, err := store.UpdateV2(ctx, child.ID, V2Patch{Title: new("after fork")})
	if err != nil || len(events) != 1 || events[0].Sequence != 7 {
		t.Fatalf("subsequent mutation = %+v, %v", events, err)
	}

	early, err := store.ForkV2(ctx, source.ID, new(messageID))
	first := early.Session
	if err != nil || first.Native.Fork.Boundary != (V2ForkBoundary{Type: "before", MessageID: messageID}) {
		t.Fatalf("first-message boundary = %+v, %v", first, err)
	}
	if entries, err := history.List(ctx, first.ID, transcript.Filter{}); err != nil || len(entries) != 0 {
		t.Fatalf("exclusive first-message history = %+v, %v", entries, err)
	}
	for _, attempt := range []struct {
		id     string
		before *string
		want   error
	}{
		{source.ID, &pending.ID, ErrV2ForkBoundaryNotFound},
		{source.ID, &entries[0].ID, ErrV2ForkBoundaryNotFound},
		{first.ID, nil, ErrV2ForkEmpty},
		{"ses_missing", nil, ErrNotFound},
	} {
		if _, err := store.ForkV2(ctx, attempt.id, attempt.before); !errors.Is(err, attempt.want) {
			t.Fatalf("fork rejection = %v; want %v", err, attempt.want)
		}
	}
	rows, err := store.ListV2(ctx, ReadFilter{})
	if err != nil || len(rows) != 3 {
		t.Fatalf("sessions after rejected forks = %+v, %v", rows, err)
	}
}

func TestForkV2PreservesSparseEventSequencesAcrossRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "fork.db")
	store := openV2WriteTestStore(t, path)
	seedV2WriteTestProjects(t, store)
	source := v2WriteTestRow("ses_sparse")
	if _, err := store.CreateV2(ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateV2(ctx, source.ID, V2Patch{Title: new("sparse")}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SelectV2Agent(ctx, source.ID, "build"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SelectV2Model(ctx, source.ID, V2ModelRef{ID: "model", ProviderID: "provider"}); err != nil {
		t.Fatal(err)
	}
	const inboxID = "msg_inbox"
	item := InboxItem{ID: inboxID, SessionID: source.ID, Type: "user", Delivery: "queue", Payload: json.RawMessage(`{"text":"inbox"}`)}
	if _, _, _, err := store.EnqueueV2(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.DeliverInboxV2(ctx, source.ID, item.ID, json.RawMessage(`{"id":"msg_inbox","type":"user","text":"inbox"}`)); err != nil {
		t.Fatal(err)
	}
	const activeID = "msg_active"
	active := json.RawMessage(`{"id":"msg_active","type":"assistant","time":{"created":1},"content":[]}`)
	if _, err := store.CommitV2TurnEvent(ctx, source.ID, V2TurnChange{Append: []json.RawMessage{active}}); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store = openV2WriteTestStore(t, path)
	history := transcript.NewStore(store.db)

	full, err := store.ForkV2(ctx, source.ID, nil)
	if err != nil || full.NoticeSequence != 7 || full.Session.Native.Fork.Boundary.MessageID != activeID {
		t.Fatalf("full fork = %+v, %v", full, err)
	}
	for _, attempt := range []struct {
		id        string
		before    *string
		noticeSeq int64
		sequences []int
	}{
		{source.ID, new(inboxID), 4, []int{2, 3}},
		{source.ID, new(activeID), 6, []int{2, 3, 5}},
		{full.Session.ID, nil, 6, []int{2, 3, 5}},
	} {
		fork, err := store.ForkV2(ctx, attempt.id, attempt.before)
		if err != nil || fork.NoticeSequence != attempt.noticeSeq {
			t.Fatalf("fork = %+v, %v; notice sequence should be %d", fork, err, attempt.noticeSeq)
		}
		entries, err := history.List(ctx, fork.Session.ID, transcript.Filter{Order: "asc"})
		if err != nil || len(entries) != len(attempt.sequences) {
			t.Fatalf("fork history = %+v, %v; want slots %v", entries, err, attempt.sequences)
		}
		prefix := "msg_" + strings.TrimPrefix(fork.Event.ID, "evt_") + "_"
		for index, sequence := range attempt.sequences {
			if want := prefix + strconv.Itoa(sequence); entries[index].ID != want {
				t.Errorf("message ID = %s; want %s", entries[index].ID, want)
			}
		}
	}
}

func TestForkV2RollsBackWhenNoticeCannotQueue(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	seedV2WriteTestProjects(t, store)
	source := v2WriteTestRow("ses_source")
	record := json.RawMessage(`{"id":"msg_source","type":"user","text":"source"}`)
	if _, err := store.ImportV2(ctx, source, []json.RawMessage{record}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		CREATE TRIGGER reject_fork_notice BEFORE INSERT ON session_v2_inbox
		WHEN NEW.id GLOB 'msg_fork_notice_*'
		BEGIN SELECT RAISE(ABORT, 'reject fork notice'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ForkV2(ctx, source.ID, nil); err == nil || !strings.Contains(err.Error(), "reject fork notice") {
		t.Fatalf("fork error = %v", err)
	}
	rows, err := store.ListV2(ctx, ReadFilter{})
	if err != nil || len(rows) != 1 || rows[0].ID != source.ID {
		t.Fatalf("sessions after rollback = %+v, %v", rows, err)
	}
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM session_transcript`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("transcript count after rollback = %d, %v", count, err)
	}
}
