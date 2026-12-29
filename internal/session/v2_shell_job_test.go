package session

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestV2ShellJobTransfersToInbox(t *testing.T) {
	ctx := t.Context()
	store := openV2WriteTestStore(t, filepath.Join(t.TempDir(), "jobs.db"))
	seedV2WriteTestProjects(t, store)
	const sessionID = "ses_shell_job"
	if _, err := store.CreateV2(ctx, v2WriteTestRow(sessionID)); err != nil {
		t.Fatal(err)
	}

	job := V2ShellJob{ShellID: "sh_fixture", SessionID: sessionID, ReceiptID: "msg_finished",
		Command: "echo fixture", Created: 123, OwnerPID: 42, OwnerStart: "old"}
	notification := InboxItem{SessionID: sessionID, ID: job.ReceiptID, Type: "synthetic", Delivery: "steer",
		Payload: json.RawMessage(`{"text":"finished"}`)}
	note := notification
	note.ID = "msg_background"
	if seq, err := store.TrackV2ShellJobs(ctx, []V2ShellJob{job}, &note); err != nil || seq != 1 {
		t.Fatalf("track shell and note: seq=%d err=%v", seq, err)
	}
	other := job
	other.ShellID, other.ReceiptID = "sh_other", "msg_other"
	if _, err := store.TrackV2ShellJobs(ctx, []V2ShellJob{other}, &note); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("background note retry should roll back the new job: %v", err)
	}
	if got, err := store.ListV2ShellJobs(ctx); err != nil || len(got) != 1 || got[0] != job {
		t.Fatalf("jobs after failed admission: %+v, %v", got, err)
	}

	next := job
	next.OwnerStart = "new"
	if _, err := store.TrackV2ShellJobs(ctx, []V2ShellJob{next}, nil); err != nil {
		t.Fatal(err)
	}
	if changed, _, err := store.RecoverV2ShellJob(ctx, job, notification); err != nil || changed {
		t.Fatalf("stale owner recovered an adopted job: changed=%t err=%v", changed, err)
	}
	// An older listener uses the same inbox admission without knowing about
	// the journal. Its completion must retire the job before inbox deletion.
	if _, changed, seq, err := store.EnqueueV2(ctx, notification); err != nil || !changed || seq != 2 {
		t.Fatalf("enqueue shell result: changed=%t seq=%d err=%v", changed, seq, err)
	}
	if _, err := store.TrackV2ShellJobs(ctx, []V2ShellJob{next}, nil); !errors.Is(err, ErrInboxIDConflict) {
		t.Fatalf("an admitted receipt must prevent another adoption: %v", err)
	}
	if changed, _, err := store.CancelInboxV2(ctx, sessionID, notification.ID); err != nil || !changed {
		t.Fatalf("remove pending notice: changed=%t err=%v", changed, err)
	}
	if got, err := store.ListV2ShellJobs(ctx); err != nil || len(got) != 0 {
		t.Fatalf("settled job returned after its receipt was removed: %+v, %v", got, err)
	}

	if _, err := store.TrackV2ShellJobs(ctx, []V2ShellJob{other}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.CancelV2ShellJob(ctx, other); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.ListV2ShellJobs(ctx)
	if err != nil || len(jobs) != 1 || !jobs[0].Cancelled {
		t.Fatalf("lost job did not retain its cancellation: %+v, %v", jobs, err)
	}
	notification.ID = other.ReceiptID
	if changed, seq, err := store.RecoverV2ShellJob(ctx, jobs[0], notification); err != nil || !changed || seq != 4 {
		t.Fatalf("recover job: changed=%t seq=%d err=%v", changed, seq, err)
	}
	if changed, _, err := store.RecoverV2ShellJob(ctx, jobs[0], notification); err != nil || changed {
		t.Fatalf("recovered the job twice: changed=%t err=%v", changed, err)
	}
}
