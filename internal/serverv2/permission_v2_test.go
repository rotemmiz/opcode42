package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
)

func TestAgentTransformPreservesConfiguredAndManagedPermissionRules(t *testing.T) {
	cfg := permissionConfig{
		agents: builtinPermissionAgents(),
		common: []permissionRule{{Action: "read", Resource: "configured", Effect: permissionDeny}},
		policies: []permissionRule{
			{Action: "tool.use", Resource: "read:managed", Effect: permissionDeny},
			{Action: "experimental.tool.auto", Resource: "read:confirm", Effect: permissionDeny},
		},
	}
	edited := &agentSnapshot{agents: map[string]permissionAgent{
		"build": {mode: "primary", rules: []permissionRule{{Action: "read", Resource: "*", Effect: permissionAllow}}},
	}}
	policy, err := permissionForAgent(cfg, session.ReadRow{}, new("build"), edited)
	if err != nil {
		t.Fatal(err)
	}
	for resource, want := range map[string]permissionEffect{
		"configured": permissionDeny, "managed": permissionDeny, "confirm": permissionAsk, "ordinary": permissionAllow,
	} {
		decision, _, required := policy.evaluate(permissionInput{Action: "read", Resources: []string{resource}}, nil)
		if decision.Effect != want || required != (resource == "confirm") {
			t.Errorf("%s: got %s (required=%t), want %s", resource, decision.Effect, required, want)
		}
	}
}

