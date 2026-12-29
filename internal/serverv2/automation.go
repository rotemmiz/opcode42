package serverv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/filelock"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

const automationPath = "/api/experimental/automation"

var automationDisabled = automationFault{http.StatusForbidden, "Automations are disabled. Set automations to true in config to enable them.", ""}

type automationFault struct {
	status  int
	message string
	id      string
}

func (fault automationFault) Error() string { return fault.message }

func automationInvalid(message string) error {
	return automationFault{http.StatusBadRequest, message, ""}
}

type automationTrigger struct {
	Type  string `json:"type"`
	TZ    string `json:"tz,omitempty"`
	At    string `json:"at,omitempty"`
	Every string `json:"every,omitempty"`
	Cron  string `json:"cron,omitempty"`
}

type automationTarget struct {
	Session  string `json:"session,omitempty"`
	Subagent string `json:"subagent,omitempty"`
}

type automationAction struct {
	Type    string            `json:"type"`
	Prompt  string            `json:"prompt,omitempty"`
	To      *automationTarget `json:"to,omitempty"`
	Command string            `json:"command,omitempty"`
	Code    string            `json:"code,omitempty"`
	Args    json.RawMessage   `json:"args,omitempty"`
}

type automationInfo struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	ProjectID   string            `json:"projectID"`
	SessionID   string            `json:"sessionID,omitempty"`
	Directory   string            `json:"directory"`
	Trigger     automationTrigger `json:"trigger"`
	TZ          string            `json:"tz"`
	Action      automationAction  `json:"action"`
	Expires     *int64            `json:"expires,omitempty"`
	Status      string            `json:"status"`
	NextDueAt   *int64            `json:"nextDueAt,omitempty"`
	RunCount    int               `json:"runCount"`
	LastRunAt   *int64            `json:"lastRunAt,omitempty"`
	LastOutcome string            `json:"lastOutcome,omitempty"`
	LastOutput  *string           `json:"lastOutput,omitempty"`
	State       json.RawMessage   `json:"state,omitempty"`
	Time        struct {
		Created int64 `json:"created"`
		Updated int64 `json:"updated"`
	} `json:"time"`
}

type automationRecord struct {
	automationInfo
	CodeInFlight bool `json:"codeInFlight,omitempty"`
}

type automationRow struct {
	automationRecord
	shell string
	cwd   string
	retry *int64
}

type automationRuntime struct {
	db          *sql.DB
	lockPath    string
	inbox       promptInbox
	prompts     *promptRuntime
	shells      *v2shell.Manager
	permissions *permissionRuntime
	mutations   sync.Mutex
	workersMu   sync.Mutex
	stopped     bool
	workers     sync.WaitGroup
	ctx         context.Context
	cancel      context.CancelFunc
	changed     chan struct{}
	done        chan struct{}
}

func (service *automationRuntime) register(mux chi.Router) {
	mux.Post(automationPath, service.create)
	mux.Get(automationPath, service.list)
	item := automationPath + "/{automationID}"
	mux.Get(item, service.manage("get"))
	mux.Delete(item, service.manage("delete"))
	for _, action := range []string{"pause", "resume", "run"} {
		mux.Post(item+"/"+action, service.manage(action))
	}
}

