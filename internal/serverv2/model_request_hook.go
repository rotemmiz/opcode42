package serverv2

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type modelRequestEvent struct {
	SessionID string            `json:"sessionID"`
	Agent     string            `json:"agent"`
	Model     *writeModel       `json:"model"`
	Kind      string            `json:"kind"`
	BaseURL   string            `json:"baseURL,omitempty"`
	Headers   map[string]string `json:"headers"`
}

func (runtime *promptRuntime) prepareModelRequest(ctx context.Context, row session.ReadRow, directory, kind string,
	selected v2provider.Selection, request *llm.Request) error {
	hooks, err := runtime.plugins.sessionHooks(ctx, directory)
	if err != nil {
		return err
	}
	return runtime.applyModelRequestHook(ctx, hooks, row, kind, selected, request)
}

func sessionAffinity(row session.ReadRow) string {
	if row.ParentID != "" {
		return row.ParentID
	}
	if row.Native != nil && row.Native.Fork != nil {
		return row.Native.Fork.SessionID
	}
	return row.ID
}

func (runtime *promptRuntime) applyModelRequestHook(ctx context.Context, hooks sessionHooks, row session.ReadRow, kind string,
	selected v2provider.Selection, request *llm.Request) error {
	const method = "session.hook.model.request"
	if selected.Codex {
		if request.Headers == nil {
			request.Headers = make(map[string]string, 2)
		}
		for key := range request.Headers {
			if strings.EqualFold(key, "originator") || strings.EqualFold(key, "session-id") {
				delete(request.Headers, key)
			}
		}
		request.Headers["originator"] = "opencode"
		request.Headers["session-id"] = sessionAffinity(row)
		request.MaxOutputTokens = 0
	}
	if !hooks.has(method) {
		return nil
	}
	affinity := sessionAffinity(row)
	headers := map[string]string{
		"x-opencode-session-id": row.ID, "x-opencode-project": row.ProjectID,
		"x-session-affinity": affinity, "X-Session-Id": affinity, "x-opencode-session": affinity,
		"User-Agent": "opcode42/" + runtime.writer.version, "x-opencode-client": "opcode42",
	}
	if row.ParentID != "" {
		headers["x-opencode-parent-session-id"] = row.ParentID
		headers["x-parent-session-id"] = row.ParentID
	}
	maps.Copy(headers, request.Headers)
	event, err := triggerSessionHook(ctx, hooks, method, modelRequestEvent{
		SessionID: row.ID, Agent: selected.Agent, Model: selectionModelRef(selected),
		Kind: kind, BaseURL: selected.BaseURL, Headers: headers,
	})
	if err != nil {
		return err
	}
	if event.BaseURL != "" && event.BaseURL != selected.BaseURL {
		if !v2provider.ValidBaseURL(event.BaseURL) {
			return fmt.Errorf("invalid base URL from %s for provider %q", method, selected.ProviderID)
		}
		request.BaseURL = event.BaseURL
	}
	request.Headers = event.Headers
	return nil
}
