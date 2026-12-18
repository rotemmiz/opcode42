package serverv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

const codeModeJobColumns = "id, session_id, owner_pid, owner_start, started, backgrounded, status, completed, notice"
const codeModeJobTitle = "Code Mode script"

type codeModeJob struct {
	info       jobInfo
	owner      listenerOwner
	background bool
	notice     string
}

type codeModeOutcome struct {
	content  []json.RawMessage
	metadata map[string]any
	text     string
	err      error
}

type codeModeRun struct {
	info     jobInfo
	owner    session.ReadRow
	ctx      context.Context
	cancel   context.CancelFunc
	detached chan struct{}
	done     chan struct{}
	outcome  codeModeOutcome
}

type codeModeJobs struct {
	db      *storage.DB
	prompts *promptRuntime
	// The session mutation lock protects runs and transitions to the background.
	active map[string]*codeModeRun
}

func scanCodeModeJob(row interface{ Scan(...any) error }) (codeModeJob, error) {
	job := codeModeJob{info: jobInfo{Kind: "codemode", Title: codeModeJobTitle}}
	err := row.Scan(&job.info.ID, &job.info.SessionID, &job.owner.pid, &job.owner.started, &job.info.Time.Started,
		&job.background, &job.info.Status, &job.info.Time.Completed, &job.notice)
	return job, err
}

