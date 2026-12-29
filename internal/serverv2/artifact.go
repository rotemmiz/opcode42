package serverv2

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
)

const artifactPathPrefix = "/api/experimental/artifacts"

type artifactRoutes struct {
	db       *storage.DB
	writer   sessionWriter
	console  *oauthCredentials
	plugins  *pluginRoutes
	remoteMu sync.Mutex
}

type artifactInfo struct {
	ID        string  `json:"id"`
	Provider  string  `json:"provider"`
	SessionID *string `json:"sessionID,omitempty"`
	Title     string  `json:"title"`
	Entry     string  `json:"entry"`
	URL       string  `json:"url"`
	Time      struct {
		Created int64 `json:"created"`
		Updated int64 `json:"updated"`
	} `json:"time"`
}

type artifactScope struct {
	location  sessionLocation
	directory string
	projectID string
	entries   []config.Entry
}

func (routes *artifactRoutes) register(mux chi.Router) {
	mux.Get(artifactPathPrefix, routes.list)
	mux.Get(artifactPathPrefix+"/providers", routes.providers)
	mux.Post(artifactPathPrefix, routes.publish)
	item := artifactPathPrefix + "/{artifactID}"
	mux.Get(item, routes.get)
	mux.Patch(item, routes.publish)
	mux.Delete(item, routes.remove)
	mux.Get(item+"/view", routes.view)
	mux.Get(item+"/view/*", routes.view)
}

func (routes *artifactRoutes) scope(w http.ResponseWriter, r *http.Request, sessionID *string, artifactID string) (artifactScope, bool) {
	ctx := r.Context()
	requested := requestDirectory(r, "")
	explicit := requested != ""
	if requested == "" {
		switch {
		case sessionID != nil:
			row, err := routes.writer.sessions.GetV2(ctx, *sessionID)
			if !artifactSessionOK(w, r, *sessionID, err) {
				return artifactScope{}, false
			}
			requested = row.Directory
		case artifactID != "":
			err := routes.db.QueryRowContext(ctx, "SELECT directory FROM artifact_v2 WHERE id = ?", artifactID).Scan(&requested)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				writeUnexpected(w, r, err)
				return artifactScope{}, false
			}
		}
	}
	if requested == "" {
		requested = routes.writer.cwd
	}
	requested = normalizeRequestedDirectory(requested)
	if !filepath.IsAbs(requested) {
		writeJSON(w, http.StatusNotFound, locationNotFound{
			Tag: "LocationNotFoundError", Location: map[string]string{"directory": requested},
			Message: "Location not found: " + requested,
		})
		return artifactScope{}, false
	}
	if !validateWorkspaceDirectory(w, r, requested, requested) {
		return artifactScope{}, false
	}
	holdLocation(ctx, requested)
	scope, err := routes.writer.config.location(requested)
	if err != nil {
		writeUnexpected(w, r, err)
		return artifactScope{}, false
	}
	entries := *scope.entries.Load()
	if !experimentalFlag(entries, "artifacts") {
		writeJSON(w, http.StatusForbidden, apiError{
			Tag: "ForbiddenError", Message: "Artifacts are disabled; set experimental.artifacts in config",
		})
		return artifactScope{}, false
	}
	if sessionID != nil && explicit {
		_, err = routes.writer.sessions.GetV2(ctx, *sessionID)
		if !artifactSessionOK(w, r, *sessionID, err) {
			return artifactScope{}, false
		}
	}
	return artifactScope{sessionLocation{Directory: requested}, requested, resolveSessionProject(ctx, requested).ID, entries}, true
}

func artifactSessionOK(w http.ResponseWriter, r *http.Request, id string, err error) bool {
	if errors.Is(err, session.ErrNotFound) {
		writeSessionNotFound(w, id)
	} else if err != nil {
		writeUnexpected(w, r, err)
	}
	return err == nil
}

func artifactIDPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	value, ok := catalogPathID(w, r, "artifactID")
	if ok && !strings.HasPrefix(value, "art_") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "artifactID", `Expected a string starting with "art_"`))
		return "", false
	}
	return value, ok && validLocationQuery(w, r)
}

func (routes *artifactRoutes) providers(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	scope, ok := routes.scope(w, r, nil, "")
	if !ok {
		return
	}
	providers, err := routes.artifactProviders(r.Context(), scope)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, scopedCatalog{scope.location, providers})
}

