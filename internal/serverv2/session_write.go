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
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type sessionWriter struct {
	cwd             string
	version         string
	projects        *project.Catalog
	sessions        *session.Store
	config          *configRoutes
	events          *eventFeed
	mutations       *sync.Mutex
	removeRuns      func(string)
	removeDecisions func(string, string)
	removeTerminals func([]string)
	revokeBrowser   func(string)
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
	created, err := writer.createSession(r.Context(), payload)
	writeSessionWriteResult(w, r, created, err)
}

func (writer sessionWriter) createSession(ctx context.Context, payload createPayload) (session.ReadRow, error) {
	defer writer.lockMutations()()

	sessionID := id.Descending(id.Session)
	if payload.ID != nil {
		sessionID = *payload.ID
		if existing, err := writer.sessions.GetV2(ctx, sessionID); !errors.Is(err, session.ErrNotFound) {
			return existing, err
		}
	}
	directory := normalizeRequestedDirectory(writer.requestedDirectory(payload.Location))
	native := &session.NativeFields{Metadata: payload.Metadata, Permissions: payload.Permissions}
	var parentID string
	if payload.ParentID != nil {
		parentID = *payload.ParentID
		parent, err := writer.sessions.GetV2(ctx, parentID)
		if errors.Is(err, session.ErrNotFound) {
			if payload.ID != nil {
				if existing, retryErr := writer.sessions.GetV2(ctx, sessionID); !errors.Is(retryErr, session.ErrNotFound) {
					return existing, retryErr
				}
			}
			return session.ReadRow{}, &session.NativeParentNotFoundError{ID: parentID}
		}
		if err != nil {
			return session.ReadRow{}, err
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
	row, found, err := writer.sessionAt(ctx, sessionID, parentID, directory, native, nil)
	if err != nil {
		return session.ReadRow{}, err
	}
	setSessionWriteFields(&row, payload.Title, payload.Agent, payload.Model)
	now := time.Now().UnixMilli()
	row.Time = session.Time{Created: now, Updated: now}
	created, inserted, err := writer.sessions.CreateV2At(ctx, row, writer.projects, found)
	if err == nil && inserted {
		writer.publishSessionCreated(created)
	}
	return created, err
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
	imported, err := writer.importPayload(r.Context(), payload, nil)
	writeSessionWriteResult(w, r, imported, err)
}

func (writer sessionWriter) importPayload(ctx context.Context, payload importPayload, step *v1ExportStep) (session.ReadRow, error) {
	info := payload.Info
	var parentID string
	if info.ParentID != nil {
		parentID = *info.ParentID
	}
	messages, err := settledTranscript(payload.Messages)
	if err != nil {
		return session.ReadRow{}, err
	}
	if step == nil {
		if err := writer.sessions.CheckImport(ctx, info.ID, parentID, messages); err != nil {
			return session.ReadRow{}, err
		}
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
	var cache *sessionProjectCache
	if step != nil {
		cache = step.location
		if payload.Location == nil {
			payload.Location = &info.Location
		}
	}
	row, found, err := writer.sessionAt(ctx, info.ID, parentID, writer.requestedDirectory(payload.Location), fields, cache)
	if err != nil {
		return session.ReadRow{}, err
	}
	setSessionWriteFields(&row, info.Title, info.Agent, info.Model)
	row.Cost, row.Tokens = info.Cost, info.Tokens
	row.Time.Updated = time.Now().UnixMilli()
	if step != nil {
		row.Time.Updated = int64(info.Time.Updated)
	}
	defer writer.lockMutations()()
	var imported session.ReadRow
	if step != nil {
		imported, err = writer.sessions.ImportV1Export(ctx, row, messages, writer.projects, found, step.checkpoint, step.nextOffset)
	} else {
		imported, err = writer.sessions.ImportV2At(writer.mediaContext(ctx, row.Directory), row, messages, writer.projects, found)
	}
	if err == nil {
		writer.publishSessionCreated(imported)
	}
	return imported, err
}

// Keep each commit and its publication in order, including writes to a child
// while a concurrent delete may cover the whole session family.
func (writer sessionWriter) lockMutations() func() {
	writer.mutations.Lock()
	return writer.mutations.Unlock
}

type sessionCreated struct {
	SessionID   string          `json:"sessionID"`
	Slug        string          `json:"slug"`
	Version     string          `json:"version"`
	ProjectID   string          `json:"projectID"`
	ParentID    string          `json:"parentID,omitempty"`
	Location    sessionLocation `json:"location"`
	Subpath     string          `json:"subpath"`
	Title       *string         `json:"title,omitempty"`
	Agent       *string         `json:"agent,omitempty"`
	Model       *writeModel     `json:"model,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	Permissions json.RawMessage `json:"permissions,omitempty"`
}

func (writer sessionWriter) publishSessionCreated(row session.ReadRow) {
	info := nativeSession(row)
	data := sessionCreated{
		SessionID: row.ID, Slug: row.Slug, Version: writer.version, ProjectID: row.ProjectID, ParentID: row.ParentID,
		Location: info.Location, Subpath: row.Path, Title: info.Title, Agent: info.Agent,
		Metadata: info.Metadata, Permissions: info.Permissions,
	}
	if row.HasModel {
		data.Model = &writeModel{ID: row.ModelID, ProviderID: row.ProviderID, Variant: row.Native.Variant}
	}
	writer.events.publishSession("session.created", 0, 1, row.Directory, data, row.ID, row.Time.Updated)
}

func (writer sessionWriter) publishSessionUsage(ctx context.Context, sessionID string) {
	row, err := writer.sessions.GetV2(ctx, sessionID)
	if err == nil {
		writer.events.publishVolatile("session.usage.updated", "", map[string]any{
			"sessionID": row.ID, "cost": row.Cost, "tokens": row.Tokens,
		})
	}
}

func (writer sessionWriter) requestedDirectory(location *sessionLocation) string {
	if location != nil {
		return location.Directory
	}
	return writer.cwd
}

// Bulk imports commonly run through several consecutive sessions in one checkout.
type sessionProjectCache struct {
	directory string
	project   locationProject
}

func (writer sessionWriter) sessionAt(ctx context.Context, sessionID, parentID, directory string,
	fields *session.NativeFields, cache *sessionProjectCache,
) (session.ReadRow, project.Discovered, error) {
	lookup := directory
	if lookup == "" {
		lookup = writer.cwd
	}
	if !filepath.IsAbs(lookup) {
		return session.ReadRow{}, project.Discovered{}, fmt.Errorf("session location is not absolute: %q", directory)
	}
	var location locationProject
	if cache != nil && cache.directory == lookup {
		location = cache.project
	} else {
		location = resolveSessionProject(ctx, lookup)
		if cache != nil {
			*cache = sessionProjectCache{directory: lookup, project: location}
		}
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

func resolveSessionProject(ctx context.Context, lookup string) locationProject {
	canonical := worktree.Resolve(lookup)
	if info, err := os.Stat(canonical); err == nil && !info.IsDir() {
		return locationProject{ID: locationID("", canonical), Directory: canonical, Canonical: canonical}
	}
	if cached := cachedLiveLocationProject(ctx, lookup); cached != nil {
		return *cached
	}
	return resolveLocationProject(ctx, canonical)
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
	return acceptBodyType(w, r, "application/json")
}

func acceptBodyType(w http.ResponseWriter, r *http.Request, expected string) bool {
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	media, _, err := mime.ParseMediaType(contentType)
	if err == nil && media == expected {
		return true
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusUnsupportedMediaType)
	_, _ = w.Write([]byte("Unsupported content-type: " + strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])))
	return false
}
