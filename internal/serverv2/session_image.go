package serverv2

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/provider/imagegen"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

const imageJobColumns = "id, session_id, receipt_id, title, path, model, owner_pid, owner_start, started, status, completed, notice"

type imageJob struct {
	info      jobInfo
	receipt   string
	directory string
	owner     listenerOwner
	notice    string
}

type imageRuntime struct {
	provider *v2provider.Resolver
	db       *storage.DB
	prompts  *promptRuntime
	// The prompt mutex protects the running workers and their cancellation handles.
	active map[string]context.CancelFunc
}

func scanImageJob(row interface{ Scan(...any) error }) (imageJob, error) {
	job := imageJob{info: jobInfo{Kind: "image"}}
	err := row.Scan(&job.info.ID, &job.info.SessionID, &job.receipt, &job.info.Title, &job.info.Path, &job.info.Model,
		&job.owner.pid, &job.owner.started, &job.info.Time.Started, &job.info.Status, &job.info.Time.Completed, &job.notice)
	return job, err
}

func (runtime *imageRuntime) jobs(ctx context.Context) ([]imageJob, error) {
	rows, err := runtime.db.QueryContext(ctx, "SELECT "+imageJobColumns+" FROM session_v2_image_job")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []imageJob
	for rows.Next() {
		job, err := scanImageJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (runtime *imageRuntime) launch(ctx context.Context, turn promptExecution, job imageJob, target imageTarget,
	client imagegen.Client, input imagegen.Input,
) error {
	defer runtime.prompts.writer.lockMutations()()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !turn.current() {
		return session.ErrNotFound
	}
	_, err := runtime.db.ExecContext(ctx, `
		INSERT INTO session_v2_image_job (id, session_id, receipt_id, title, path, model, owner_pid, owner_start, started)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, job.info.ID, job.info.SessionID, job.receipt,
		job.info.Title, job.info.Path, job.info.Model, job.owner.pid, job.owner.started, job.info.Time.Started)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(runtime.prompts.parent, 30*time.Minute)
	done := runtime.prompts.trackWorker()
	runtime.prompts.mu.Lock()
	runtime.active[job.info.ID] = cancel
	runtime.prompts.mu.Unlock()
	runtime.prompts.publishJob(job.info, job.directory)
	go func() {
		defer done()
		defer func() {
			cancel()
			runtime.prompts.mu.Lock()
			defer runtime.prompts.mu.Unlock()
			delete(runtime.active, job.info.ID)
		}()
		runtime.run(ctx, job, target, client, input)
	}()
	return nil
}

func (runtime *imageRuntime) run(ctx context.Context, job imageJob, target imageTarget, client imagegen.Client, input imagegen.Input) {
	generated, err := retryProvider(ctx, retryStateless, func() (imagegen.Generation, error) {
		return client.Generate(ctx, input)
	})
	var data []byte
	if err == nil {
		data, err = client.FirstImage(ctx, generated)
	}
	var save func() error
	var closeFile func()
	if err == nil {
		target.path = job.info.Path + imageExtension(data)
		save, closeFile, err = runtime.prompts.tools.prepareImageSave(ctx, job.info.SessionID, job.directory, target, data)
		if closeFile != nil {
			defer closeFile()
		}
	}
	if runtime.prompts.parent.Err() != nil || errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = errors.New("image generation timed out after 30 minutes")
	}
	writeCtx, cancel := context.WithTimeout(runtime.prompts.parent, 10*time.Second)
	defer cancel()
	if err := runtime.finish(writeCtx, job, target.path, save, err); err != nil && writeCtx.Err() == nil {
		slog.WarnContext(writeCtx, "finish session image", "job", job.info.ID, "error", err)
	}
}

// Reserve settlement before installing the file so another listener cannot
// accept a cancellation while the image is being saved.
func (runtime *imageRuntime) finish(ctx context.Context, job imageJob, path string, save func() error, outcome error) error {
	tx, err := runtime.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	changed, err := tx.ExecContext(ctx, `
		UPDATE session_v2_image_job SET completed = ? WHERE id = ? AND status = 'running'`, now, job.info.ID)
	if err != nil {
		return err
	}
	if count, err := changed.RowsAffected(); err != nil || count == 0 {
		return err
	}
	if outcome == nil {
		outcome = save()
	}
	job.info.Status, job.info.Time.Completed = "completed", &now
	job.notice = fmt.Sprintf("Image request finished. Saved image: %s (%s).\nUse the read tool on this path to view the image.", path, job.info.Model)
	if outcome != nil {
		job.info.Status = "error"
		job.notice = fmt.Sprintf("Image request failed for %s: %v", job.info.Path, outcome)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE session_v2_image_job SET status = ?, notice = ? WHERE id = ?",
		job.info.Status, job.notice, job.info.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	runtime.prompts.publishJob(job.info, "")
	return runtime.deliver(ctx, job)
}

func (runtime *imageRuntime) cancel(ctx context.Context, jobID string) error {
	job, err := runtime.recordCancellation(ctx, jobID, "was cancelled.")
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	runtime.prompts.mu.Lock()
	if cancel := runtime.active[jobID]; cancel != nil {
		cancel()
	}
	runtime.prompts.mu.Unlock()
	runtime.prompts.publishJob(job.info, "")
	runtime.prompts.signalJobReconcile()
	return nil
}

func (runtime *imageRuntime) recordCancellation(ctx context.Context, id, reason string) (imageJob, error) {
	return scanImageJob(runtime.db.QueryRowContext(ctx, `
		UPDATE session_v2_image_job SET status = 'cancelled', completed = ?,
			notice = 'Image request for ' || path || ' ' || ?
		WHERE id = ? AND status = 'running' RETURNING `+imageJobColumns, time.Now().UnixMilli(), reason, id))
}

func (runtime *imageRuntime) deliver(ctx context.Context, job imageJob) error {
	defer runtime.prompts.writer.lockMutations()()
	var pending bool
	if err := runtime.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM session_v2_image_job WHERE id = ?)",
		job.info.ID).Scan(&pending); err != nil || !pending {
		return err
	}
	if err := runtime.prompts.deliverJobNotice(ctx, job.info, job.receipt, "Image generation", imageToolName, job.notice); err != nil {
		return err
	}
	_, err := runtime.db.ExecContext(ctx, "DELETE FROM session_v2_image_job WHERE id = ?", job.info.ID)
	return err
}

func (runtime *imageRuntime) reconcile(ctx context.Context) error {
	unlock := runtime.prompts.writer.lockMutations()
	runtime.prompts.mu.Lock()
	active := maps.Clone(runtime.active)
	runtime.prompts.mu.Unlock()
	jobs, err := runtime.jobs(ctx)
	unlock()
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.info.Status == "running" && active[job.info.ID] != nil {
			delete(active, job.info.ID)
			continue
		}
		if job.owner != currentListenerOwner() && job.owner.alive() {
			continue
		}
		if job.info.Status == "running" {
			reason := "was cancelled because the server restarted."
			if job.owner == currentListenerOwner() {
				reason = "was interrupted before its result could be saved."
			}
			job, err = runtime.recordCancellation(ctx, job.info.ID, reason)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
		}
		if cancel := active[job.info.ID]; cancel != nil {
			cancel()
			delete(active, job.info.ID)
		}
		if err := runtime.deliver(ctx, job); err != nil {
			return err
		}
	}
	for _, cancel := range active {
		cancel()
	}
	return nil
}
