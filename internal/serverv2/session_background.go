package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

var errShellJobCancelled = promptFault{Type: "unknown", Message: "Command cancelled"}

type toolShellJob struct {
	owner        session.ReadRow
	directory    string
	process      *v2shell.Process
	stopWait     context.CancelFunc
	backgrounded bool
	cancelledAt  int64
	inCodeMode   bool
}

func (runtime *promptRuntime) background(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	writeMutationResult(w, r, sessionID, runtime.backgroundWork(ctx, sessionID))
}

func (runtime *promptRuntime) backgroundWork(ctx context.Context, sessionID string) error {
	defer runtime.writer.lockMutations()()
	row, err := runtime.writer.sessions.GetV2(ctx, sessionID)
	if err != nil {
		return err
	}
	type blockingShell struct {
		job  *toolShellJob
		info v2shell.Info
	}
	var blocking []blockingShell
	for _, job := range runtime.shellJobs {
		if job.inCodeMode || job.backgrounded || job.cancelledAt != 0 || job.owner.ID != sessionID ||
			job.owner.Slug != row.Slug || job.owner.Time.Created != row.Time.Created {
			continue
		}
		if info := job.process.Info(); info.Status == v2shell.Running {
			blocking = append(blocking, blockingShell{job, info})
		}
	}
	var scripts []string
	if runtime.codeModeJobs != nil {
		for id, run := range runtime.codeModeJobs.active {
			if run.info.SessionID == sessionID && !run.backgrounded() && runtime.codeModeJobs.current(run) {
				scripts = append(scripts, id)
			}
		}
		slices.Sort(scripts)
	}
	if len(blocking) == 0 && len(scripts) == 0 {
		return nil
	}
	slices.SortFunc(blocking, func(a, b blockingShell) int { return strings.Compare(a.info.ID, b.info.ID) })
	note := []string{"User requested that active blocking work be moved to the background.", "", "Backgrounded work:"}
	for _, shell := range blocking {
		note = append(note, "- shell: "+shell.info.Command)
	}
	for range scripts {
		note = append(note, "- codemode: "+codeModeJobTitle)
	}
	note = append(note, "", "The backgrounded work is still unfinished. Move on to other work if you can. If there is nothing else useful to do, finish your response. Do not wait, sleep, poll, or report the backgrounded work as complete until a later completion notification is added to the conversation.")
	payload, err := json.Marshal(map[string]string{"text": strings.Join(note, "\n")})
	if err != nil {
		return err
	}
	inbox := promptInbox{writer: runtime.writer, wake: runtime.wake}
	item := session.InboxItem{ID: id.Ascending(id.Message), SessionID: sessionID, Type: "synthetic", Delivery: inboxSteer,
		Time: session.InboxTime{Created: time.Now().UnixMilli()}, Payload: payload}
	jobs := make([]session.V2ShellJob, 0, len(blocking))
	for _, shell := range blocking {
		jobs = append(jobs, shell.job.record(shell.info))
	}
	seq, err := runtime.writer.sessions.BackgroundV2Jobs(ctx, jobs, scripts, item)
	if err != nil {
		return err
	}
	inbox.publishAdmission(inbox.sessionDirectory(row), item, seq)
	inbox.resumeSynthetic(row)
	for _, shell := range blocking {
		runtime.watchToolShell(shell.job, "")
		shell.job.stopWait()
	}
	for _, id := range scripts {
		runtime.codeModeJobs.publishDetach(runtime.codeModeJobs.active[id], inbox.sessionDirectory(row))
	}
	return nil
}

func (runtime *promptRuntime) finishShellObservation(ctx context.Context, job *toolShellJob, timedOut bool) (backgrounded, cancelled bool, err error) {
	defer runtime.writer.lockMutations()()
	if job.backgrounded {
		return true, false, nil
	}
	id := job.process.Info().ID
	if timedOut && job.cancelledAt == 0 && runtime.shellJobs[id] == job {
		if err := runtime.detachToolShell(ctx, job); err != nil {
			return false, false, err
		}
		return true, false, nil
	}
	delete(runtime.shellJobs, id)
	return false, job.cancelledAt != 0, nil
}

func (job *toolShellJob) record(info v2shell.Info) session.V2ShellJob {
	owner := currentListenerOwner()
	return session.V2ShellJob{
		ShellID: info.ID, SessionID: job.owner.ID, ReceiptID: job.process.NotificationID(),
		Command: info.Command, Created: info.Time.Started, OwnerPID: owner.pid, OwnerStart: owner.started,
	}
}

func (runtime *promptRuntime) detachToolShell(ctx context.Context, job *toolShellJob) error {
	info := job.process.Info()
	if _, err := runtime.writer.sessions.TrackV2ShellJobs(ctx, []session.V2ShellJob{job.record(info)}, nil); err != nil {
		delete(runtime.shellJobs, info.ID)
		job.process.Stop()
		return err
	}
	runtime.watchToolShell(job, job.directory)
	return nil
}

// watchToolShell runs under the session mutation lock.
func (runtime *promptRuntime) watchToolShell(job *toolShellJob, directory string) {
	job.backgrounded = true
	process := job.process
	shellID := process.Info().ID
	ctx, cancel := context.WithTimeout(runtime.parent, 2*time.Second)
	if err := process.Background(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("retain background shell for handoff", "session", job.owner.ID, "shell", shellID, "error", err)
	}
	cancel()
	if info := job.info(); info.Status == "running" {
		runtime.publishJob(info, directory)
	}
	done := make(chan struct{})
	runtime.mu.Lock()
	runtime.workers[done] = struct{}{}
	runtime.mu.Unlock()
	go func() {
		defer func() {
			defer runtime.writer.lockMutations()()
			delete(runtime.shellJobs, shellID)
			runtime.mu.Lock()
			delete(runtime.workers, done)
			close(done)
			runtime.mu.Unlock()
		}()
		if err := runtime.completeToolShell(runtime.parent, job, true); err != nil && !errors.Is(err, session.ErrNotFound) && !errors.Is(err, context.Canceled) {
			slog.Error("record background shell result", "session", job.owner.ID, "shell", shellID, "error", err)
		}
	}()
}

func (runtime *promptRuntime) completeToolShell(ctx context.Context, job *toolShellJob, resume bool) error {
	owner, process := job.owner, job.process
	info, err := process.Wait(ctx)
	if err != nil && (info.LostReason == "" || ctx.Err() != nil) {
		return err
	}
	var text string
	var truncated bool
	if info.Status != v2shell.Killed || info.LostReason != "" {
		text, truncated, err = process.CaptureOutput(shellToolOutputLimit, shellNotificationLines)
		if err != nil {
			text, truncated = "Shell command output is no longer available.", false
		}
	}
	payload, err := shellNotification(info, text, truncated, info.ID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	defer runtime.writer.lockMutations()()
	row, err := runtime.writer.sessions.GetV2(ctx, owner.ID)
	if err != nil {
		return err
	}
	if row.Slug != owner.Slug || row.Time.Created != owner.Time.Created {
		return session.ErrNotFound
	}
	inbox := promptInbox{writer: runtime.writer, wake: runtime.wake}
	item := session.InboxItem{ID: process.NotificationID(), SessionID: row.ID, Type: "synthetic", Delivery: inboxSteer, Payload: payload}
	if job.cancelledAt == 0 {
		runtime.publishJob(job.info(), job.directory)
	}
	_, err = inbox.persistSyntheticLocked(ctx, row, item, resume)
	if err == nil {
		delete(runtime.shellJobs, info.ID)
	}
	return err
}