func (service *automationRuntime) lock(ctx context.Context) (func(), error) {
	if service.lockPath == "" || runtime.GOOS == "windows" {
		service.mutations.Lock()
		return service.mutations.Unlock, nil
	}
	file, err := os.OpenFile(service.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := filelock.Acquire(ctx, file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return func() { _ = file.Close() }, nil
}

func (service *automationRuntime) readSettings(path string) (map[string]any, error) {
	stat, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && !stat.IsDir() {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	settings, err := service.inbox.writer.config.v2Loader().Load(path)
	if err == nil && settings["automations"] == false {
		return nil, automationDisabled
	}
	return settings, err
}

func (service *automationRuntime) create(w http.ResponseWriter, r *http.Request) {
	var input struct {
		SessionID string            `json:"sessionID"`
		Directory *string           `json:"directory"`
		Name      string            `json:"name"`
		Trigger   automationTrigger `json:"trigger"`
		Action    automationAction  `json:"action"`
		Expires   *string           `json:"expires"`
	}
	if !decodeMutation(w, r, "automationCreate", &input) {
		return
	}
	ctx := r.Context()
	var row automationRow
	row.Name, row.SessionID, row.Trigger, row.Action = input.Name, input.SessionID, input.Trigger, input.Action
	var owner session.ReadRow
	var err error
	switch {
	case row.SessionID != "":
		owner, err = service.session(ctx, row.SessionID)
		row.Directory, row.ProjectID = owner.Directory, owner.ProjectID
	case input.Directory != nil:
		row.Directory = *input.Directory
	default:
		row.Directory, err = os.UserHomeDir()
	}
	if err != nil {
		writeAutomationError(w, r, err)
		return
	}
	if !filepath.IsAbs(row.Directory) {
		writeAutomationError(w, r, automationInvalid("Directory must be an absolute path: "+row.Directory))
		return
	}
	settings, err := service.readSettings(row.Directory)
	if errors.Is(err, os.ErrNotExist) {
		err = automationInvalid("Directory does not exist: " + row.Directory)
	}
	if err != nil {
		writeAutomationError(w, r, err)
		return
	}
	if row.Trigger.Type == "event" {
		writeAutomationError(w, r, automationInvalid("Create an event automation from a tool call in a local session"))
		return
	}
	zoneName := row.Trigger.TZ
	if zoneName == "" {
		zoneName, _ = settings["timezone"].(string)
	}
	zone, name, err := automationZone(zoneName)
	if err != nil {
		writeAutomationError(w, r, err)
		return
	}
	now := time.Now().UnixMilli()
	row.TZ = name
	row.NextDueAt, err = firstAutomationDue(&row.Trigger, row.Action.Type, zone, now)
	if err != nil {
		writeAutomationError(w, r, err)
		return
	}
	if input.Expires != nil {
		expires, ok := automationTime(*input.Expires, zone, now)
		if !ok {
			writeAutomationError(w, r, automationInvalid("Invalid time: "+*input.Expires))
			return
		}
		if *row.NextDueAt > expires {
			writeAutomationError(w, r, automationInvalid("The automation expires before it first runs"))
			return
		}
		row.Expires = &expires
	}
	if row.ProjectID == "" {
		row.ProjectID = resolveSessionProject(ctx, row.Directory).ID
	}
	if err := service.resolveAction(ctx, &row, owner, settings); err != nil {
		writeAutomationError(w, r, err)
		return
	}
	row.ID, row.Status = id.Ascending(id.Prefix("aut")), "active"
	row.Time.Created, row.Time.Updated = now, now
	raw, err := json.Marshal(row.automationInfo)
	if err == nil {
		_, err = service.db.ExecContext(ctx, "INSERT INTO automation_v2(id, info, shell, cwd) VALUES (?, ?, ?, ?)",
			row.ID, raw, row.shell, row.cwd)
	}
	if err != nil {
		writeAutomationError(w, r, err)
		return
	}
	service.signal()
	writeJSON(w, http.StatusOK, dataResponse[automationInfo]{row.automationInfo})
}

func (service *automationRuntime) list(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query := r.URL.Query()
	owner, directory := query.Get("sessionID"), query.Get("directory")
	visible := make(map[string]bool)
	settings := func(directory string) (bool, error) {
		if enabled, ok := visible[directory]; ok {
			return enabled, nil
		}
		_, err := service.readSettings(directory)
		enabled := err == nil || errors.Is(err, os.ErrNotExist)
		if !enabled && !errors.Is(err, automationDisabled) {
			return false, err
		}
		visible[directory] = enabled
		return enabled, nil
	}
	check := func(directory string) error {
		enabled, err := settings(directory)
		if err == nil && !enabled {
			return automationDisabled
		}
		return err
	}
	var projectID string
	if query.Has("sessionID") {
		if !strings.HasPrefix(owner, "ses_") {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "sessionID", `Expected a string starting with "ses_"`))
			return
		}
		row, err := service.session(ctx, owner)
		if err == nil {
			err = check(row.Directory)
		}
		if err != nil {
			writeAutomationError(w, r, err)
			return
		}
	}
	if query.Has("directory") {
		if !filepath.IsAbs(directory) {
			writeAutomationError(w, r, automationInvalid("Directory must be an absolute path: "+directory))
			return
		}
		if err := check(directory); err != nil {
			writeAutomationError(w, r, err)
			return
		}
		projectID = resolveSessionProject(ctx, directory).ID
	}
	rows, err := service.listRows(ctx, owner, directory, projectID)
	if err != nil {
		writeAutomationError(w, r, err)
		return
	}
	items := make([]automationInfo, 0, len(rows))
	for _, row := range rows {
		enabled, err := settings(row.Directory)
		if err != nil {
			writeAutomationError(w, r, err)
			return
		}
		if enabled {
			items = append(items, row)
		}
	}
	writeJSON(w, http.StatusOK, dataResponse[[]automationInfo]{items})
}

func (service *automationRuntime) listRows(ctx context.Context, owner, directory, projectID string) ([]automationInfo, error) {
	rows, err := service.db.QueryContext(ctx, `
		SELECT info FROM automation_v2
		WHERE (?1 = '' OR json_extract(info, '$.sessionID') = ?1)
		  AND (?2 = '' OR json_extract(info, '$.directory') = ?2 OR json_extract(info, '$.projectID') = ?3)
		ORDER BY json_extract(info, '$.time.created'), id`, owner, directory, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []automationInfo
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var row automationInfo
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (service *automationRuntime) manage(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := url.PathUnescape(chi.URLParam(r, "automationID"))
		if err != nil || !utf8.ValidString(key) {
			notFound(w, r)
			return
		}
		if !strings.HasPrefix(key, "aut_") {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "automationID", `Expected a string starting with "aut_"`))
			return
		}
		row, err := service.update(r.Context(), key, action)
		if err != nil {
			writeAutomationError(w, r, err)
			return
		}
		if action == "delete" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, dataResponse[automationInfo]{row.automationInfo})
	}
}

