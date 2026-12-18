package tui

import (
	"net/http"
	"strings"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestNativePermissionReplied_404RefreshesPending(t *testing.T) {
	m := openSes(NewV2(Config{URL: "http://x"}), "ses_1")
	request := Permission{ID: "per_gone", SessionID: "ses_1"}
	m.store.permissions = []Permission{request}
	m.permState = permSetReplying(m.permState, true)

	notFound := &openv2.HTTPError{StatusCode: http.StatusNotFound}
	next, refresh := step(t, m, nativePermissionRepliedMsg{client: m.native, request: request, err: notFound})

	if strings.Contains(next.status, "404") || strings.Contains(next.status, "failed") {
		t.Fatalf("404 should be swallowed silently; status=%q", next.status)
	}
	if next.permState.replying {
		t.Fatal("permState.replying should be cleared after a 404")
	}
	if refresh == nil || next.pendingPermission() == nil {
		t.Fatal("a 404 should keep the permission until the pending list is refreshed")
	}
	next, _ = step(t, next, nativePermissionsMsg{client: next.native, location: next.promptDirectory()})
	if next.pendingPermission() != nil {
		t.Fatal("a successful refresh should remove the vanished permission")
	}
}

// TestPermissionReplied_Non404StillSurfaces asserts a non-404 error still keeps
// the request and surfaces the status — only 404 is swallowed.
func TestPermissionReplied_Non404StillSurfaces(t *testing.T) {
	m := openSes(NewV2(Config{URL: "http://x"}), "ses_1")
	request := Permission{ID: "per_x", SessionID: "ses_1"}
	m.store.permissions = []Permission{request}
	m.permState = permSetReplying(m.permState, true)

	serverErr := &openv2.HTTPError{StatusCode: http.StatusInternalServerError}
	next, _ := step(t, m, nativePermissionRepliedMsg{client: m.native, request: request, err: serverErr})

	if !strings.Contains(next.status, "500") || !strings.Contains(next.status, "failed") {
		t.Fatalf("non-404 should surface in status; got %q", next.status)
	}
	if next.permState.replying {
		t.Fatal("permState.replying should be cleared so the user can retry")
	}
	if len(next.store.permissions) != 1 || next.store.permissions[0].ID != "per_x" {
		t.Fatalf("non-404 should KEEP the request for retry; got %+v", next.store.permissions)
	}
}