func (jobs *codeModeJobs) list(ctx context.Context, filter string, arguments ...any) ([]codeModeJob, error) {
	rows, err := jobs.db.QueryContext(ctx, "SELECT "+codeModeJobColumns+" FROM session_v2_codemode_job WHERE "+filter, arguments...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []codeModeJob
	for rows.Next() {
		job, err := scanCodeModeJob(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, job)
	}
	return result, rows.Err()
}

func (jobs *codeModeJobs) start(ctx context.Context, turn promptExecution, background bool,
	execute func(context.Context, promptExecution) codeModeOutcome,
) (*codeModeRun, error) {
	defer jobs.prompts.writer.lockMutations()()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !turn.current() {
		return nil, session.ErrNotFound
	}
	info := jobInfo{ID: id.Ascending("cm"), Kind: "codemode", Title: codeModeJobTitle,
		SessionID: turn.row.ID, Status: "running", Time: v2shell.Times{Started: time.Now().UnixMilli()}}
	owner := currentListenerOwner()
	_, err := jobs.db.ExecContext(ctx, `
		INSERT INTO session_v2_codemode_job (id, session_id, owner_pid, owner_start, started, backgrounded)
		VALUES (?, ?, ?, ?, ?, ?)`, info.ID, info.SessionID, owner.pid, owner.started, info.Time.Started, background)
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(jobs.prompts.parent)
	run := &codeModeRun{info: info, owner: turn.row, ctx: lifetime, cancel: cancel, done: make(chan struct{}), detached: make(chan struct{})}
	jobs.active[info.ID] = run
	if background {
		jobs.publishDetach(run, turn.directory())
	}
	turn.codeRun = run
	stop := jobs.prompts.trackWorker()
	go func() {
		defer stop()
		defer cancel()
		jobs.finish(run, execute(lifetime, turn))
	}()
	return run, nil
}

func (jobs *codeModeJobs) current(run *codeModeRun) bool {
	if run.ctx.Err() != nil || jobs.active[run.info.ID] != run {
		return false
	}
	var live bool
	err := jobs.db.QueryRowContext(run.ctx, `
		SELECT EXISTS (
			SELECT 1 FROM session_v2_codemode_job j JOIN session s ON s.id = j.session_id
			WHERE j.id = ? AND j.status = 'running' AND s.directory = ? AND s.project_id = ?
		)`, run.info.ID, run.owner.Directory, run.owner.ProjectID).Scan(&live)
	return err == nil && live
}

func (run *codeModeRun) backgrounded() bool {
	select {
	case <-run.detached:
		return true
	default:
		return false
	}
}

func (jobs *codeModeJobs) detach(ctx context.Context, run *codeModeRun, directory string) error {
	defer jobs.prompts.writer.lockMutations()()
	if run.backgrounded() || jobs.active[run.info.ID] != run {
		return nil
	}
	changed, err := jobs.db.ExecContext(ctx, `
		UPDATE session_v2_codemode_job SET backgrounded = 1 WHERE id = ? AND status = 'running'`, run.info.ID)
	if err != nil {
		return err
	}
	if count, err := changed.RowsAffected(); err != nil || count == 0 {
		return err
	}
	jobs.publishDetach(run, directory)
	return nil
}

func (jobs *codeModeJobs) publishDetach(run *codeModeRun, directory string) {
	jobs.prompts.publishJob(run.info, directory)
	close(run.detached)
}

func (jobs *codeModeJobs) stopForeground(run *codeModeRun) {
	defer jobs.prompts.writer.lockMutations()()
	if !run.backgrounded() {
		run.cancel()
	}
}

func (jobs *codeModeJobs) finish(run *codeModeRun, outcome codeModeOutcome) {
	defer jobs.prompts.writer.lockMutations()()
	defer close(run.done)
	delete(jobs.active, run.info.ID)
	run.outcome = outcome
	if jobs.prompts.parent.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(jobs.prompts.parent, 5*time.Second)
	defer cancel()
	if !run.backgrounded() {
		if err := jobs.remove(ctx, run.info.ID); err != nil {
			slog.WarnContext(ctx, "clear foreground Code Mode job", "job", run.info.ID, "error", err)
		}
		return
	}
	if run.ctx.Err() != nil {
		return
	}
	status, text := "completed", outcome.text
	if outcome.err != nil {
		status, text = "error", outcome.err.Error()
	} else if outcome.metadata["error"] == true {
		status = "error"
	}
	job, err := jobs.settle(ctx, run.info.ID, status, text)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err == nil {
		jobs.prompts.publishJob(job.info, "")
		err = jobs.deliver(ctx, job)
	}
	if err != nil {
		slog.WarnContext(ctx, "finish Code Mode job", "job", run.info.ID, "error", err)
	}
}

func (jobs *codeModeJobs) settle(ctx context.Context, jobID, status, notice string) (codeModeJob, error) {
	return scanCodeModeJob(jobs.db.QueryRowContext(ctx, `
		UPDATE session_v2_codemode_job SET status = ?, completed = ?, notice = ?
		WHERE id = ? AND status = 'running' RETURNING `+codeModeJobColumns,
		status, time.Now().UnixMilli(), notice, jobID))
}

// cancel is called under the session mutation lock by the public job endpoint.
func (jobs *codeModeJobs) cancel(ctx context.Context, jobID string) error {
	job, err := jobs.settle(ctx, jobID, "cancelled", "")
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if run := jobs.active[jobID]; run != nil {
		run.cancel()
	}
	if job.background {
		jobs.prompts.publishJob(job.info, "")
	}
	return nil
}

func (jobs *codeModeJobs) removeSession(sessionID string) {
	for _, run := range jobs.active {
		if run.info.SessionID == sessionID {
			run.cancel()
		}
	}
}

func (jobs *codeModeJobs) remove(ctx context.Context, jobID string) error {
	_, err := jobs.db.ExecContext(ctx, "DELETE FROM session_v2_codemode_job WHERE id = ?", jobID)
	return err
}

func (jobs *codeModeJobs) deliver(ctx context.Context, job codeModeJob) error {
	receipt := "msg_" + strings.TrimPrefix(job.info.ID, "cm_")
	if err := jobs.prompts.deliverJobNotice(ctx, job.info, receipt, "Script", "codemode", job.notice); err != nil {
		return err
	}
	return jobs.remove(ctx, job.info.ID)
}

func (jobs *codeModeJobs) reconcile(ctx context.Context) error {
	defer jobs.prompts.writer.lockMutations()()
	owner := currentListenerOwner()
	rows, err := jobs.list(ctx, "status = 'running' OR notice <> '' OR owner_pid <> ? OR owner_start <> ?", owner.pid, owner.started)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(rows))
	alive := make(map[listenerOwner]bool)
	for _, job := range rows {
		id := job.info.ID
		seen[id] = true
		if run := jobs.active[id]; run != nil {
			if job.info.Status == "cancelled" {
				run.cancel()
			}
			continue
		}
		if job.owner != owner {
			live, checked := alive[job.owner]
			if !checked {
				live = job.owner.alive()
				alive[job.owner] = live
			}
			if live {
				continue
			}
		}
		if !job.background {
			if err := jobs.remove(ctx, id); err != nil {
				return err
			}
			continue
		}
		if job.info.Status == "running" {
			body := "Interrupted by server restart."
			if job.owner == owner {
				body = "Interrupted before the script result could be saved."
			}
			job, err = jobs.settle(ctx, id, "cancelled", body)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
		}
		if job.notice == "" && job.info.Status == "cancelled" {
			job.notice = "cancelled"
		}
		if err := jobs.deliver(ctx, job); err != nil {
			return err
		}
	}
	for id, run := range jobs.active {
		if !seen[id] {
			run.cancel()
		}
	}
	return nil
}
