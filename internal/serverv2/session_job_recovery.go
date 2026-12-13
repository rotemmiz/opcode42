package serverv2

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

func (runtime *promptRuntime) recoverShellJobs(shells []v2shell.RecoveredToolShell, resumeInterrupted bool) error {
	// Bootstrap settles all adopted tool calls before starting any watcher or turn.
	ctx := runtime.parent
	jobs, err := runtime.writer.sessions.ListV2ShellJobs(ctx)
	if err != nil {
		return err
	}
	pending := make(map[string]session.V2ShellJob, len(jobs))
	for _, job := range jobs {
		pending[job.ShellID] = job
	}
	var adopted []*toolShellJob
	resumes := make(map[string]session.ReadRow)
	for _, shell := range shells {
		id := shell.Process.Info().ID
		if stored := pending[id]; stored.Cancelled {
			shell.Process.Stop()
			continue
		}
		job, resume, err := runtime.adoptShellJob(ctx, shell)
		if err != nil {
			slog.Warn("adopt V2 shell job", "shell", id, "error", err)
			continue
		}
		delete(pending, id)
		if resume != nil {
			resumes[resume.ID] = *resume
		}
		if job != nil {
			if shell.Finished {
				// Put offline output in the inbox before starting a resumed
				// model request, together with any restart notice.
				ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				err := runtime.completeToolShell(ctx, job, false)
				cancel()
				if err == nil {
					resumes[job.owner.ID] = job.owner
					continue
				}
				slog.Warn("complete offline V2 shell job", "shell", id, "error", err)
			}
			adopted = append(adopted, job)
		}
	}

	// A second listener can use the same database. Only recover jobs whose
	// owning process is gone. Resolve against the observed row inside SQLite
	// so a takeover that changed the owner can't be overwritten.
	alive := make(map[listenerOwner]bool)
	for _, job := range jobs {
		if _, exists := pending[job.ShellID]; !exists {
			continue
		}
		owner := listenerOwner{pid: job.OwnerPID, started: job.OwnerStart}
		live, checked := alive[owner]
		if !checked {
			live = owner.alive()
			alive[owner] = live
		}
		if !live {
			if err := runtime.reportLostShellJob(ctx, job); err != nil && !errors.Is(err, session.ErrNotFound) {
				slog.Warn("recover lost V2 shell job", "shell", job.ShellID, "error", err)
			}
		}
	}
	defer runtime.writer.lockMutations()()
	if resumeInterrupted {
		recovered, err := runtime.recoverExecutions(ctx)
		if err != nil {
			return err
		}
		for _, claim := range recovered {
			delete(resumes, claim.SessionID)
			runtime.mu.Lock()
			runtime.startLocked(claim.SessionID, wakeAll, &claim)
			runtime.mu.Unlock()
		}
	}
	for _, job := range adopted {
		runtime.shellJobs[job.process.Info().ID] = job
		runtime.watchToolShell(job, job.directory)
	}
	inbox := promptInbox{writer: runtime.writer, wake: runtime.wake}
	for _, row := range resumes {
		inbox.resumeSynthetic(row)
	}
	return nil
}

func (runtime *promptRuntime) adoptShellJob(ctx context.Context, shell v2shell.RecoveredToolShell) (*toolShellJob, *session.ReadRow, error) {
	row, err := runtime.writer.sessions.GetV2(ctx, shell.SessionID)
	if err != nil {
		return nil, nil, err
	}
	if row.Slug != shell.Owner.Slug || row.Time.Created != shell.Owner.Created {
		return nil, nil, session.ErrNotFound
	}
	receipt := session.InboxItem{ID: shell.Owner.NotificationID, SessionID: row.ID, Type: "synthetic"}
	_, pending, found, err := runtime.writer.sessions.FindInboxReceiptV2(ctx, receipt)
	if err != nil {
		return nil, nil, err
	}
	if found {
		if pending {
			return nil, &row, nil
		}
		return nil, nil, nil
	}

	handoff, err := runtime.shellHandoff(ctx, row, shell)
	if err != nil {
		return nil, nil, err
	}
	if handoff == nil && !shell.Background {
		// A retained foreground pipe can outlive a call already settled by
		// its first listener. It no longer needs a completion watcher.
		shell.Process.Stop()
		return nil, nil, nil
	}
	job := &toolShellJob{owner: row, directory: shell.Location, process: shell.Process}
	info := shell.Process.Info()
	var note *session.InboxItem
	if handoff != nil {
		note = handoff.note
	}
	seq, err := runtime.writer.sessions.TrackV2ShellJobs(ctx, []session.V2ShellJob{job.record(info)}, note)
	if err != nil {
		return nil, nil, err
	}
	if note != nil {
		inbox := promptInbox{writer: runtime.writer}
		inbox.publishAdmission(inbox.sessionDirectory(row), *note, seq)
	}
	if handoff != nil {
		if err := handoff.settle(ctx, info); err != nil {
			return nil, nil, err
		}
		if handoff.resume {
			return job, &row, nil
		}
	}
	return job, nil, nil
}

func (runtime *promptRuntime) reportLostShellJob(ctx context.Context, job session.V2ShellJob) error {
	row, err := runtime.writer.sessions.GetV2(ctx, job.SessionID)
	if err != nil {
		return err
	}
	reason := "Command cancelled because the server restarted"
	if job.Cancelled {
		reason = "Command cancelled"
	}
	info := v2shell.Info{ID: job.ShellID, Command: job.Command, Status: v2shell.Killed}
	payload, err := shellNotification(info, reason, false, job.ShellID)
	if err != nil {
		return err
	}
	item := session.InboxItem{ID: job.ReceiptID, SessionID: row.ID, Type: "synthetic", Delivery: inboxSteer,
		Time: session.InboxTime{Created: time.Now().UnixMilli()}, Payload: payload}
	changed, seq, err := runtime.writer.sessions.RecoverV2ShellJob(ctx, job, item)
	if changed {
		inbox := promptInbox{writer: runtime.writer}
		inbox.publishAdmission(inbox.sessionDirectory(row), item, seq)
	}
	return err
}
