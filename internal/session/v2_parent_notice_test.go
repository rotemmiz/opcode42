package session

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

func TestV2ParentNoticeCommitsWithChildCompletion(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "subagent.db")
	store := openV2WriteTestStore(t, path)
	seedV2WriteTestProjects(t, store)
	parent, err := store.CreateV2(ctx, v2WriteTestRow("ses_subagent_parent"))
	if err != nil {
		t.Fatal(err)
	}
	child := v2WriteTestRow("ses_subagent_child")
	child.ParentID = parent.ID
	if _, err := store.CreateV2(ctx, child); err != nil {
		t.Fatal(err)
	}
	claim := V2ExecutionClaim{SessionID: child.ID, ID: "msg_current", OwnerPID: 1, OwnerStart: "fixture"}
	if _, err := store.CommitV2TurnEvent(ctx, child.ID, V2TurnChange{Started: new(int64(30)), Claim: &claim}); err != nil {
		t.Fatal(err)
	}

	occupied := InboxItem{ID: "msg_existing", SessionID: parent.ID, Type: "user", Delivery: "steer", Payload: json.RawMessage(`{"text":"existing"}`)}
	if _, _, _, err := store.EnqueueV2(ctx, occupied); err != nil {
		t.Fatal(err)
	}
	notice := V2ParentNotice{
		ClaimID: claim.ID, Parent: parent, Wake: true,
		Item: InboxItem{ID: occupied.ID, SessionID: parent.ID, Type: "synthetic", Delivery: "steer", Payload: json.RawMessage(`{"text":"complete"}`)},
	}
	change := V2TurnChange{Completed: new(int64(40)), Outcome: "succeeded"}
	if _, _, err := store.CommitV2TurnAndNotify(ctx, child.ID, change, notice); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("receipt conflict should roll back settlement: %v", err)
	}
	if current, err := store.GetV2ExecutionClaim(ctx, child.ID); err != nil || current == nil || current.ID != claim.ID {
		t.Fatalf("failed notice released the child claim: %v, %v", current, err)
	}

	notice.Item.ID = "msg_subagent_notice"
	if seq, parentSeq, err := store.CommitV2TurnAndNotify(ctx, child.ID, change, notice); err != nil || seq != 2 || parentSeq != 2 {
		t.Fatalf("commit child terminal and notice: %d, %d, %v", seq, parentSeq, err)
	}
	reopened := openV2WriteTestStore(t, path)
	if claim, err := reopened.GetV2ExecutionClaim(ctx, child.ID); err != nil || claim != nil {
		t.Fatalf("child claim survived terminal commit: %v, %v", claim, err)
	}
	if _, _, err := reopened.CommitV2TurnAndNotify(ctx, child.ID, change, notice); !errors.Is(err, ErrV2ExecutionClaimChanged) {
		t.Fatalf("released child completed twice: %v", err)
	}
	if ids, err := reopened.V2PendingInboxWakes(ctx); err != nil || !slices.Equal(ids, []string{parent.ID}) {
		t.Fatalf("parent wake did not survive restart: %v, %v", ids, err)
	}
	if err := reopened.RetireV2InboxWakes(ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	if ids, err := reopened.V2PendingInboxWakes(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("interrupt did not retire the wake: %v, %v", ids, err)
	}
	if inbox, err := reopened.ListInboxV2(ctx, parent.ID); err != nil || len(inbox) != 2 || inbox[1].ID != notice.Item.ID {
		t.Fatalf("interrupt discarded or duplicated the notice: %v, %v", inbox, err)
	}
}
