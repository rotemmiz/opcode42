package serverv2

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/httptransport"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

const wellKnownPath = "/api/experimental/integration/wellknown"

type wellKnownManifest struct {
	Auth *struct {
		Command []string `json:"command"`
		Env     *string  `json:"env"`
	} `json:"auth,omitempty"`
	Config json.RawMessage `json:"config,omitempty"`
	Remote *struct {
		URL     *string           `json:"url"`
		Headers map[string]string `json:"headers,omitempty"`
	} `json:"remote_config,omitempty"`
}

type wellKnownSource struct {
	origin, manifest     string
	activeID, resolvedID string
	token                string
	documents            []json.RawMessage
	definition           wellKnownManifest
}

type wellKnownSources struct {
	db       *sql.DB
	config   *configRoutes
	events   *eventFeed
	client   *http.Client
	snapshot atomic.Pointer[[]wellKnownSource]
	load     sync.Mutex
	changed  chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
}

func newWellKnownSources(db *sql.DB, config *configRoutes, events *eventFeed) *wellKnownSources {
	return &wellKnownSources{
		db: db, config: config, events: events,
		client: &http.Client{
			Transport: httptransport.WithSystemTrust(), Timeout: 15 * time.Second,
			CheckRedirect: func(request *http.Request, previous []*http.Request) error {
				if len(previous) >= 10 || request.URL.Scheme != previous[0].URL.Scheme ||
					!strings.EqualFold(request.URL.Host, previous[0].URL.Host) {
					return http.ErrUseLastResponse
				}
				return nil
			},
		},
		changed: make(chan struct{}, 1), done: make(chan struct{}),
	}
}

func (routes integrationRoutes) addWellKnown(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	var input struct {
		URL string `json:"url"`
	}
	if !decodeMutation(w, r, "wellKnownAdd", &input) {
		return
	}
	_, directory, ok := catalogLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	origin := strings.TrimRight(input.URL, "/")
	documents, err := routes.config.v2Loader().Documents(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	permissions, err := loadPermissionConfig(documents)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if permissionRuleEffect(permissions.policies, "integration.connect", origin) == permissionDeny {
		writeIntegrationPolicyDenied(w, origin)
		return
	}
	manifestURL := origin + "/.well-known/opencode"
	manifest, err := routes.sources.inspect(r.Context(), manifestURL)
	if err != nil && r.Context().Err() == nil {
		var cached string
		if lookup := routes.sources.db.QueryRowContext(r.Context(),
			"SELECT manifest FROM v2_well_known WHERE origin = ?", origin).Scan(&cached); lookup == nil {
			err = json.Unmarshal([]byte(cached), &manifest)
		}
	}
	message := ""
	if err != nil {
		message = "Failed to load wellknown manifest from " + manifestURL
	} else if manifest.Auth == nil {
		message = "No authentication method found at " + origin
	}
	if message != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequestError{
			apiError: apiError{Tag: "InvalidRequestError", Message: message}, Kind: "well_known_discovery",
		})
		return
	}
	raw, err := json.Marshal(manifest)
	if err == nil {
		_, err = routes.sources.db.ExecContext(r.Context(), `
			INSERT INTO v2_well_known(origin, time_created, manifest) VALUES (?, ?, ?)
			ON CONFLICT(origin) DO UPDATE SET manifest = excluded.manifest,
				credential_id = CASE WHEN manifest = excluded.manifest THEN credential_id END
		`, origin, time.Now().UnixMilli(), string(raw))
	}
	if err == nil {
		err = routes.sources.reload(r.Context())
	}
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	routes.sources.notify(true)
	routes.sources.wake()
	w.WriteHeader(http.StatusNoContent)
}

func (sources *wellKnownSources) inspect(ctx context.Context, address string) (wellKnownManifest, error) {
	var manifest wellKnownManifest
	raw, err := sources.get(ctx, address, nil)
	if err != nil {
		return manifest, err
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return manifest, errors.New("invalid well-known manifest")
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, err
	}
	if _, present := object["auth"]; present &&
		(manifest.Auth == nil || manifest.Auth.Command == nil || manifest.Auth.Env == nil) {
		return manifest, errors.New("invalid well-known authentication")
	}
	if _, present := object["remote_config"]; present &&
		(manifest.Remote == nil || manifest.Remote.URL == nil) {
		return manifest, errors.New("invalid well-known remote config")
	}
	var document map[string]any
	if len(manifest.Config) != 0 {
		if err := json.Unmarshal(manifest.Config, &document); err != nil {
			return manifest, err
		}
		if document == nil {
			manifest.Config = nil
		}
	}
	return manifest, nil
}