func (routes *artifactRoutes) list(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	sessionID, reason := queryString(r.URL.RawQuery, "sessionID")
	if reason == "" && sessionID != nil && !validSessionID(*sessionID) {
		reason = invalidSessionID
	}
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "sessionID", reason))
		return
	}
	provider, reason := queryString(r.URL.RawQuery, "provider")
	if reason == "" && provider != nil {
		*provider = artifactTrim(*provider)
		if *provider == "" {
			reason = "Expected a non-empty string"
		}
	}
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "provider", reason))
		return
	}

	scope, ok := routes.scope(w, r, sessionID, "")
	if !ok {
		return
	}
	rows, err := routes.db.QueryContext(r.Context(), `
		SELECT info FROM artifact_v2 WHERE project_id = ?1
		AND (?2 IS NULL OR json_extract(info, '$.sessionID') = ?2)
		AND (?3 IS NULL OR json_extract(info, '$.provider') = ?3)
		ORDER BY json_extract(info, '$.time.updated') DESC, id DESC`,
		scope.projectID, sessionID, provider)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	defer func() { _ = rows.Close() }()
	items := []json.RawMessage{}
	for rows.Next() {
		var info string
		if err := rows.Scan(&info); err != nil {
			writeUnexpected(w, r, err)
			return
		}
		items = append(items, json.RawMessage(info))
	}
	if err := rows.Err(); err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, scopedCatalog{scope.location, items})
}

type artifactRecord struct {
	info        artifactInfo
	providerKey string
	files       json.RawMessage
}

func (routes *artifactRoutes) item(w http.ResponseWriter, r *http.Request, key string, scope artifactScope, withFiles bool) (artifactRecord, bool) {
	var raw string
	var files sql.NullString
	var item artifactRecord
	err := routes.db.QueryRowContext(r.Context(), `
		SELECT info, provider_key, CASE WHEN ? THEN files END FROM artifact_v2 WHERE id = ? AND project_id = ?`,
		withFiles, key, scope.projectID).Scan(&raw, &item.providerKey, &files)
	if !writeArtifactReadResult(w, r, key, err) {
		return artifactRecord{}, false
	}
	if err := json.Unmarshal([]byte(raw), &item.info); err != nil {
		writeUnexpected(w, r, err)
		return artifactRecord{}, false
	}
	item.files = json.RawMessage(files.String)
	return item, true
}

func writeArtifactReadResult(w http.ResponseWriter, r *http.Request, key string, err error) bool {
	if errors.Is(err, sql.ErrNoRows) {
		writeCatalogNotFound(w, "artifact", key)
	} else if err != nil {
		writeUnexpected(w, r, err)
	}
	return err == nil
}

func (routes *artifactRoutes) mutableItem(w http.ResponseWriter, r *http.Request, key string, scope artifactScope) (artifactRecord, func(), bool) {
	item, ok := routes.item(w, r, key, scope, false)
	if !ok || item.providerKey == "" {
		return item, func() {}, ok
	}
	unlock, err := routes.lockRemote(r.Context())
	if err != nil {
		writeUnexpected(w, r, err)
		return artifactRecord{}, nil, false
	}
	item, ok = routes.item(w, r, key, scope, false)
	if !ok {
		unlock()
		return artifactRecord{}, nil, false
	}
	return item, unlock, true
}

func (routes *artifactRoutes) get(w http.ResponseWriter, r *http.Request) {
	key, ok := artifactIDPath(w, r)
	if !ok {
		return
	}
	scope, ok := routes.scope(w, r, nil, key)
	if !ok {
		return
	}
	item, ok := routes.item(w, r, key, scope, true)
	if !ok {
		return
	}
	var files any = item.files
	provider, ok := routes.artifactProvider(w, r, scope, item.info.Provider, true)
	if !ok {
		return
	}
	if provider.read != nil {
		var err error
		files, err = provider.read(r.Context(), item.info.ID, item.providerKey)
		if err != nil {
			writeArtifactProviderError(w, provider.ID, err)
			return
		}
	} else if bytes.Contains(item.files, []byte("\ufeff")) {
		const bom = "\ufeff"
		var text map[string]string
		if err := json.Unmarshal(item.files, &text); err != nil {
			writeUnexpected(w, r, err)
			return
		}
		for key, content := range text {
			text[key] = strings.TrimPrefix(content, bom)
		}
		files = text
	}
	writeJSON(w, http.StatusOK, scopedCatalog{scope.location, struct {
		Info  artifactInfo `json:"info"`
		Files any          `json:"files"`
	}{item.info, files}})
}

