package tui

import (
	"errors"
	"net/http"
	"os"
	"slices"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestNativeDecisionOwnershipAgainstReleasedServer(t *testing.T) {
	endpoint := os.Getenv("OPCODE42_TUI_FIXTURE_URL")
	if endpoint == "" {
		t.Skip("decision server is launched by capture_tui_bootstrap.py --check-tui-sdk")
	}
	client, err := openv2.New(endpoint, openv2.Options{Password: os.Getenv("OPCODE42_TUI_FIXTURE_PASSWORD")})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	directory := os.Getenv("OPCODE42_TUI_FIXTURE_DIRECTORY")
	permissions, err := client.Permissions(ctx, directory)
	if err != nil || len(permissions) != 1 || permissions[0].SessionID != "ses_android_interactions_permission" {
		t.Fatalf("workspace permissions = %+v, %v", permissions, err)
	}
	permission := permissions[0]
	var wrongOwner *openv2.HTTPError
	if err := client.ReplyPermission(ctx, "ses_android_interactions_other", permission.ID, openv2.AllowAlways, ""); !errors.As(err, &wrongOwner) || wrongOwner.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign permission reply = %v", err)
	}
	stillPending, err := client.Permissions(ctx, directory)
	if err != nil || len(stillPending) != 1 || stillPending[0].ID != permission.ID {
		t.Fatalf("owner permission changed after rejecting foreign reply: %+v, %v", stillPending, err)
	}
	if err := client.ReplyPermission(ctx, permission.SessionID, permission.ID, openv2.AllowAlways, ""); err != nil {
		t.Fatal(err)
	}
	if pending, err := client.Permissions(ctx, directory); err != nil || len(pending) != 0 {
		t.Fatalf("workspace permissions after owner reply = %+v, %v", pending, err)
	}

	forms, err := client.Forms(ctx, directory)
	if err != nil || len(forms) != 3 {
		t.Fatalf("workspace forms = %+v, %v", forms, err)
	}
	conditional := slices.IndexFunc(forms, func(form openv2.Form) bool { return form.ID == "frm_android_conditional" })
	if conditional < 0 {
		t.Fatal("missing conditional form")
	}
	form := forms[conditional]
	countField := slices.IndexFunc(form.Fields, func(field openv2.FormField) bool { return field.Key == "count" })
	if countField < 0 || form.Fields[countField].Visible(map[string]any{"mode": "quick"}) ||
		!form.Fields[countField].Visible(map[string]any{"mode": "custom"}) {
		t.Fatal("native form visibility differs from the captured conditional contract")
	}
	answer := map[string]any{"mode": "custom", "note": "Local review", "count": int64(2), "notify": false,
		"surfaces": []string{"android", "desktop"}}
	if err := client.ReplyForm(ctx, form.SessionID, form.ID, answer); err != nil {
		t.Fatal(err)
	}
	for index, entry := range forms {
		if index != conditional {
			if err := client.CancelForm(ctx, entry.SessionID, entry.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if pending, err := client.Forms(ctx, directory); err != nil || len(pending) != 0 {
		t.Fatalf("workspace forms after decisions = %+v, %v", pending, err)
	}
	t.Log("Verified native owner-scoped permissions and typed conditional forms against the released fixture")
}
