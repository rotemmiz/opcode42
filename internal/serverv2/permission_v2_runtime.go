package serverv2

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
)

type permissionDecision struct {
	Effect   permissionEffect
	Message  string
	Declined bool
}

type pendingPermission struct {
	permissionRequest
	agent     *string
	projectID string
	directory string
	done      chan permissionDecision
}

type permissionRuntime struct {
	writer sessionWriter

	// Each location has independent request IDs and insertion order. The
	// session writer's mutation lock protects changes and SSE publication.
	pending map[string][]*pendingPermission
}

func newPermissionRuntime(writer sessionWriter) *permissionRuntime {
	return &permissionRuntime{writer: writer, pending: make(map[string][]*pendingPermission)}
}

func (permissions *permissionRuntime) submit(ctx context.Context, sessionID string, input permissionInput) (permissionReceipt, permissionDecision, *pendingPermission, error) {
	receipt, decision, item, err := permissions.submitWithPolicy(ctx, sessionID, input)
	if !errors.Is(err, errAgentProjectionUnavailable) {
		return receipt, decision, item, err
	}
	// Activation makes workers visible before the watcher publishes their
	// agent projection. Retry admission only after refreshing outside the writer lock.
	row, err := permissions.session(ctx, sessionID)
	if err == nil {
		directory := resolveLocationPath(permissions.writer.cwd, row.Directory)
		err = permissions.writer.config.refreshAgentSnapshot(directory, false)
	}
	if err != nil {
		return permissionReceipt{}, permissionDecision{}, nil, err
	}
	return permissions.submitWithPolicy(ctx, sessionID, input)
}

func (permissions *permissionRuntime) submitWithPolicy(ctx context.Context, sessionID string, input permissionInput) (permissionReceipt, permissionDecision, *pendingPermission, error) {
	state, unlock, err := permissions.lockEvaluation(ctx, sessionID, input)
	if err != nil {
		return permissionReceipt{}, permissionDecision{}, nil, err
	}
	defer unlock()
	row := state.row
	decision, save, required := state.evaluation.settle()
	if err := ctx.Err(); err != nil {
		return permissionReceipt{}, permissionDecision{}, nil, err
	}
	var requestID string
	if input.ID == nil {
		requestID = id.Ascending(id.Permission)
	} else {
		requestID = *input.ID
	}
	receipt := permissionReceipt{requestID, decision.Effect}
	if decision.Effect != permissionAsk {
		return receipt, decision, nil, nil
	}
	for _, existing := range permissions.pending[row.Directory] {
		if existing.ID == requestID {
			return permissionReceipt{}, permissionDecision{}, nil, &permissionConflict{requestID}
		}
	}
	metadata := input.Metadata
	if required {
		metadata = make(map[string]any, len(input.Metadata)+1)
		maps.Copy(metadata, input.Metadata)
		metadata["required"] = true
	}
	var metadataField *map[string]any
	if metadata != nil {
		metadataField = &metadata
	}
	resources := input.Resources
	if resources == nil {
		resources = []string{}
	}
	request := permissionRequest{
		ID: requestID, SessionID: sessionID, Action: input.Action, Resources: resources,
		Save: save, Metadata: metadataField, Source: input.Source, Message: decision.Message,
	}
	item := &pendingPermission{
		permissionRequest: request, directory: row.Directory, projectID: row.ProjectID,
		agent: input.Agent, done: make(chan permissionDecision, 1),
	}
	permissions.pending[row.Directory] = append(permissions.pending[row.Directory], item)
	permissions.writer.events.publishVolatile("permission.asked", row.Directory, request)
	return receipt, decision, item, nil
}