func (routes *artifactRoutes) publish(w http.ResponseWriter, r *http.Request) {
	var key string
	var ok bool
	operation := "artifactCreate"
	if r.Method == http.MethodPatch {
		key, ok = artifactIDPath(w, r)
		if !ok {
			return
		}
		operation = "artifactUpdate"
	} else if !validLocationQuery(w, r) {
		return
	}
	input, ok := readArtifactInput(w, r, operation)
	if !ok {
		return
	}
	scope, ok := routes.scope(w, r, input.SessionID, key)
	if !ok {
		return
	}
	var item artifactRecord
	if key != "" {
		var unlock func()
		item, unlock, ok = routes.mutableItem(w, r, key, scope)
		if !ok {
			return
		}
		defer unlock()
	}
	info := item.info
	if input.Title != nil {
		info.Title = artifactTrim(*input.Title)
	}
	if info.Title == "" {
		writeArtifactInvalid(w, "title", "Artifact title must not be empty")
		return
	}
	files, entry, field, reason := input.bundle(info.Entry)
	if reason != "" {
		writeArtifactInvalid(w, field, reason)
		return
	}
	requested := info.Provider
	if input.Provider != nil {
		requested = artifactTrim(*input.Provider)
		if requested == "" {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Payload", "provider", "Expected a non-empty string"))
			return
		}
	}
	provider, ok := routes.artifactProvider(w, r, scope, requested, true)
	if !ok {
		return
	}
	info.Entry = entry
	if input.SessionID != nil {
		info.SessionID = input.SessionID
	}
	now := time.Now().UnixMilli()
	info.Time.Updated = now
	if key == "" {
		info.ID = id.Ascending("art")
		info.Provider = provider.ID
		info.Time.Created = now
		info.URL = artifactPathPrefix + "/" + url.PathEscape(info.ID) + "/view/"
	}
	if provider.publish != nil {
		providerKey, viewURL, err := provider.publish(r.Context(), info, item.providerKey, files)
		if err != nil {
			writeArtifactProviderError(w, provider.ID, err)
			return
		}
		item.providerKey = providerKey
		if viewURL != nil {
			info.URL = *viewURL
		}
		files = map[string]string{}
	} else {
		for file := range files {
			for parent := path.Dir(file); parent != "."; parent = path.Dir(parent) {
				if _, exists := files[parent]; exists {
					writeServiceUnavailable(w, "local", "Artifact provider local failed: a file is also a directory: "+parent)
					return
				}
			}
		}
	}
	wire, err := json.Marshal(info)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	bundle, err := json.Marshal(files)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if key == "" {
		_, err = routes.db.ExecContext(r.Context(),
			"INSERT INTO artifact_v2 (id, project_id, directory, provider_key, info, files) VALUES (?, ?, ?, ?, ?, ?)",
			info.ID, scope.projectID, scope.directory, item.providerKey, string(wire), string(bundle))
	} else {
		var changed sql.Result
		changed, err = routes.db.ExecContext(r.Context(),
			"UPDATE artifact_v2 SET provider_key = ?, info = ?, files = ? WHERE id = ? AND project_id = ?",
			item.providerKey, string(wire), string(bundle), key, scope.projectID)
		err = artifactMutationResult(changed, err)
	}
	if writeArtifactReadResult(w, r, info.ID, err) {
		writeJSON(w, http.StatusOK, scopedCatalog{scope.location, info})
	}
}

func (routes *artifactRoutes) remove(w http.ResponseWriter, r *http.Request) {
	key, ok := artifactIDPath(w, r)
	if !ok {
		return
	}
	scope, ok := routes.scope(w, r, nil, key)
	if !ok {
		return
	}
	item, unlock, ok := routes.mutableItem(w, r, key, scope)
	if !ok {
		return
	}
	defer unlock()
	if item.providerKey != "" {
		provider, ok := routes.artifactProvider(w, r, scope, item.info.Provider, false)
		if !ok {
			return
		}
		if provider != nil && provider.remove != nil {
			if err := provider.remove(r.Context(), key, item.providerKey); err != nil {
				writeArtifactProviderError(w, provider.ID, err)
				return
			}
		}
	}
	result, err := routes.db.ExecContext(r.Context(), "DELETE FROM artifact_v2 WHERE id = ? AND project_id = ?", key, scope.projectID)
	if writeArtifactReadResult(w, r, key, artifactMutationResult(result, err)) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func artifactMutationResult(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

func writeArtifactInvalid(w http.ResponseWriter, field, reason string) {
	writeJSON(w, http.StatusBadRequest, struct {
		apiError
		Kind  string `json:"kind"`
		Field string `json:"field"`
	}{apiError{Tag: "InvalidRequestError", Message: reason}, "artifact_invalid", field})
}

func writeArtifactProviderMissing(w http.ResponseWriter, provider string) {
	writeJSON(w, http.StatusNotFound, map[string]string{
		"_tag": "ProviderNotFoundError", "providerID": provider, "message": "Artifact provider not found: " + provider,
	})
}
