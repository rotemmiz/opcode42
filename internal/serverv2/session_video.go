package serverv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/blob"
	"github.com/rotemmiz/opcode42/internal/engine/provider/video"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

const videoToolName = "generate_video"

// The attachment is the durable job-list entry and completion outbox for a
// session video. Clearing it leaves the standalone video record and its blobs.
type videoAttachment struct {
	Title        string           `json:"title"`
	ReceiptID    string           `json:"receiptID"`
	Path         string           `json:"path"`
	Requested    string           `json:"requested,omitempty"`
	ProjectRoot  string           `json:"projectRoot"`
	SessionSlug  string           `json:"sessionSlug"`
	SessionStart int64            `json:"sessionStart"`
	Agent        string           `json:"agent"`
	Permission   permissionSource `json:"permission"`
	Cancelled    *int64           `json:"cancelled,omitempty"`
}

func siblingVideoPath(path string, index int) string {
	if index == 0 {
		return path
	}
	ext := filepath.Ext(path)
	return fmt.Sprintf("%s-%d%s", strings.TrimSuffix(path, ext), index, ext)
}

func (job pendingVideo) blobOptions(index int) blob.WriteOptions {
	if job.sessionID == "" {
		return blob.WriteOptions{}
	}
	options := blob.WriteOptions{SessionID: &job.sessionID}
	if job.attachment != nil && job.attachment.Requested != "" {
		name := filepath.Base(siblingVideoPath(job.attachment.Path, index))
		options.Name = &name
	}
	return options
}

func (job pendingVideo) info() jobInfo {
	attachment := job.attachment
	info := jobInfo{
		Kind: "video", ID: job.id, SessionID: job.sessionID, Status: "running",
		Title: attachment.Title, Path: attachment.Path, Time: v2shell.Times{Started: job.created},
	}
	if attachment.Cancelled != nil {
		info.Status, info.Time.Completed = "cancelled", attachment.Cancelled
	}
	return info
}

func (runtime *videoRuntime) sessionJobs(ctx context.Context) ([]jobInfo, error) {
	rows, err := runtime.db.QueryContext(ctx, videoJobSelect+`
		WHERE s.attachment IS NOT NULL AND EXISTS (SELECT 1 FROM session WHERE session.id = s.session_id)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []jobInfo
	for rows.Next() {
		job, err := scanVideoJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job.info())
	}
	return jobs, rows.Err()
}

// cancelSessionVideo records the stop before reporting it. Missing and already
// delivered jobs are idempotent, as are repeated cancellation requests.
func (runtime *videoRuntime) cancelSessionVideo(ctx context.Context, jobID string) error {
	now := time.Now().UnixMilli()
	tx, err := runtime.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	changed, err := tx.ExecContext(ctx, `
		UPDATE video_v2_session SET attachment = json_set(attachment, '$.cancelled', ?)
		WHERE video_id = ? AND attachment IS NOT NULL AND json_extract(attachment, '$.cancelled') IS NULL`, now, jobID)
	if err != nil {
		return err
	}
	if count, err := changed.RowsAffected(); err != nil || count == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE video_v2 SET reason = 'cancelled', error = 'The video generation was cancelled', finished = ?
		WHERE id = ? AND finished IS NULL`, now, jobID); err != nil {
		return err
	}
	job, err := scanVideoJob(tx.QueryRowContext(ctx, videoJobSelect+" WHERE v.id = ?", jobID))
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	runtime.prompts.publishJob(job.info(), "")
	return nil
}

func (runtime *videoRuntime) deliverSessionVideo(ctx context.Context, job pendingVideo) {
	if err := runtime.admitVideoNotice(ctx, job); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "deliver session video result", "job", job.id, "error", err)
	}
}

func (runtime *videoRuntime) admitVideoNotice(ctx context.Context, job pendingVideo) error {
	attachment := job.attachment
	prompts := runtime.prompts
	sessions := prompts.writer.sessions
	owner, err := sessions.GetV2(ctx, job.sessionID)
	if errors.Is(err, session.ErrNotFound) || (err == nil && (owner.Slug != attachment.SessionSlug || owner.Time.Created != attachment.SessionStart)) {
		return runtime.clearVideoAttachment(ctx, job.id)
	}
	if err != nil {
		return err
	}
	inbox := promptInbox{writer: prompts.writer, wake: prompts.wake}
	item := session.InboxItem{ID: attachment.ReceiptID, SessionID: job.sessionID, Type: "synthetic", Delivery: inboxSteer}
	if _, pending, found, err := sessions.FindInboxReceiptV2(ctx, item); err != nil || found {
		if err != nil {
			return err
		}
		if pending {
			inbox.resumeSynthetic(owner)
		}
		return runtime.clearVideoAttachment(ctx, job.id)
	}

	body, status, err := runtime.videoNotice(ctx, owner, job)
	if err != nil {
		return err
	}
	jobText := fmt.Sprintf("<background-result kind=\"video\" id=\"%s\" state=\"%s\">\n%s\n</background-result>", job.id, status, body)
	item.Payload, err = json.Marshal(map[string]any{
		"description": "Video generation", "text": jobText,
		"metadata": map[string]string{"source": videoToolName, "jobID": job.id, "state": status, "path": attachment.Path},
	})
	if err != nil {
		return err
	}
	defer prompts.writer.lockMutations()()
	if err := runtime.checkVideoAttachment(ctx, job.id, attachment.Cancelled != nil); err != nil {
		return err
	}
	if status != "cancelled" {
		info := job.info()
		now := time.Now().UnixMilli()
		info.Status, info.Time.Completed = status, &now
		prompts.publishJob(info, job.location)
	}
	if _, err := inbox.persistSyntheticLocked(ctx, owner, item, true); err != nil {
		return err
	}
	return runtime.clearVideoAttachment(ctx, job.id)
}

