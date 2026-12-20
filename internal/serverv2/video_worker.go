package serverv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/blob"
	"github.com/rotemmiz/opcode42/internal/engine/provider/video"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

const (
	videoInterval        = 5 * time.Second
	videoLease           = time.Minute
	videoDeadline        = 2 * time.Hour
	videoRetention       = 24 * time.Hour
	providerVideoTimeout = 5 * time.Minute
)

type videoRuntime struct {
	db       *storage.DB
	blobs    *blob.Store
	provider *v2provider.Resolver
	prompts  *promptRuntime

	ctx   context.Context
	stop  context.CancelFunc
	done  chan struct{}
	owner string
}

type pendingVideo struct {
	id         string
	model      session.V2ModelRef
	token      string
	created    int64
	sessionID  string
	location   string
	finished   *int64
	attachment *videoAttachment
}

const videoJobSelect = `
	SELECT v.id, v.model, v.remote_id, v.created, COALESCE(s.session_id, ''), COALESCE(s.location, ''), v.finished, s.attachment
	FROM video_v2 v LEFT JOIN video_v2_session s ON s.video_id = v.id`

func scanVideoJob(row interface{ Scan(...any) error }) (pendingVideo, error) {
	var job pendingVideo
	var model, attachment []byte
	if err := row.Scan(&job.id, &model, &job.token, &job.created, &job.sessionID, &job.location, &job.finished, &attachment); err != nil {
		return pendingVideo{}, err
	}
	if err := json.Unmarshal(model, &job.model); err != nil {
		return pendingVideo{}, err
	}
	if len(attachment) != 0 {
		if err := json.Unmarshal(attachment, &job.attachment); err != nil {
			return pendingVideo{}, err
		}
	}
	return job, nil
}

func (runtime *videoRuntime) start(parent context.Context) {
	runtime.ctx, runtime.stop = context.WithCancel(parent)
	runtime.done = make(chan struct{})
	runtime.owner = id.Ascending(id.Video)
	go runtime.run()
}