func (sources *wellKnownSources) get(ctx context.Context, address string, headers map[string]string) (json.RawMessage, error) {
	endpoint, err := url.Parse(address)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.Fragment != "" {
		return nil, errors.New("expected an HTTP or HTTPS URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	response, err := sources.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode/100 != 2 {
		return nil, errors.New("well-known source rejected the request")
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(body) > limit || !json.Valid(body) {
		return nil, errors.New("invalid or oversized well-known response")
	}
	return body, nil
}

func (source wellKnownSource) placeholder() string {
	return "{env:" + *source.definition.Auth.Env + "}"
}

func (sources *wellKnownSources) fetchDocuments(ctx context.Context, source wellKnownSource) ([]json.RawMessage, error) {
	manifest := source.definition
	configs := make([]json.RawMessage, 0, 2)
	if len(manifest.Config) != 0 {
		configs = append(configs, manifest.Config)
	}
	if manifest.Remote == nil {
		return configs, nil
	}
	substitute := func(value string) string { return strings.ReplaceAll(value, source.placeholder(), source.token) }
	headers := make(map[string]string, len(manifest.Remote.Headers))
	for name, value := range manifest.Remote.Headers {
		headers[name] = substitute(value)
	}
	raw, err := sources.get(ctx, substitute(*manifest.Remote.URL), headers)
	if err != nil {
		return nil, err
	}
	var remote map[string]json.RawMessage
	if json.Unmarshal(raw, &remote) != nil || remote == nil {
		return nil, errors.New("invalid well-known remote config")
	}
	var inner map[string]any
	if value := remote["config"]; json.Unmarshal(value, &inner) == nil && inner != nil {
		raw = value
	}
	return append(configs, raw), nil
}

func (sources *wellKnownSources) reload(ctx context.Context) error {
	sources.load.Lock()
	defer sources.load.Unlock()
	rows, err := sources.db.QueryContext(ctx, `
		SELECT w.origin, w.manifest, COALESCE(w.config, '[]'), COALESCE(w.credential_id, ''),
		       COALESCE(c.id, ''), COALESCE(c.value, '{}')
		FROM v2_well_known AS w
		LEFT JOIN v2_credential AS c ON c.integration_id = w.origin AND c.active IS NOT 0
		ORDER BY w.time_created, w.origin`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var loaded []wellKnownSource
	for rows.Next() {
		var source wellKnownSource
		var documents, raw []byte
		if err := rows.Scan(&source.origin, &source.manifest, &documents, &source.resolvedID, &source.activeID, &raw); err != nil {
			return err
		}
		var credential struct{ Type, Key string }
		if err := json.Unmarshal(raw, &credential); err != nil {
			return err
		}
		if credential.Type == "key" {
			source.token = credential.Key
		}
		if err := json.Unmarshal([]byte(source.manifest), &source.definition); err != nil {
			return err
		}
		if err := json.Unmarshal(documents, &source.documents); err != nil {
			return err
		}
		loaded = append(loaded, source)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sources.snapshot.Store(&loaded)
	return nil
}

func (sources *wellKnownSources) current() []wellKnownSource {
	if sources != nil {
		if current := sources.snapshot.Load(); current != nil {
			return *current
		}
	}
	return nil
}

func (sources *wellKnownSources) integrations(entries map[string]v2provider.Integration) {
	for _, source := range sources.current() {
		if source.definition.Auth == nil {
			continue
		}
		endpoint, err := url.Parse(source.origin)
		if err != nil {
			continue
		}
		command := slices.Clone(source.definition.Auth.Command)
		entries[source.origin] = v2provider.Integration{
			ID: source.origin, Name: endpoint.Hostname(),
			Methods: []v2provider.IntegrationMethod{{ID: "login", Type: "command", Label: "Log in", Command: &command}},
		}
	}
}

func (sources *wellKnownSources) documents(local []config.Entry) []config.Entry {
	available := sources.current()
	if len(available) == 0 {
		return nil
	}
	permissions, err := loadPermissionConfig(config.EntryDocuments(local))
	if err != nil {
		return nil
	}
	var entries []config.Entry
	for _, source := range available {
		if source.definition.Auth == nil || source.token == "" || source.activeID != source.resolvedID {
			continue
		}
		withheld := permissionRuleEffect(permissions.policies, "integration.use", source.origin) == permissionDeny
		encoded, _ := json.Marshal(source.token)
		for _, raw := range source.documents {
			var document map[string]any
			if json.Unmarshal(bytes.ReplaceAll(raw, []byte(source.placeholder()), encoded[1:len(encoded)-1]), &document) != nil {
				continue
			}
			if withheld {
				document = map[string]any{"policies": document["policies"]}
			}
			entries = append(entries, config.Entry{Type: "document", Info: document})
		}
	}
	return entries
}

func (sources *wellKnownSources) wake() {
	select {
	case sources.changed <- struct{}{}:
	default:
	}
}

func (sources *wellKnownSources) credentialChanged(origin string) {
	if !slices.ContainsFunc(sources.current(), func(source wellKnownSource) bool { return source.origin == origin }) {
		return
	}
	// Drop a previous selection's config before the asynchronous fetch starts.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sources.reload(ctx); err != nil {
		slog.Warn("Reload well-known credential", "error", err)
	}
	sources.notify(false)
	sources.wake()
}

func (sources *wellKnownSources) notify(manifest bool) {
	if manifest {
		sources.events.publishVolatile("integration.updated", "", struct{}{})
	}
	sources.config.changed()
}

func (sources *wellKnownSources) start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	sources.cancel = cancel
	go func() {
		defer close(sources.done)
		defer sources.client.CloseIdleConnections()
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		poll := true
		for {
			sources.refresh(ctx, poll)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				poll = true
			case <-sources.changed:
				poll = false
			}
		}
	}()
}

func (sources *wellKnownSources) close(ctx context.Context) error {
	if sources == nil {
		return nil
	}
	sources.cancel()
	select {
	case <-sources.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (sources *wellKnownSources) refresh(ctx context.Context, poll bool) {
	if err := sources.reload(ctx); err != nil {
		if ctx.Err() == nil {
			slog.Warn("Read well-known integrations", "error", err)
		}
		return
	}
	var manifestChanged, documentsChanged bool
	for _, source := range sources.current() {
		if ctx.Err() != nil {
			break
		}
		if poll {
			if manifest, err := sources.inspect(ctx, source.origin+"/.well-known/opencode"); err == nil {
				raw, err := json.Marshal(manifest)
				if err == nil && string(raw) != source.manifest {
					result, err := sources.db.ExecContext(ctx,
						"UPDATE v2_well_known SET manifest = ? WHERE origin = ? AND manifest = ?",
						string(raw), source.origin, source.manifest)
					if updated(result, err) {
						manifestChanged = true
						source.definition, source.manifest = manifest, string(raw)
					}
				}
			}
		}
		if source.definition.Auth == nil || source.token == "" {
			if source.resolvedID != "" {
				result, err := sources.db.ExecContext(ctx, `
					UPDATE v2_well_known SET config = NULL, credential_id = NULL
					WHERE origin = ? AND credential_id = ? AND manifest = ?
				`, source.origin, source.resolvedID, source.manifest)
				documentsChanged = updated(result, err) || documentsChanged
			}
			continue
		}
		documents, err := sources.fetchDocuments(ctx, source)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("Refresh well-known config", "origin", source.origin)
			}
			continue
		}
		if slices.EqualFunc(documents, source.documents, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) && source.resolvedID == source.activeID {
			continue
		}
		raw, err := json.Marshal(documents)
		if err != nil {
			continue
		}
		result, err := sources.db.ExecContext(ctx, `
			UPDATE v2_well_known SET config = ?, credential_id = ? WHERE origin = ? AND manifest = ?
			AND EXISTS (SELECT 1 FROM v2_credential WHERE id = ? AND integration_id = ? AND active IS NOT 0)
		`, string(raw), source.activeID, source.origin, source.manifest, source.activeID, source.origin)
		documentsChanged = updated(result, err) || documentsChanged
	}
	if (manifestChanged || documentsChanged) && sources.reload(ctx) == nil {
		sources.notify(manifestChanged)
	}
}

func updated(result sql.Result, err error) bool {
	if err != nil {
		return false
	}
	count, err := result.RowsAffected()
	return err == nil && count != 0
}