func (runtime *videoRuntime) videoNotice(ctx context.Context, owner session.ReadRow, job pendingVideo) (body, status string, err error) {
	if job.attachment.Cancelled != nil {
		if client, err := runtime.provider.ResolveVideo(ctx, job.location, job.model); err == nil {
			timeout, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = client.Cancel(timeout, job.token)
			cancel()
		}
		return fmt.Sprintf("Video request for %s was cancelled.", job.attachment.Path), "cancelled", nil
	}
	result, err := runtime.readVideo(ctx, job.id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		err = errors.New("video result not found")
	case err != nil:
		return "", "", err
	case result.Status != video.Completed:
		err = errors.New(result.Error)
	default:
		var paths []string
		paths, err = runtime.saveSessionVideos(ctx, owner, job, result.Blobs)
		if err == nil {
			if len(paths) == 1 {
				return fmt.Sprintf("Video request finished. Saved video: %s.", paths[0]), "completed", nil
			}
			return fmt.Sprintf("Video request finished. Saved %d videos: %s.", len(paths), strings.Join(paths, ", ")), "completed", nil
		}
	}
	if ctx.Err() != nil || errors.Is(err, errVideoAttachmentChanged) {
		return "", "", err
	}
	return fmt.Sprintf("Video request failed for %s: %v", job.attachment.Path, err), "error", nil
}

var errVideoAttachmentChanged = errors.New("video attachment changed")

func (runtime *videoRuntime) checkVideoAttachment(ctx context.Context, jobID string, cancelled bool) error {
	var stored bool
	err := runtime.db.QueryRowContext(ctx, `
		SELECT json_extract(s.attachment, '$.cancelled') IS NOT NULL
		FROM video_v2_session s JOIN session ON session.id = s.session_id
		WHERE s.video_id = ? AND s.attachment IS NOT NULL
		AND session.slug = json_extract(s.attachment, '$.sessionSlug')
		AND session.time_created = json_extract(s.attachment, '$.sessionStart')
		AND EXISTS (SELECT 1 FROM video_v2_leader WHERE owner = ? AND expires > ?)`,
		jobID, runtime.owner, time.Now().UnixMilli()).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && stored != cancelled) {
		return errVideoAttachmentChanged
	}
	return err
}

func (runtime *videoRuntime) clearVideoAttachment(ctx context.Context, jobID string) error {
	_, err := runtime.db.ExecContext(ctx, "UPDATE video_v2_session SET attachment = NULL WHERE video_id = ?", jobID)
	return err
}

func (runtime *videoRuntime) saveSessionVideos(ctx context.Context, owner session.ReadRow, job pendingVideo, items []blob.Info) ([]string, error) {
	paths := make([]string, 0, len(items))
	for index, item := range items {
		path := siblingVideoPath(job.attachment.Path, index)
		if err := runtime.saveSessionVideo(ctx, owner, job, item, path, index); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func (runtime *videoRuntime) saveSessionVideo(ctx context.Context, owner session.ReadRow, job pendingVideo, item blob.Info, path string, index int) error {
	target := job.attachment
	requested := path
	if target.Requested != "" {
		requested = siblingVideoPath(target.Requested, index)
		resolved, err := shellPermissionPath("", requested)
		if err != nil || resolved != path {
			return errors.New("video output path changed after authorization")
		}
	}
	root, name, err := openWriteParent(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	before, err := readWritePreimage(root, name)
	if err != nil {
		return err
	}
	if target.Requested != "" {
		resource, external := filePermissionPaths(job.location, target.ProjectRoot, path)
		tools := runtime.prompts.tools
		permission := func(action, resource string, approve bool) error {
			save := []string{resource}
			input := permissionInput{Action: action, Resources: save, Save: &save, Source: &target.Permission, Agent: &target.Agent}
			if approve {
				return tools.authorizeWrite(ctx, job.sessionID, input)
			}
			decision, _, _, err := tools.permissions.evaluate(ctx, owner, input)
			if err == nil && decision.Effect == permissionDeny {
				return shellToolFault("Write permission denied")
			}
			return err
		}
		if external != "" {
			if err := permission("external_directory", external, false); err != nil {
				return err
			}
		}
		if err := permission("edit", resource, index > 0 && before.info != nil); err != nil {
			return err
		}
	}
	file, err := runtime.blobs.OpenContent(item)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return installFile(root, name, file, before, true, func() error {
		resolved, err := shellPermissionPath("", requested)
		if err != nil || resolved != path || !writeRootUnchanged(root) {
			return errors.New("video output path changed after authorization")
		}
		return runtime.checkVideoAttachment(ctx, job.id, false)
	})
}