func (runtime *videoRuntime) close(ctx context.Context) error {
	if runtime == nil {
		return nil
	}
	runtime.stop()
	select {
	case <-runtime.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (runtime *videoRuntime) run() {
	ticker := time.NewTicker(videoInterval)
	defer ticker.Stop()
	defer close(runtime.done)

	var workers sync.WaitGroup
	var active sync.Map
	defer func() {
		workers.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = runtime.db.ExecContext(ctx, "DELETE FROM video_v2_leader WHERE owner = ?", runtime.owner)
	}()

	pruneAt := time.Time{}
	for runtime.ctx.Err() == nil {
		now := time.Now()
		pending, err := runtime.pending(now, !now.Before(pruneAt))
		if err != nil && runtime.ctx.Err() == nil {
			slog.WarnContext(runtime.ctx, "check V2 video jobs", "error", err)
		}
		if err == nil && !now.Before(pruneAt) {
			pruneAt = now.Add(time.Minute)
		}
		if len(pending) == 0 {
			active.Range(func(_, value any) bool {
				value.(context.CancelFunc)()
				return true
			})
		}
		for _, job := range pending {
			if _, exists := active.Load(job.id); exists {
				continue
			}
			ctx, cancel := context.WithCancel(runtime.ctx)
			active.Store(job.id, cancel)
			workers.Go(func() {
				defer active.Delete(job.id)
				defer cancel()
				runtime.poll(ctx, job)
			})
		}
		select {
		case <-runtime.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// pending lets one listener check jobs for a shared database. The lease
// expires after the owner stops, and a clean shutdown releases it immediately.
func (runtime *videoRuntime) pending(now time.Time, prune bool) ([]pendingVideo, error) {
	ctx := runtime.ctx
	if prune {
		_, err := runtime.db.ExecContext(ctx, `
			DELETE FROM video_v2 WHERE COALESCE(finished, created + ?) <= ?
			AND NOT EXISTS (SELECT 1 FROM video_v2_session WHERE video_id = video_v2.id AND attachment IS NOT NULL)`,
			videoDeadline.Milliseconds(), now.Add(-videoRetention).UnixMilli())
		if err != nil {
			return nil, err
		}
	}
	rows, err := runtime.db.QueryContext(ctx, videoJobSelect+" WHERE v.finished IS NULL OR s.attachment IS NOT NULL")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []pendingVideo
	for rows.Next() {
		job, err := scanVideoJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil || len(jobs) == 0 {
		return nil, err
	}
	claimed, err := runtime.db.ExecContext(ctx, `
		INSERT INTO video_v2_leader (singleton, owner, expires) VALUES (1, ?, ?)
		ON CONFLICT (singleton) DO UPDATE SET owner = excluded.owner, expires = excluded.expires
		WHERE video_v2_leader.owner = excluded.owner OR video_v2_leader.expires <= ?`,
		runtime.owner, now.Add(videoLease).UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	n, err := claimed.RowsAffected()
	if err != nil || n == 0 {
		return nil, err
	}
	return jobs, nil
}

func (runtime *videoRuntime) poll(parent context.Context, job pendingVideo) {
	ctx, cancel := context.WithTimeout(parent, providerVideoTimeout)
	defer cancel()
	// Reread after scheduling. Another poll may have finished the job or an API
	// request may have cancelled it since the worker selected it.
	current, err := scanVideoJob(runtime.db.QueryRowContext(ctx, videoJobSelect+" WHERE v.id = ?", job.id))
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			slog.WarnContext(ctx, "read queued video job", "job", job.id, "error", err)
		}
		return
	}
	job = current
	if job.finished != nil {
		if job.attachment != nil {
			runtime.deliverSessionVideo(ctx, job)
		}
		return
	}
	if time.Now().UnixMilli() >= job.created+videoDeadline.Milliseconds() {
		runtime.finish(parent, job.id, nil, "unknown", "The provider had no result 2h after submission")
		return
	}
	client, err := runtime.provider.ResolveVideo(ctx, job.location, job.model)
	if err != nil {
		return
	}
	state, err := client.Status(ctx, job.token)
	if err != nil || state == video.Running {
		return
	}
	if state != video.Completed {
		runtime.finish(parent, job.id, nil, state, "The provider reported the job as "+string(state))
		return
	}
	for attempt := range 3 {
		ids, err := runtime.download(ctx, client, job)
		if err == nil {
			runtime.finish(parent, job.id, ids, "", "")
			return
		}
		if ctx.Err() != nil {
			return
		}
		if attempt == 2 {
			runtime.finish(parent, job.id, nil, video.Failed, err.Error())
			return
		}
		timer := time.NewTimer(time.Second << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (runtime *videoRuntime) download(ctx context.Context, client video.Client, job pendingVideo) (ids []string, err error) {
	files, err := client.Result(ctx, job.token)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			runtime.discard(ids)
		}
	}()
	for index, file := range files {
		content, err := client.Open(ctx, file)
		if err != nil {
			return ids, err
		}
		item, err := runtime.blobs.Write(ctx, content, job.blobOptions(index))
		_ = content.Close()
		if err != nil {
			return ids, err
		}
		ids = append(ids, item.ID)
		if item.Bytes == 0 {
			return ids, errors.New("The provider returned an empty video") //nolint:staticcheck // Pinned public error text.
		}
	}
	return ids, nil
}

func (runtime *videoRuntime) finish(ctx context.Context, jobID string, ids []string, reason video.State, message string) {
	// Settle downloaded output even when a clean shutdown interrupts polling.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	stored, _ := json.Marshal(ids)
	now := time.Now().UnixMilli()
	result, err := runtime.db.ExecContext(ctx, `
		UPDATE video_v2 SET finished = ?, reason = ?, error = ?, blobs = ?
		WHERE id = ? AND finished IS NULL
		AND EXISTS (SELECT 1 FROM video_v2_leader WHERE owner = ? AND expires > ?)`,
		now, reason, message, string(stored), jobID, runtime.owner, now)
	if err == nil {
		var n int64
		n, err = result.RowsAffected()
		if err == nil && n != 0 {
			return
		}
	}
	runtime.discard(ids)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "settle V2 video job", "job", jobID, "error", err)
	}
}

func (runtime *videoRuntime) discard(ids []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, id := range ids {
		_ = runtime.blobs.Delete(ctx, id)
	}
}