// authorize checks the configured, session and saved rules, then waits for a
// human reply when needed. Cancellation withdraws the pending request; no
// writer lock is held while waiting.
func (permissions *permissionRuntime) authorize(ctx context.Context, sessionID string, input permissionInput) (permissionDecision, error) {
	if unattended, ok := ctx.Value(automationPermissionKey{}).(automationPermission); ok {
		return permissions.authorizeUnattended(ctx, sessionID, input, unattended)
	}
	_, decision, item, err := permissions.submit(ctx, sessionID, input)
	if err != nil {
		return permissionDecision{}, err
	}
	if item == nil {
		return decision, ctx.Err()
	}
	select {
	case decision := <-item.done:
		return decision, ctx.Err()
	case <-ctx.Done():
		defer permissions.writer.lockMutations()()
		permissions.withdraw(item)
		return permissionDecision{}, ctx.Err()
	}
}

func (permissions *permissionRuntime) resolve(ctx context.Context, sessionID, requestID string, input permissionReply) error {
	items, err := permissions.resolveReply(ctx, sessionID, requestID, input)
	if err != nil {
		return err
	}
	// A plugin hook can call session services while reconsidering a saved grant.
	for _, item := range items {
		permissions.resolveAllowed(context.WithoutCancel(ctx), item)
	}
	return nil
}

func (permissions *permissionRuntime) resolveReply(ctx context.Context, sessionID, requestID string, input permissionReply) ([]*pendingPermission, error) {
	defer permissions.writer.lockMutations()()
	item, err := permissions.ownedRequest(ctx, sessionID, requestID)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Finish one reply after it starts even if the HTTP caller disconnects.
	// In particular, saved grants and the requests they cover must agree.
	ctx = context.WithoutCancel(ctx)
	if input.Decision == "always" && item.Save != nil {
		if err := permissions.writer.sessions.AddV2SavedPermissions(ctx, item.projectID, item.Action, *item.Save); err != nil {
			return nil, err
		}
	}
	decision := permissionDecision{Effect: permissionAllow}
	if input.Decision == "reject" {
		decision.Effect, decision.Declined = permissionDeny, true
		if input.Message != nil {
			decision.Message = *input.Message
		}
	}
	permissions.finish(item, input.Decision, decision)

	switch input.Decision {
	case "reject":
		for _, other := range slices.Clone(permissions.pending[item.directory]) {
			if other.SessionID == sessionID && samePermissionMessage(item.Source, other.Source) {
				permissions.finish(other, "reject", decision)
			}
		}
	case "always":
		if item.Save != nil && len(*item.Save) > 0 {
			return slices.Clone(permissions.pending[item.directory]), nil
		}
	}
	return nil, nil
}

func (permissions *permissionRuntime) resolveAllowed(ctx context.Context, item *pendingPermission) {
	if item.Metadata != nil && (*item.Metadata)["required"] == true {
		return
	}
	input := permissionInput{
		Action: item.Action, Resources: item.Resources, Save: item.Save, Source: item.Source, Agent: item.agent,
		location: resolveLocationPath(permissions.writer.cwd, item.directory),
	}
	if item.Metadata != nil {
		input.Metadata = *item.Metadata
	}
	state, unlock, err := permissions.lockEvaluation(ctx, item.SessionID, input)
	if err != nil {
		return
	}
	defer unlock()
	decision, _, _ := state.evaluation.settle()
	if decision.Effect == permissionAllow && slices.Contains(permissions.pending[item.directory], item) {
		permissions.finish(item, "always", decision)
	}
}

func samePermissionMessage(a, b *permissionSource) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.MessageID == b.MessageID
}

func (permissions *permissionRuntime) finish(item *pendingPermission, reply string, decision permissionDecision) {
	permissions.withdraw(item)
	permissions.publishReply(item, reply, item.directory)
	item.done <- decision
}

func (permissions *permissionRuntime) publishReply(item *pendingPermission, reply, directory string) {
	permissions.writer.events.publishVolatile("permission.replied", directory, struct {
		SessionID string `json:"sessionID"`
		RequestID string `json:"requestID"`
		Reply     string `json:"reply"`
	}{item.SessionID, item.ID, reply})
}

// The session mutation lock protects pending requests and their waiters.
func (permissions *permissionRuntime) evict(directory string) {
	for _, item := range permissions.pending[directory] {
		permissions.publishReply(item, "reject", "")
		item.done <- permissionDecision{Effect: permissionDeny, Declined: true}
	}
	delete(permissions.pending, directory)
}

