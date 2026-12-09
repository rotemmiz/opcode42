package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type sessionWriter struct {
	cwd      string
	projects *project.Catalog
	sessions *session.Store
}

func (writer sessionWriter) create(w http.ResponseWriter, r *http.Request) {
	if !acceptJSON(w, r) {
		return
	}
	payload, invalid := readCreatePayload(r)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	ctx := r.Context()
	sessionID := id.Descending(id.Session)
	if payload.ID != nil {
		sessionID = *payload.ID
		if writer.existingCreate(w, r, sessionID) {
			return
		}
	}
	directory := normalizeRequestedDirectory(writer.requestedDirectory(payload.Location))
	native := &session.NativeFields{Metadata: payload.Metadata, Permissions: payload.Permissions}
	var parentID string
	if payload.ParentID != nil {
		parentID = *payload.ParentID
		parent, err := writer.sessions.GetV2(ctx, parentID)
		if errors.Is(err, session.ErrNotFound) {
			if !writer.existingCreate(w, r, sessionID) {
				writeSessionNotFound(w, parentID)
			}
			return
		}
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		directory = parent.Directory
		if parent.Native != nil {
			if native.Metadata == nil {
				native.Metadata = parent.Native.Metadata
			}
			if native.Permissions == nil {
				native.Permissions = parent.Native.Permissions
			}
		}
	}
	row, found, err := writer.sessionAt(ctx, sessionID, parentID, directory, native)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	setSessionWriteFields(&row, payload.Title, payload.Agent, payload.Model)
	now := time.Now().UnixMilli()
	row.Time = session.Time{Created: now, Updated: now}
	created, err := writer.sessions.CreateV2At(ctx, row, writer.projects, found)
	writeSessionWriteResult(w, r, created, err)
}

func (writer sessionWriter) importSession(w http.ResponseWriter, r *http.Request) {
	if !acceptJSON(w, r) {
		return
	}
	payload, invalid, err := readImportPayload(r)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	ctx := r.Context()
	info := payload.Info
	var parentID string
	if info.ParentID != nil {
		parentID = *info.ParentID
	}
	messages, err := settledTranscript(payload.Messages)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if err := writer.sessions.CheckImport(ctx, info.ID, parentID, messages); err != nil {
		writeSessionWriteResult(w, r, session.ReadRow{}, err)
		return
	}
	fields := &session.NativeFields{
		Metadata: info.Metadata, Permissions: info.Permissions,
		Created: &info.Time.Created, Idle: info.Time.Idle, Archived: info.Time.Archived,
	}
	if info.Time.Idle != nil {
		fields.Busy = earlierEpoch(*info.Time.Idle, info.Time.Busy)
		fields.Viewed = earlierEpoch(*info.Time.Idle, info.Time.Viewed)
		fields.Outcome = info.Outcome
	}
	row, found, err := writer.sessionAt(ctx, info.ID, parentID, writer.requestedDirectory(payload.Location), fields)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	setSessionWriteFields(&row, info.Title, info.Agent, info.Model)
	row.Cost, row.Tokens = info.Cost, info.Tokens
	row.Time.Updated = time.Now().UnixMilli()
	imported, err := writer.sessions.ImportV2At(ctx, row, messages, writer.projects, found)
	writeSessionWriteResult(w, r, imported, err)
}

func (writer sessionWriter) requestedDirectory(location *sessionLocation) string {
	if location != nil {
		return location.Directory
	}
	return writer.cwd
}

func (writer sessionWriter) sessionAt(ctx context.Context, sessionID, parentID, directory string, fields *session.NativeFields) (session.ReadRow, project.Discovered, error) {
	lookup := directory
	if lookup == "" {
		lookup = writer.cwd
	}
	if !filepath.IsAbs(lookup) {
		return session.ReadRow{}, project.Discovered{}, fmt.Errorf("session location is not absolute: %q", directory)
	}
	canonical := worktree.Resolve(lookup)
	var location locationProject
	if info, err := os.Stat(canonical); err == nil && !info.IsDir() {
		location = locationProject{ID: locationID("", canonical), Directory: canonical, Canonical: canonical}
	} else {
		location = resolveLocationProject(ctx, canonical)
	}
	return session.ReadRow{
			Info: session.Info{
				ID: sessionID, ProjectID: location.ID, ParentID: parentID, Directory: directory,
				Path: worktree.RelPath(location.Directory, filepath.Clean(lookup)),
			},
			Native: fields,
		}, project.Discovered{
			ID: location.ID, Directory: location.Directory, Canonical: location.Canonical, VCS: location.VCS,
		}, nil
}

func setSessionWriteFields(row *session.ReadRow, title, agent *string, model *writeModel) {
	if title != nil {
		row.Title = *title
		row.Native.TitlePresent = true
	}
	if agent != nil {
		row.Agent = *agent
		row.HasAgent = true
	}
	if model != nil {
		row.ModelID, row.ProviderID = model.ID, model.ProviderID
		row.Native.Variant = model.Variant
		row.HasModel = true
	}
}

func (writer sessionWriter) existingCreate(w http.ResponseWriter, r *http.Request, sessionID string) bool {
	row, err := writer.sessions.GetV2(r.Context(), sessionID)
	if errors.Is(err, session.ErrNotFound) {
		return false
	}
	writeSessionWriteResult(w, r, row, err)
	return true
}

func writeSessionWriteResult(w http.ResponseWriter, r *http.Request, row session.ReadRow, err error) {
	var conflict *session.NativeConflictError
	var parent *session.NativeParentNotFoundError
	switch {
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, struct {
			apiError
			Resource string `json:"resource"`
		}{apiError{Tag: "ConflictError", Message: conflict.Message}, conflict.Resource})
	case errors.As(err, &parent):
		writeSessionNotFound(w, parent.ID)
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		writeSession(w, row)
	}
}

func settledTranscript(records []json.RawMessage) ([]json.RawMessage, error) {
	settled := make([]json.RawMessage, 0, len(records))
	for _, record := range records {
		var message struct {
			Type   string `json:"type"`
			Status string `json:"status"`
			Time   struct {
				Completed *float64 `json:"completed"`
			} `json:"time"`
		}
		if err := json.Unmarshal(record, &message); err != nil {
			return nil, fmt.Errorf("read validated transcript message: %w", err)
		}
		switch message.Type {
		case "assistant":
			if message.Time.Completed == nil {
				continue
			}
		case "shell", "compaction":
			if message.Status == "running" {
				continue
			}
		}
		settled = append(settled, record)
	}
	return settled, nil
}

func earlierEpoch(reference float64, event *float64) *float64 {
	if event == nil {
		return nil
	}
	earlier := min(reference, *event)
	return &earlier
}

func acceptJSON(w http.ResponseWriter, r *http.Request) bool {
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		return true
	}
	media, _, err := mime.ParseMediaType(contentType)
	if err == nil && media == "application/json" {
		return true
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusUnsupportedMediaType)
	_, _ = w.Write([]byte("Unsupported content-type: " + strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])))
	return false
}
