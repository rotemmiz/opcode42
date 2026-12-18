package serverv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/blob"
	"github.com/rotemmiz/opcode42/internal/engine/provider/video"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
)

const videoIDPattern = `^video_[0-9a-f]{12}[0-9A-Za-z]{14}$`

var videoID = regexp.MustCompile(videoIDPattern)

type videoResponse struct {
	ID     string      `json:"id"`
	Status video.State `json:"status"`
	Reason video.State `json:"reason,omitempty"`
	Error  string      `json:"error,omitempty"`
	Blobs  []blob.Info `json:"blobs,omitempty"`
}

func (runtime *videoRuntime) create(w http.ResponseWriter, r *http.Request) {
	if !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "generateVideo")
	if !ok {
		return
	}
	var input struct {
		Model session.V2ModelRef `json:"model"`
		video.Input
	}
	if invalid := decodeSessionWritePayload(value, &input); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	client, err := runtime.provider.ResolveVideo(r.Context(), "", input.Model)
	if err != nil {
		writeGenerationModelError(w, r, &input.Model, err)
		return
	}
	token, err := runtime.submitVideo(client, input.Input)
	if err != nil {
		var invalid video.InvalidInput
		if errors.As(err, &invalid) {
			writeGenerationInputError(w, "", err.Error())
		} else {
			writeGenerationProviderError(w, input.Model.ProviderID, err)
		}
		return
	}

	job, err := runtime.recordVideo(input.Model, token, "", "", nil)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[videoResponse]{Data: videoResponse{ID: job.id, Status: video.Running}})
}

func (runtime *videoRuntime) submitVideo(client video.Client, input video.Input) (string, error) {
	// A disconnected client cannot interrupt a paid submission.
	ctx, cancel := context.WithTimeout(runtime.ctx, providerVideoTimeout)
	defer cancel()
	return client.Submit(ctx, input)
}

func (runtime *videoRuntime) recordVideo(model session.V2ModelRef, token, location, sessionID string, attachment *videoAttachment) (pendingVideo, error) {
	job := pendingVideo{
		id: id.Descending(id.Video), model: model, token: token, created: time.Now().UnixMilli(),
		location: location, sessionID: sessionID, attachment: attachment,
	}
	if attachment != nil && attachment.Path == "" {
		attachment.Path = filepath.Join(runtime.prompts.temporaryDir, "videos", sessionID, job.id+".mp4")
	}
	encodedModel, err := json.Marshal(model)
	if err != nil {
		return pendingVideo{}, err
	}
	var stored *string
	if attachment != nil {
		encoded, err := json.Marshal(attachment)
		if err != nil {
			return pendingVideo{}, err
		}
		value := string(encoded)
		stored = &value
	}
	// Once the provider replies, save its token even if shutdown has begun.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(runtime.ctx), 5*time.Second)
	defer cancel()
	tx, err := runtime.db.BeginTx(ctx, nil)
	if err != nil {
		return pendingVideo{}, err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "INSERT INTO video_v2 (id, model, remote_id, created) VALUES (?, ?, ?, ?)",
		job.id, string(encodedModel), token, job.created)
	if err != nil {
		return pendingVideo{}, err
	}
	if stored != nil {
		_, err = tx.ExecContext(ctx, "INSERT INTO video_v2_session (video_id, session_id, location, attachment) VALUES (?, ?, ?, ?)",
			job.id, sessionID, location, *stored)
		if err != nil {
			return pendingVideo{}, err
		}
	}
	err = tx.Commit()
	return job, err
}

func (runtime *videoRuntime) get(w http.ResponseWriter, r *http.Request) {
	jobID, err := url.PathUnescape(chi.URLParam(r, "id"))
	if err != nil || !utf8.ValidString(jobID) {
		notFound(w, r)
		return
	}
	if !videoID.MatchString(jobID) {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "id", "Expected a string matching the RegExp "+videoIDPattern))
		return
	}

	result, err := runtime.readVideo(r.Context(), jobID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeVideoNotFound(w, jobID)
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		writeJSON(w, http.StatusOK, dataResponse[videoResponse]{Data: result})
	}
}

func (runtime *videoRuntime) readVideo(ctx context.Context, jobID string) (videoResponse, error) {
	var finished *int64
	var result videoResponse
	var ids []byte
	err := runtime.db.QueryRowContext(ctx, `
		SELECT finished, reason, error, blobs FROM video_v2
		WHERE id = ? AND COALESCE(finished, created + ?) > ?`,
		jobID, videoDeadline.Milliseconds(), time.Now().Add(-videoRetention).UnixMilli(),
	).Scan(&finished, &result.Reason, &result.Error, &ids)
	if err != nil {
		return result, err
	}
	result.ID = jobID
	switch {
	case finished == nil:
		result.Status = video.Running
	case result.Reason != "":
		result.Status = "error"
	default:
		result.Status = video.Completed
		var blobIDs []string
		if err := json.Unmarshal(ids, &blobIDs); err != nil {
			return result, err
		}
		for _, blobID := range blobIDs {
			item, err := runtime.blobs.Get(ctx, blobID)
			if errors.Is(err, blob.ErrNotFound) {
				continue
			}
			if err != nil {
				return result, err
			}
			result.Blobs = append(result.Blobs, item)
		}
		if len(result.Blobs) == 0 {
			return result, sql.ErrNoRows
		}
	}
	return result, nil
}

func writeVideoNotFound(w http.ResponseWriter, id string) {
	writeJSON(w, http.StatusNotFound, struct {
		apiError
		VideoID string `json:"videoID"`
	}{apiError{Tag: "VideoNotFoundError", Message: "Video not found: " + id}, id})
}
