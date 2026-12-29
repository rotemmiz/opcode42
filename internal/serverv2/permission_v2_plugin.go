package serverv2

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/rotemmiz/opcode42/internal/session"
)

type pluginPermissionDenial struct {
	Message  string `json:"message"`
	Declined bool   `json:"declined,omitempty"`
}

func (permissions *permissionRuntime) assertPlugin(ctx context.Context, directory string, raw json.RawMessage) (any, error) {
	var input struct {
		SessionID string `json:"sessionID"`
		permissionInput
	}
	if err := json.Unmarshal(raw, &input); err != nil || input.SessionID == "" || input.Action == "" || input.Resources == nil {
		return nil, errors.New("invalid plugin permission assertion")
	}
	input.location = directory
	decision, err := permissions.authorize(ctx, input.SessionID, input.permissionInput)
	if errors.Is(err, session.ErrNotFound) {
		return pluginPermissionDenial{Message: "Session not found: " + input.SessionID}, nil
	}
	if err != nil {
		return nil, err
	}
	if decision.Effect == permissionAllow {
		// A pending request may have outlived its attachment's location.
		row, err := permissions.session(ctx, input.SessionID)
		if errors.Is(err, session.ErrNotFound) || (err == nil && resolveLocationPath(permissions.writer.cwd, row.Directory) != directory) {
			return pluginPermissionDenial{Message: "Session not found: " + input.SessionID}, nil
		}
		return nil, err
	}
	if decision.Declined && decision.Message == "" {
		return pluginPermissionDenial{Message: "Permission declined", Declined: true}, nil
	}
	if decision.Message == "" {
		decision.Message = "Permission denied: " + input.Action
	}
	return pluginPermissionDenial{Message: decision.Message}, nil
}