func (permissions *permissionRuntime) withdraw(item *pendingPermission) {
	items := permissions.pending[item.directory]
	idx := slices.Index(items, item)
	if idx < 0 {
		return
	}
	if len(items) == 1 {
		delete(permissions.pending, item.directory)
		return
	}
	permissions.pending[item.directory] = slices.Delete(items, idx, idx+1)
}

// removeSession is called under the writer mutation lock after deleting the
// owning session. Standalone HTTP requests have no waiter to remove them.
func (permissions *permissionRuntime) removeSession(sessionID string) {
	for _, items := range permissions.pending {
		for _, item := range slices.Clone(items) {
			if item.SessionID == sessionID {
				permissions.finish(item, "reject", permissionDecision{Effect: permissionDeny, Declined: true})
			}
		}
	}
}

func (permissions *permissionRuntime) sessionRequests(ctx context.Context, sessionID string) ([]permissionRequest, error) {
	defer permissions.writer.lockMutations()()
	row, err := permissions.session(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return permissions.requests(row.Directory, sessionID), nil
}

func (permissions *permissionRuntime) locationRequests(directory string) []permissionRequest {
	defer permissions.writer.lockMutations()()
	return permissions.requests(directory, "")
}

func (permissions *permissionRuntime) requests(directory, sessionID string) []permissionRequest {
	items := []permissionRequest{}
	for _, item := range permissions.pending[directory] {
		if sessionID == "" || item.SessionID == sessionID {
			items = append(items, item.permissionRequest)
		}
	}
	return items
}

func (permissions *permissionRuntime) getRequest(ctx context.Context, sessionID, requestID string) (permissionRequest, error) {
	defer permissions.writer.lockMutations()()
	item, err := permissions.ownedRequest(ctx, sessionID, requestID)
	if err != nil {
		return permissionRequest{}, err
	}
	return item.permissionRequest, nil
}

func (permissions *permissionRuntime) ownedRequest(ctx context.Context, sessionID, requestID string) (*pendingPermission, error) {
	row, err := permissions.session(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	for _, item := range permissions.pending[row.Directory] {
		if item.ID == requestID && item.SessionID == sessionID {
			return item, nil
		}
	}
	return nil, &permissionNotFound{requestID}
}

func (permissions *permissionRuntime) evaluate(ctx context.Context, row session.ReadRow, input permissionInput) (permissionDecision, *[]string, bool, error) {
	if row.ID != "" && len(permissions.hooks(row.Directory)) != 0 {
		input.location = resolveLocationPath(permissions.writer.cwd, row.Directory)
		state, unlock, err := permissions.lockEvaluation(ctx, row.ID, input)
		if err != nil {
			return permissionDecision{}, nil, false, err
		}
		defer unlock()
		decision, save, required := state.evaluation.settle()
		return decision, save, required, ctx.Err()
	}
	policy, grants, err := permissions.configured(ctx, row, input.Agent)
	if err != nil {
		return permissionDecision{}, nil, false, err
	}
	decision, save, required := policy.evaluate(input, grants)
	return decision, save, required, nil
}

func (permissions *permissionRuntime) configured(ctx context.Context, row session.ReadRow, agent *string) (configuredPermission, []session.V2SavedPermission, error) {
	directory := resolveLocationPath(permissions.writer.cwd, row.Directory)
	policy, err := permissions.writer.config.agentPermission(directory, row, agent)
	if err != nil {
		return configuredPermission{}, nil, err
	}
	grants, err := permissions.writer.sessions.ListV2SavedPermissions(ctx, row.ProjectID)
	return policy, grants, err
}

func (permissions *permissionRuntime) session(ctx context.Context, id string) (session.ReadRow, error) {
	row, err := permissions.writer.sessions.GetV2(ctx, id)
	if err != nil {
		return session.ReadRow{}, err
	}
	if row.Directory == "" {
		row.Directory = permissions.writer.cwd
	}
	return row, permissions.checkLocation(row.Directory)
}
