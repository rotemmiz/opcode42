package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
)

const maxExecutionRecoveryAttempts = 10

var errExecutionRestart = errors.New("execution interrupted by listener restart")

func newExecutionClaim(sessionID string) session.V2ExecutionClaim {
	owner := currentListenerOwner()
	return session.V2ExecutionClaim{
		SessionID: sessionID, ID: id.Ascending(id.Message), OwnerPID: owner.pid, OwnerStart: owner.started,
	}
}

func executionRestartNotice(sessionID, noticeID string) session.InboxItem {
	return session.InboxItem{
		ID: noticeID, SessionID: sessionID, Type: "synthetic", Delivery: inboxSteer,
		Time:    session.InboxTime{Created: time.Now().UnixMilli()},
		Payload: json.RawMessage(`{"text":"The server restarted while you were working. Continue from where you left off without repeating completed work.","description":"Continuing after restart","metadata":{"notice":"restart"}}`),
	}
}

func (runtime *promptRuntime) claimForStart(ctx context.Context, sessionID string, recovered *session.V2ExecutionClaim) (*session.V2ExecutionClaim, string, error) {
	if recovered != nil {
		return recovered, recovered.ID, nil
	}
	current, err := runtime.writer.sessions.GetV2ExecutionClaim(ctx, sessionID)
	if err != nil {
		return nil, "", err
	}
	next := newExecutionClaim(sessionID)
	if current == nil {
		return &next, "", nil
	}
	owner := listenerOwner{pid: current.OwnerPID, started: current.OwnerStart}
	if owner != currentListenerOwner() && owner.alive() {
		return nil, "", nil
	}
	return &next, current.ID, nil
}

func (runtime *promptRuntime) recoverExecutions(ctx context.Context) ([]session.V2ExecutionClaim, error) {
	claims, err := runtime.writer.sessions.ListV2ExecutionClaims(ctx)
	if err != nil {
		return nil, err
	}
	alive := make(map[listenerOwner]bool)
	var recovered []session.V2ExecutionClaim
	for _, claim := range claims {
		owner := listenerOwner{pid: claim.OwnerPID, started: claim.OwnerStart}
		live, checked := alive[owner]
		if !checked {
			live = owner.alive()
			alive[owner] = live
		}
		if live {
			continue
		}
		next, err := runtime.takeOverExecution(ctx, claim)
		switch {
		case err != nil && !errors.Is(err, session.ErrV2ExecutionClaimChanged) && !errors.Is(err, session.ErrNotFound):
			slog.Warn("recover interrupted V2 execution", "session", claim.SessionID, "error", err)
		case next != nil:
			recovered = append(recovered, *next)
		}
	}
	return recovered, nil
}

func (runtime *promptRuntime) takeOverExecution(ctx context.Context, previous session.V2ExecutionClaim) (*session.V2ExecutionClaim, error) {
	row, err := runtime.writer.sessions.GetV2(ctx, previous.SessionID)
	if err != nil || (row.Native != nil && len(row.Native.Revert) != 0) {
		return nil, err
	}
	claim := newExecutionClaim(row.ID)
	claim.Attempts = min(previous.Attempts, maxExecutionRecoveryAttempts) + 1
	var notice *session.InboxItem
	job, err := runtime.writer.sessions.V2SubagentJob(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	if claim.Attempts <= maxExecutionRecoveryAttempts && (job == nil || job.CancelledAt == nil) {
		item, err := runtime.nextRestartNotice(ctx, previous)
		if err != nil {
			return nil, err
		}
		notice, claim.RestartID = &item, item.ID
	}
	changed, seq, err := runtime.writer.sessions.ClaimV2ExecutionRecovery(ctx, claim, previous.ID, notice)
	if err != nil {
		return nil, err
	}
	if changed {
		inbox := promptInbox{writer: runtime.writer}
		inbox.publishAdmission(inbox.sessionDirectory(row), *notice, seq)
	}
	return &claim, nil
}

func (runtime *promptRuntime) nextRestartNotice(ctx context.Context, previous session.V2ExecutionClaim) (session.InboxItem, error) {
	// A second crash before delivery reuses the existing pending restart notice.
	if previous.RestartID != "" {
		item := executionRestartNotice(previous.SessionID, previous.RestartID)
		_, pending, _, err := runtime.writer.sessions.FindInboxReceiptV2(ctx, item)
		if err != nil || pending {
			return item, err
		}
	}
	// An adopted shell may have admitted this same receipt during bootstrap.
	item := executionRestartNotice(previous.SessionID, previous.ID)
	_, pending, found, err := runtime.writer.sessions.FindInboxReceiptV2(ctx, item)
	if found && !pending {
		return executionRestartNotice(previous.SessionID, id.Ascending(id.Message)), err
	}
	return item, err
}