func (service *automationRuntime) update(ctx context.Context, key, action string) (automationRow, error) {
	if action != "get" {
		unlock, err := service.lock(ctx)
		if err != nil {
			return automationRow{}, err
		}
		defer unlock()
	}
	row, err := service.read(ctx, key)
	if err != nil {
		return row, err
	}
	settings, err := service.readSettings(row.Directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return row, err
	}
	now := time.Now().UnixMilli()
	if row.CodeInFlight && action != "get" && action != "delete" {
		err := service.interruptAutomationCode(ctx, &row, now)
		if err != nil || action != "resume" {
			return row, err
		}
	}
	switch action {
	case "get":
		return row, nil
	case "delete":
		_, err := service.db.ExecContext(ctx, "DELETE FROM automation_v2 WHERE id = ?", row.ID)
		service.signal()
		return row, err
	case "run":
		if row.Status != "active" {
			return row, automationInvalid("Resume the automation before running it")
		}
		return service.run(ctx, row, settings, now, true)
	case "pause":
		if row.Status != "active" {
			return row, nil
		}
		row.Status = "paused"
	case "resume":
		if row.Status != "paused" {
			return row, nil
		}
		row.Status, row.retry = "active", nil
		if row.NextDueAt != nil && *row.NextDueAt <= now {
			if next := row.following(now); next != nil {
				row.NextDueAt = next
			}
		}
		if row.finished(row.NextDueAt) || row.Expires != nil && *row.Expires < now {
			row.Status, row.NextDueAt = "done", nil
		}
	}
	row.Time.Updated = now
	err = service.save(ctx, row)
	service.signal()
	return row, err
}

func (service *automationRuntime) read(ctx context.Context, key string) (automationRow, error) {
	var row automationRow
	var raw []byte
	err := service.db.QueryRowContext(ctx, "SELECT info, coalesce(shell,''), coalesce(cwd,''), retry FROM automation_v2 WHERE id = ?", key).
		Scan(&raw, &row.shell, &row.cwd, &row.retry)
	if errors.Is(err, sql.ErrNoRows) {
		return row, automationFault{http.StatusNotFound, "Automation not found: " + key, key}
	}
	if err != nil {
		return row, err
	}
	err = json.Unmarshal(raw, &row.automationRecord)
	return row, err
}

func (service *automationRuntime) save(ctx context.Context, row automationRow) error {
	return saveAutomation(ctx, row, service.db.ExecContext)
}

func saveAutomation(ctx context.Context, row automationRow, exec func(context.Context, string, ...any) (sql.Result, error)) error {
	raw, err := json.Marshal(row.automationRecord)
	if err != nil {
		return err
	}
	_, err = exec(ctx, "UPDATE automation_v2 SET info = ?, retry = ? WHERE id = ?", raw, row.retry, row.ID)
	return err
}

type automationSessionMissing string

func (id automationSessionMissing) Error() string { return "Session not found: " + string(id) }

func (service *automationRuntime) session(ctx context.Context, id string) (session.ReadRow, error) {
	row, err := service.inbox.writer.sessions.GetV2(ctx, id)
	if errors.Is(err, session.ErrNotFound) {
		return row, automationSessionMissing(id)
	}
	return row, err
}

func writeAutomationError(w http.ResponseWriter, r *http.Request, err error) {
	var missing automationSessionMissing
	var fault automationFault
	switch {
	case errors.As(err, &missing):
		writeSessionNotFound(w, string(missing))
	case !errors.As(err, &fault):
		writeUnexpected(w, r, fmt.Errorf("automation: %w", err))
	case fault.status == http.StatusForbidden:
		writeJSON(w, fault.status, apiError{Tag: "ForbiddenError", Message: fault.message})
	case fault.status == http.StatusNotFound:
		writeJSON(w, fault.status, struct {
			apiError
			AutomationID string `json:"automationID"`
		}{apiError{Tag: "AutomationNotFoundError", Message: fault.message}, fault.id})
	default:
		writeJSON(w, fault.status, invalidRequestError{apiError{Tag: "InvalidRequestError", Message: fault.message}, "automation"})
	}
}
