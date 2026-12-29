package session

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestV2ExecutionClaimTransfersWithRestartNotice(t *testing.T) {
	ctx := t.Context()
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "execution.db"))
	seedV2WriteTestProjects(t, store)
	const sid = "ses_execution"
	if _, err := store.CreateV2(ctx, v2WriteTestRow(sid)); err != nil {
		t.Fatal(err)
	}
	started := int64(100)
	first := V2ExecutionClaim{SessionID: sid, ID: "msg_initial", OwnerPID: 123, OwnerStart: "old"}
	if seq, err := store.CommitV2TurnEvent(ctx, sid, V2TurnChange{Started: &started, Claim: &first}); err != nil || seq != 1 {
		t.Fatalf("commit execution start: seq=%d err=%v", seq, err)
	}
	second := V2ExecutionClaim{SessionID: sid, ID: "msg_resumed", OwnerPID: 456, OwnerStart: "new", Attempts: 1, RestartID: first.ID}
	if _, err := store.CommitV2TurnEvent(ctx, sid, V2TurnChange{Started: &started, Claim: &second}); !errors.Is(err, ErrV2ExecutionClaimChanged) {
		t.Fatalf("second execution cannot replace an unobserved claim: %v", err)
	}
	note := InboxItem{ID: "msg_conflict", SessionID: sid, Type: "user", Delivery: "steer", Payload: json.RawMessage(`{"text":"fixture"}`)}
	if _, _, _, err := store.EnqueueV2(ctx, note); err != nil {
		t.Fatal(err)
	}
	note.Type = "synthetic"
	if _, _, err := store.ClaimV2ExecutionRecovery(ctx, second, first.ID, &note); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("conflicting receipt must abort the transfer: %v", err)
	}
	if got, err := store.GetV2ExecutionClaim(ctx, sid); err != nil || got == nil || *got != first {
		t.Fatalf("claim after rolled-back transfer: %+v, %v", got, err)
	}
	note.ID = second.RestartID
	if changed, seq, err := store.ClaimV2ExecutionRecovery(ctx, second, first.ID, &note); err != nil || !changed || seq != 3 {
		t.Fatalf("transfer claim and admit notice: changed=%t seq=%d err=%v", changed, seq, err)
	}
	third := second
	third.ID, third.Attempts = "msg_resumed_again", 2
	if _, _, err := store.ClaimV2ExecutionRecovery(ctx, third, first.ID, &note); !errors.Is(err, ErrV2ExecutionClaimChanged) {
		t.Fatalf("stale owner can no longer transfer the claim: %v", err)
	}
	if changed, _, err := store.ClaimV2ExecutionRecovery(ctx, third, second.ID, &note); err != nil || changed {
		t.Fatalf("another recovery must reuse the pending notice: changed=%t err=%v", changed, err)
	}
	if got, err := store.ListV2ExecutionClaims(ctx); err != nil || len(got) != 1 || got[0] != third {
		t.Fatalf("claim after second recovery: %+v, %v", got, err)
	}
	// The preceding listener version knows only how to project completion.
	completed := started + 1
	if seq, err := store.CommitV2TurnEvent(ctx, sid, V2TurnChange{Completed: &completed, Outcome: "succeeded"}); err != nil || seq != 4 {
		t.Fatalf("commit older listener terminal: seq=%d err=%v", seq, err)
	}
	if got, err := store.GetV2ExecutionClaim(ctx, sid); err != nil || got != nil {
		t.Fatalf("terminal left an execution claim: %+v, %v", got, err)
	}
}
