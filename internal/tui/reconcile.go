package tui

import (
	"strings"
)

// permissionsReconciledMsg carries the freshly-fetched pending permissions.
type permissionsReconciledMsg struct {
	permissions []Permission
	err         error
}

// questionsReconciledMsg carries the freshly-fetched pending questions.
type questionsReconciledMsg struct {
	questions []Question
	err       error
}

// isHTTPNotFound reports whether err is an HTTP 404 from the SDK's GetJSON /
// PostJSON wrappers (which format non-2xx as "<METHOD> <path>: status <code>").
// Used to swallow stale-tap 404s on the permission/question reply endpoints
// silently (plan 16 Bug 1): the question/permission was already answered or
// cancelled elsewhere, so the optimistic clear already removed it from the UI.
func isHTTPNotFound(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "status 404")
}