func TestV2PermissionToolWaitRejectAndCancel(t *testing.T) {
	dir := permissionTestDirectory(t)
	db, err := storage.Open(filepath.Join(dir, "permissions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	writer := sessionWriter{
		cwd: dir, projects: project.NewCatalog(db), sessions: session.NewStore(db),
		events: newEventFeed(nil), mutations: &sync.Mutex{},
	}
	runtime := newPermissionRuntime(writer)
	row, err := writer.createSession(t.Context(), createPayload{Permissions: json.RawMessage(`[
		{"action":"shell","resource":"*","effect":"ask"}
	]`)})
	if err != nil {
		t.Fatal(err)
	}
	sub := writer.events.subscribe(eventFilter{"permission.asked": {}, "permission.replied": {}})
	t.Cleanup(func() { writer.events.unsubscribe(sub) })
	observe := func(typ, requestID string) {
		t.Helper()
		select {
		case frame := <-sub.frames:
			if !strings.Contains(string(frame), `"type":"`+typ+`"`) || !strings.Contains(string(frame), requestID) {
				t.Fatalf("event = %s, want %s for %s", frame, typ, requestID)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", typ)
		}
	}
	type outcome struct {
		decision permissionDecision
		err      error
	}
	begin := func(ctx context.Context, id, message string) <-chan outcome {
		t.Helper()
		out := make(chan outcome, 1)
		go func() {
			decision, err := runtime.authorize(ctx, row.ID, permissionInput{
				ID: &id, Action: "shell", Resources: []string{"printf fixture"},
				Source: &permissionSource{Type: "tool", MessageID: message, ID: "tool_fixture"},
			})
			out <- outcome{decision, err}
		}()
		observe("permission.asked", id)
		return out
	}
	take := func(channel <-chan outcome) outcome {
		t.Helper()
		select {
		case got := <-channel:
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("permission did not settle")
			return outcome{}
		}
	}
	first := begin(t.Context(), "per_first", "msg_origin")
	second := begin(t.Context(), "per_second", "msg_origin")
	third := begin(t.Context(), "per_third", "msg_other")
	message := "Use the workspace directory"
	if err := runtime.resolve(t.Context(), row.ID, "per_first", permissionReply{"reject", &message}); err != nil {
		t.Fatal(err)
	}
	for i, wait := range []<-chan outcome{first, second} {
		result := take(wait)
		if result.err != nil || !result.decision.Declined || result.decision.Effect != permissionDeny ||
			result.decision.Message != message {
			t.Fatalf("result %d = %+v", i, result)
		}
	}
	observe("permission.replied", "per_first")
	observe("permission.replied", "per_second")
	if err := runtime.resolve(t.Context(), row.ID, "per_third", permissionReply{Decision: "once"}); err != nil {
		t.Fatal(err)
	}
	if result := take(third); result.err != nil || result.decision.Effect != permissionAllow {
		t.Fatalf("approved result = %+v", result)
	}
	observe("permission.replied", "per_third")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wait := begin(ctx, "per_cancel", "msg_cancel")
	cancel()
	if result := take(wait); !errors.Is(result.err, context.Canceled) {
		t.Fatalf("canceled result = %+v", result)
	}
	if items, err := runtime.sessionRequests(t.Context(), row.ID); err != nil || len(items) != 0 {
		t.Fatalf("pending after cancellation = %+v, %v", items, err)
	}
}

func permissionTestDirectory(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	t.Setenv("OPENCODE_DISABLE_PROJECT_CONFIG", "")
	if err := os.MkdirAll(filepath.Join(dir, "config", "opencode"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestV2PermissionPolicyPrecedence(t *testing.T) {
	dir := permissionTestDirectory(t)
	global := `{
		"permissions":[{"action":"shell","resource":"restricted *","effect":"deny"}],
		"policies":[{"action":"tool.use","resource":"shell:admin *","effect":"deny"}]
	}`
	if err := os.WriteFile(filepath.Join(dir, "config", "opencode", "opencode.json"), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{
		"permissions":[{"action":"shell","resource":"review *","effect":"ask"}],
		"agents":{"fixture":{"permissions":[{"action":"shell","resource":"review approved","effect":"allow"}]}},
		"policies":[
			{"action":"tool.use","resource":"shell:*","effect":"allow"},
			{"action":"experimental.tool.auto","resource":"shell:prompt *","effect":"deny"},
			{"action":"experimental.permission.save","resource":"shell:review temporary","effect":"deny"}
		]
	}`)
	row := session.ReadRow{Native: &session.NativeFields{Permissions: json.RawMessage(`[
		{"action":"shell","resource":"denied *","effect":"deny"}
	]`)}}
	grants := []session.V2SavedPermission{
		{Action: "shell", Resource: "review allowed"},
		{Action: "shell", Resource: "review temporary"},
		{Action: "shell", Resource: "denied *"},
		{Action: "shell", Resource: "prompt *"},
	}
	agent := "fixture"
	policy, err := readConfiguredPermission(config.V2Loader{}, dir, row, &agent, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		action   string
		resource string
		want     permissionEffect
		required bool
		canSave  bool
	}{
		{"shell", "printf fixture", permissionAllow, false, true},
		{"shell", "restricted", permissionDeny, false, false},
		{"shell", "admin change", permissionDeny, false, false},
		{"shell", "denied cmd", permissionDeny, false, false},
		{"shell", "prompt now", permissionAsk, true, false},
		{"shell", "review ask", permissionAsk, false, true},
		{"shell", "review allowed", permissionAllow, false, true},
		{"shell", "review approved", permissionAllow, false, true},
		{"shell", "review temporary", permissionAsk, false, false},
		{"read", "/private/fixture/.env", permissionAsk, false, true},
		{"read", "/private/fixture/.env.example", permissionAllow, false, true},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			save := []string{tc.resource}
			got, permittedSave, required := policy.evaluate(permissionInput{
				Action: tc.action, Resources: []string{tc.resource}, Save: &save,
			}, grants)
			if got.Effect != tc.want || required != tc.required || (permittedSave != nil) != tc.canSave {
				t.Fatalf("got effect %s, required %t, save %v; want %s, required %t, save allowed %t",
					got.Effect, required, permittedSave, tc.want, tc.required, tc.canSave)
			}
		})
	}
	got, save, required := policy.evaluate(permissionInput{
		Action: "shell", Resources: []string{"review allowed"},
		Save: &[]string{"review temporary"},
	}, grants)
	if got.Effect != permissionAsk || save != nil || required {
		t.Fatalf("saving restriction should also disable stored fallback, got %v, %v, %t", got, save, required)
	}
}

func TestV2PermissionRejectsMalformedManagedPolicies(t *testing.T) {
	dir := permissionTestDirectory(t)
	for _, text := range []string{
		`{"policies":[{"action":"tool.use","resource":"shell:*","effect":"ask"}]}`,
		`{"policies":[{"action":"tools.use","resource":"shell:*","effect":"deny"}]}`,
	} {
		t.Setenv("OPENCODE_CONFIG_CONTENT", text)
		if _, err := readConfiguredPermission(config.V2Loader{}, dir, session.ReadRow{}, nil, nil); err == nil {
			t.Fatalf("expected invalid policy to fail closed: %s", text)
		}
	}
}
