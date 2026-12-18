package serverv2

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/session"
)

type permissionInput struct {
	ID        *string           `json:"id"`
	Action    string            `json:"action"`
	Resources []string          `json:"resources"`
	Save      *[]string         `json:"save"`
	Metadata  map[string]any    `json:"metadata"`
	Source    *permissionSource `json:"source"`
	Agent     *string           `json:"agent"`
	location  string
}

type permissionSource struct {
	Type      string `json:"type"`
	MessageID string `json:"messageID"`
	ID        string `json:"id"`
}

type permissionRequest struct {
	ID        string            `json:"id"`
	SessionID string            `json:"sessionID"`
	Action    string            `json:"action"`
	Resources []string          `json:"resources"`
	Save      *[]string         `json:"save,omitempty"`
	Metadata  *map[string]any   `json:"metadata,omitempty"`
	Source    *permissionSource `json:"source,omitempty"`
	Message   string            `json:"message,omitempty"`
}

type permissionReceipt struct {
	ID     string           `json:"id"`
	Effect permissionEffect `json:"effect"`
}

type permissionReply struct {
	Decision string  `json:"decision"`
	Message  *string `json:"message"`
}

func (permissions *permissionRuntime) ask(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	var input permissionInput
	if !readPermissionPayload(w, r, "permissionCreate", &input) {
		return
	}
	row, err := permissions.session(r.Context(), sessionID)
	if err != nil {
		writePermissionError(w, r, sessionID, err)
		return
	}
	holdLocation(r.Context(), resolveLocationPath(permissions.writer.cwd, row.Directory))
	receipt, _, _, err := permissions.submit(r.Context(), sessionID, input)
	if err != nil {
		writePermissionError(w, r, sessionID, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[permissionReceipt]{receipt})
}

func (permissions *permissionRuntime) list(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	items, err := permissions.sessionRequests(r.Context(), sessionID)
	if err != nil {
		writePermissionError(w, r, sessionID, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[[]permissionRequest]{items})
}

func (permissions *permissionRuntime) get(w http.ResponseWriter, r *http.Request) {
	sessionID, requestID, ok := permissionPath(w, r)
	if !ok {
		return
	}
	item, err := permissions.getRequest(r.Context(), sessionID, requestID)
	if err != nil {
		writePermissionError(w, r, sessionID, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[permissionRequest]{item})
}

func (permissions *permissionRuntime) reply(w http.ResponseWriter, r *http.Request) {
	sessionID, requestID, ok := permissionPath(w, r)
	if !ok {
		return
	}
	var input permissionReply
	if !readPermissionPayload(w, r, "permissionReply", &input) {
		return
	}
	if err := permissions.resolve(r.Context(), sessionID, requestID, input); err != nil {
		writePermissionError(w, r, sessionID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (permissions *permissionRuntime) listRequests(w http.ResponseWriter, r *http.Request) {
	directory, err := permissions.requestLocation(r)
	if err != nil {
		writePermissionError(w, r, "", err)
		return
	}
	items := permissions.locationRequests(directory)
	writeJSON(w, http.StatusOK, struct {
		Location sessionLocation     `json:"location"`
		Data     []permissionRequest `json:"data"`
	}{sessionLocation{Directory: directory}, items})
}

func (permissions *permissionRuntime) listSaved(w http.ResponseWriter, r *http.Request) {
	directory, err := permissions.requestLocation(r)
	if err != nil {
		writePermissionError(w, r, "", err)
		return
	}
	var projectID string
	supplied := false
	for filter := range formValues(r.URL.RawQuery, "projectID") {
		projectID, supplied = filter, true
		break
	}
	if !supplied {
		projectID = resolveLocationProject(r.Context(), resolveLocationPath(permissions.writer.cwd, directory)).ID
	}
	grants, err := permissions.writer.sessions.ListV2SavedPermissions(r.Context(), projectID)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[[]session.V2SavedPermission]{grants})
}

func (permissions *permissionRuntime) updateSaved(w http.ResponseWriter, r *http.Request) {
	grantID, ok := permissionPathParam(w, r, "id")
	if !ok {
		return
	}
	var input struct {
		Action   *string `json:"action"`
		Resource *string `json:"resource"`
	}
	if !readPermissionPayload(w, r, "permissionSavedUpdate", &input) {
		return
	}
	grant, err := permissions.changeSaved(r.Context(), grantID, input.Action, input.Resource)
	var conflict *session.V2SavedPermissionConflict
	switch {
	case errors.As(err, &conflict):
		writeInboxConflict(w, grantID, conflict.Error())
	case errors.Is(err, session.ErrNotFound):
		writeJSON(w, http.StatusNotFound, struct {
			apiError
			ID string `json:"id"`
		}{apiError{Tag: "PermissionSavedNotFoundError", Message: "Saved permission not found: " + grantID}, grantID})
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		writeJSON(w, http.StatusOK, dataResponse[session.V2SavedPermission]{grant})
	}
}

func (permissions *permissionRuntime) removeSaved(w http.ResponseWriter, r *http.Request) {
	grantID, ok := permissionPathParam(w, r, "id")
	if !ok {
		return
	}
	if err := permissions.deleteSaved(r.Context(), grantID); err != nil {
		writeUnexpected(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (permissions *permissionRuntime) requestLocation(r *http.Request) (string, error) {
	directory := normalizeRequestedDirectory(requestDirectory(r, permissions.writer.cwd))
	return directory, permissions.checkLocation(directory)
}

func (permissions *permissionRuntime) checkLocation(directory string) error {
	info, err := os.Stat(resolveLocationPath(permissions.writer.cwd, directory))
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return &permissionLocationNotFound{directory}
	}
	return err
}

func readPermissionPayload(w http.ResponseWriter, r *http.Request, schema string, input any) bool {
	if !acceptJSON(w, r) {
		return false
	}
	value, ok := readV2Payload(w, r, schema)
	if !ok {
		return false
	}
	if invalid := decodeSessionWritePayload(value, input); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return false
	}
	return true
}

func permissionPath(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return "", "", false
	}
	requestID, ok := permissionPathParam(w, r, "requestID")
	if !ok {
		return "", "", false
	}
	if !strings.HasPrefix(requestID, "per") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "requestID", `Expected a string starting with "per"`))
		return "", "", false
	}
	return sessionID, requestID, true
}

func permissionPathParam(w http.ResponseWriter, r *http.Request, param string) (string, bool) {
	value, err := url.PathUnescape(chi.URLParam(r, param))
	if err != nil || !utf8.ValidString(value) {
		notFound(w, r)
		return "", false
	}
	return value, true
}

type permissionNotFound struct{ id string }

func (err *permissionNotFound) Error() string { return "Permission request not found: " + err.id }

type permissionConflict struct{ id string }

func (err *permissionConflict) Error() string { return "Permission request already pending: " + err.id }

type permissionLocationNotFound struct{ directory string }

func (err *permissionLocationNotFound) Error() string { return "Location not found: " + err.directory }

func writePermissionError(w http.ResponseWriter, r *http.Request, sessionID string, err error) {
	var missing *permissionNotFound
	var conflict *permissionConflict
	var noLocation *permissionLocationNotFound
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeSessionNotFound(w, sessionID)
	case errors.As(err, &missing):
		writeJSON(w, http.StatusNotFound, struct {
			apiError
			RequestID string `json:"requestID"`
		}{apiError{Tag: "PermissionNotFoundError", Message: missing.Error()}, missing.id})
	case errors.As(err, &conflict):
		writeInboxConflict(w, conflict.id, conflict.Error())
	case errors.As(err, &noLocation):
		writeJSON(w, http.StatusNotFound, locationNotFound{
			Tag: "LocationNotFoundError", Location: map[string]string{"directory": noLocation.directory},
			Message: noLocation.Error(),
		})
	default:
		writeUnexpected(w, r, err)
	}
}

func (permissions *permissionRuntime) changeSaved(ctx context.Context, grantID string, action, resource *string) (session.V2SavedPermission, error) {
	defer permissions.writer.lockMutations()()
	return permissions.writer.sessions.UpdateV2SavedPermission(ctx, grantID, action, resource)
}

func (permissions *permissionRuntime) deleteSaved(ctx context.Context, grantID string) error {
	defer permissions.writer.lockMutations()()
	return permissions.writer.sessions.RemoveV2SavedPermission(ctx, grantID)
}
