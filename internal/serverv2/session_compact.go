package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
)

type compactionRecord struct {
	ID       string            `json:"id"`
	Type     string            `json:"type"`
	Time     session.InboxTime `json:"time"`
	Reason   string            `json:"reason"`
	Status   string            `json:"status"`
	Summary  *string           `json:"summary,omitempty"`
	Native   *nativeCompaction `json:"native,omitempty"`
	Model    *writeModel       `json:"model,omitempty"`
	Metadata map[string]any    `json:"metadata,omitempty"`
	Tokens   *session.Tokens   `json:"tokens,omitempty"`
	Cost     *float64          `json:"cost,omitempty"`
	Error    *promptFault      `json:"error,omitempty"`
}

type nativeCompaction struct {
	Messages json.RawMessage `json:"messages"`
}

func (runtime *promptRuntime) admitCompaction(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	payload, ok := readV2Payload(w, r, "sessionCompact")
	if !ok {
		return
	}
	item, _ := prepareInboxInput(sessionID, "compaction", payload)
	item.Payload = json.RawMessage(`{}`)
	item.Time.Created = time.Now().UnixMilli()
	receipt, err := runtime.enqueueCompaction(r.Context(), item)
	if errors.Is(err, session.ErrInboxIDConflict) {
		writeInboxConflict(w, item.ID, "Compaction input ID conflicts with an existing durable record: "+item.ID)
		return
	}
	if err != nil {
		writeInboxError(w, r, sessionID, item.ID, err)
		return
	}
	runtime.wake(sessionID)
	writeJSON(w, http.StatusOK, dataResponse[session.InboxItem]{receipt})
}

func (runtime *promptRuntime) enqueueCompaction(ctx context.Context, item session.InboxItem) (session.InboxItem, error) {
	writer := runtime.writer
	defer writer.lockMutations()()
	events, err := writer.sessions.CommitV2Revert(ctx, item.SessionID)
	if err != nil {
		return session.InboxItem{}, err
	}
	writer.publishMutations(events)
	receipt, changed, seq, err := writer.sessions.EnqueueV2Compaction(ctx, item)
	if err == nil && changed {
		(promptInbox{writer: writer}).publishAdmission("", receipt, seq)
	}
	return receipt, err
}

// startCompaction runs under the session mutation lock. A reader sees either
// the pending control or the running checkpoint with both event sequences.
func (turn *promptExecution) startCompaction(ctx context.Context, item session.InboxItem) (*compactionRecord, error) {
	now := time.Now().UnixMilli()
	record := runningCompaction(item.ID, "manual", now)
	raw, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	writer := turn.runtime.writer
	delivered, seq, err := writer.sessions.DeliverInboxV2(ctx, item.SessionID, item.ID, raw)
	if err != nil {
		return nil, err
	}
	if !delivered {
		return nil, session.ErrInboxNotFound
	}
	writer.events.publishSession("session.inbox.delivered", seq-1, 1, turn.directory(),
		inboxEventData{SessionID: item.SessionID, InboxID: item.ID}, item.SessionID, now)
	writer.events.publishSession("session.compaction.started", seq, 1, turn.directory(),
		map[string]any{"sessionID": item.SessionID, "reason": record.Reason, "inputID": item.ID}, item.SessionID, now)
	return &record, nil
}

func runningCompaction(id, reason string, now int64) compactionRecord {
	return compactionRecord{ID: id, Type: "compaction", Time: session.InboxTime{Created: now},
		Reason: reason, Status: "running", Summary: new("")}
}

func (turn promptExecution) startAutomaticCompaction(ctx context.Context) (compactionRecord, error) {
	now := time.Now().UnixMilli()
	record := runningCompaction(id.Ascending(id.Message), "auto", now)
	raw, err := json.Marshal(record)
	if err != nil {
		return record, err
	}
	return record, turn.commit(ctx, "session.compaction.started", turn.directory(), now,
		map[string]any{"reason": record.Reason}, session.V2TurnChange{Append: []json.RawMessage{raw}})
}

func (turn promptExecution) completeCompaction(ctx context.Context, work compactionRecord, stale bool) error {
	kind := "session.compaction.ended"
	data := map[string]any{"reason": work.Reason}
	if work.Error != nil {
		work.Status, work.Summary = "failed", nil
		kind = "session.compaction.failed"
		data["error"] = work.Error
		if work.Reason == "manual" || stale {
			data["inputID"] = work.ID
		}
	} else {
		work.Status = "completed"
		data["model"], data["text"] = work.Model, work.Summary
		if work.Native != nil {
			data["native"] = work.Native
		}
	}
	if work.Tokens != nil {
		data["tokens"], data["cost"] = work.Tokens, work.Cost
	}
	raw, err := json.Marshal(work)
	if err != nil {
		return err
	}
	event := wireEvent{Type: kind, Created: time.Now().UnixMilli()}
	if work.Error == nil {
		event.Metadata = work.Metadata
	}
	return turn.commitEvent(ctx, event, 1, turn.directory(), data,
		session.V2TurnChange{Update: raw, AdvanceInstructionEpoch: work.Error == nil})
}

func (turn promptExecution) recoverCompactions(ctx context.Context) error {
	entries, err := turn.runtime.history.RunningCompactions(ctx, turn.row.ID)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		var record compactionRecord
		if err := json.Unmarshal(entry.Native, &record); err != nil {
			return err
		}
		record.Error = &promptFault{Type: "compaction.interrupted", Message: "Compaction was interrupted"}
		if err := turn.completeCompaction(ctx, record, true); err != nil {
			return err
		}
	}
	return nil
}
