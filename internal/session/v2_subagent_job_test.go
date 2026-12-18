package session

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestV2SubagentAdmissionAndSettlementAreAtomic(t *testing.T) {
	ctx := t.Context()
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "subagent-job.db"))
	seedV2WriteTestProjects(t, store)
	parent, err := store.CreateV2(ctx, v2WriteTestRow("ses_subagent_job_parent"))
	if err != nil {
		t.Fatal(err)
	}
	childID := "ses_subagent_job_child"
	input := V2SubagentLaunch{
		Parent: parent, Agent: "explore",
		Item: InboxItem{ID: "msg_owned_elsewhere", SessionID: childID, Type: "user", Delivery: "steer", Payload: json.RawMessage(`{"text":"fixture"}`)},
		Job:  V2SubagentJob{ReceiptID: "msg_first_result", ChildID: childID, ParentID: parent.ID, Agent: "Explore", Description: "First", Started: 100},
	}
	occupied := input.Item
	occupied.SessionID = parent.ID
	if _, _, _, err := store.EnqueueV2(ctx, occupied); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LaunchV2Subagent(ctx, input); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("conflicting child prompt did not roll back admission: %v", err)
	}
	if _, err := store.GetV2(ctx, childID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("conflicting prompt left an unstarted child: %v", err)
	}
	input.Item.ID = "msg_first_prompt"
	first, err := store.LaunchV2Subagent(ctx, input)
	if err != nil || !first.JobStarted || !first.ChildCreated || first.Child.ParentID != parent.ID {
		t.Fatalf("start a child and its job: %+v, %v", first, err)
	}

	input.Existing = &first.Child
	input.Item.ID = "msg_join_prompt"
	input.Job.ReceiptID = "msg_unused_receipt"
	joined, err := store.LaunchV2Subagent(ctx, input)
	if err != nil || joined.JobStarted || joined.Job.ReceiptID != first.Job.ReceiptID {
		t.Fatalf("follow-up changed the running generation: %+v, %v", joined, err)
	}
	if cancelled, err := store.CancelV2SubagentJob(ctx, childID, 200); err != nil || cancelled == nil ||
		cancelled.CancelledAt == nil || *cancelled.CancelledAt != 200 {
		t.Fatalf("persist cancellation before settling child: %+v, %v", cancelled, err)
	}
	input.Item.ID, input.Job.ReceiptID, input.Job.Started = "msg_next_prompt", "msg_next_result", 201
	next, err := store.LaunchV2Subagent(ctx, input)
	if err != nil || !next.JobStarted {
		t.Fatalf("follow-up after cancellation did not start a new generation: %+v, %v", next, err)
	}
	if got, err := store.V2SubagentJob(ctx, childID); err != nil || got == nil || got.ReceiptID != first.Job.ReceiptID {
		t.Fatalf("cancelled generation must settle before the replacement: %+v, %v", got, err)
	}
	claim := V2ExecutionClaim{SessionID: childID, ID: "msg_child_claim", OwnerPID: 1, OwnerStart: "fixture"}
	if _, err := store.CommitV2TurnEvent(ctx, childID, V2TurnChange{Started: new(int64(202)), Claim: &claim}); err != nil {
		t.Fatal(err)
	}
	notice := V2ParentNotice{
		ClaimID: claim.ID, JobReceipt: first.Job.ReceiptID, Parent: parent, Wake: true,
		Item: InboxItem{ID: first.Job.ReceiptID, SessionID: parent.ID, Type: "synthetic", Delivery: "steer",
			Payload: json.RawMessage(`{"text":"First generation cancelled"}`)},
	}
	if _, _, err := store.CommitV2TurnAndNotify(ctx, childID, V2TurnChange{Completed: new(int64(203)), Outcome: "interrupted"}, notice); err != nil {
		t.Fatal(err)
	}
	if remaining, err := store.ListV2SubagentJobs(ctx); err != nil || len(remaining) != 1 || remaining[0].ReceiptID != next.Job.ReceiptID {
		t.Fatalf("terminal commit disturbed the new generation: %+v, %v", remaining, err)
	}
	if err := store.ReconcileV2SubagentJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if remaining, err := store.ListV2SubagentJobs(ctx); err != nil || len(remaining) != 1 {
		t.Fatalf("startup discarded a job with a pending prompt: %+v, %v", remaining, err)
	}
}
