package session

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/media"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

// ErrV2ForkEmpty indicates the source has no history for a through boundary.
var ErrV2ForkEmpty = errors.New("cannot fork a session without messages")

// ErrV2ForkBoundaryNotFound indicates the requested boundary is not in the source.
var ErrV2ForkBoundaryNotFound = errors.New("fork boundary message not found")

// V2Fork records the source and exclusive or inclusive boundary of a fork.
type V2Fork struct {
	SessionID string         `json:"sessionID"`
	Boundary  V2ForkBoundary `json:"boundary"`
}

// V2ForkBoundary identifies the source message and whether the fork includes it.
type V2ForkBoundary struct {
	Type      string `json:"type"`
	MessageID string `json:"messageID"`
}

// V2ForkResult holds the fork snapshot and events committed by the projection.
type V2ForkResult struct {
	Session        ReadRow
	Event          V2MutationEvent
	Notice         InboxItem
	NoticeSequence int64
}

const forkNotice = `{"text":"<fork-notice>\n` +
	`The original session and other forks may still be running. ` +
	`Background agents, shells, schedules, and promised follow-ups from before the fork belong to the original session. ` +
	`Check what actually happened in shared systems without waiting for, repeating, or claiming that work. ` +
	`Files, repositories, and external services are shared. Before editing something the original was working on, ` +
	`check its current state and use a new branch or worktree if your work diverges. ` +
	`Otherwise proceed normally. Ask if ownership is unclear.\n</fork-notice>","description":"Fork notice"}`

// ForkV2 projects a fresh session and its settled history from one source snapshot.
func (s *Store) ForkV2(ctx context.Context, sourceID string, before *string) (V2ForkResult, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return V2ForkResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	source, err := scanV2(tx.QueryRowContext(ctx, selectV2Columns+" WHERE session.id = ?", sourceID))
	if errors.Is(err, sql.ErrNoRows) {
		return V2ForkResult{}, ErrNotFound
	}
	if err != nil {
		return V2ForkResult{}, err
	}
	entries, err := transcript.ListInTx(ctx, tx, sourceID, transcript.Filter{Order: "asc", Media: transcript.MediaStored})
	if err != nil {
		return V2ForkResult{}, err
	}
	sequences, err := transcript.EventSequencesInTx(ctx, tx, sourceID)
	if err != nil {
		return V2ForkResult{}, err
	}
	eventID := id.Ascending(id.Event)
	messagePrefix := "msg_" + strings.TrimPrefix(eventID, "evt_") + "_"
	messageIDs := make(map[string]string, len(entries))
	var boundary V2ForkBoundary
	end := len(entries)
	var sequence int64
	for index, entry := range entries {
		// Older unnumbered rows occupy the next available slot in transcript order.
		projected, numbered := sequences[entry.ID]
		if index == 0 && numbered {
			sequence = projected
		} else {
			sequence = max(sequence+1, projected)
		}
		sequences[entry.ID] = sequence
		messageIDs[entry.ID] = messagePrefix + strconv.FormatInt(sequence, 10)
		if before != nil && entry.ID == *before {
			boundary = V2ForkBoundary{Type: "before", MessageID: entry.ID}
			end = index
		}
	}
	switch {
	case before != nil && boundary.MessageID == "":
		return V2ForkResult{}, ErrV2ForkBoundaryNotFound
	case before == nil && end == 0:
		return V2ForkResult{}, ErrV2ForkEmpty
	case before == nil:
		boundary = V2ForkBoundary{Type: "through", MessageID: entries[end-1].ID}
	}

	now := time.Now().UnixMilli()
	native := &NativeFields{TitlePresent: source.Native == nil || source.Title != "", Fork: &V2Fork{SessionID: sourceID, Boundary: boundary}}
	if source.Native != nil {
		native.TitlePresent = native.TitlePresent || source.Native.TitlePresent
		native.Variant, native.Metadata, native.Permissions = source.Native.Variant, source.Native.Metadata, source.Native.Permissions
	}
	row := ReadRow{
		Info: Info{
			ID: id.Descending(id.Session), ProjectID: source.ProjectID, Directory: source.Directory,
			Path: source.Path, Agent: source.Agent, Version: source.Version, Time: Time{Created: now, Updated: now},
		},
		ModelID: source.ModelID, ProviderID: source.ProviderID, HasAgent: source.HasAgent, HasModel: source.HasModel,
		Native: native,
	}
	if native.TitlePresent {
		row.Title = forkedTitle(source.Title)
	}
	saved, inserted, err := s.saveV2(ctx, tx, row, nil, false, nil)
	if err != nil {
		return V2ForkResult{}, err
	}
	if !inserted {
		return V2ForkResult{}, nativeSessionConflict(row.ID)
	}
	entriesSnapshot, instructions, err := forkV2Instructions(ctx, tx, sourceID, row.ID)
	if err != nil {
		return V2ForkResult{}, err
	}
	instructionEntries, err := json.Marshal(entriesSnapshot)
	if err != nil {
		return V2ForkResult{}, err
	}
	var lastCopiedSequence int64
	for _, entry := range entries[:end] {
		record, err := forkV2Record(entry, messageIDs)
		if err != nil {
			return V2ForkResult{}, fmt.Errorf("copy V2 fork message %q: %w", entry.ID, err)
		}
		lastCopiedSequence = sequences[entry.ID]
		if record != nil {
			if err := transcript.AppendNativeEvent(ctx, tx, row.ID, record, lastCopiedSequence); err != nil {
				return V2ForkResult{}, err
			}
			if bytes.Contains(entry.Native, []byte(media.SessionURI)) {
				if err := media.CopySessionRefs(ctx, tx, media.SessionOwner{ID: entry.ID}, messageIDs[entry.ID]); err != nil {
					return V2ForkResult{}, fmt.Errorf("copy V2 fork media: %w", err)
				}
			}
		}
	}
	event := V2MutationEvent{
		ID: eventID, Type: "session.forked", Created: now, Version: 2,
		Data: V2MutationData{
			SessionID: row.ID, ParentID: sourceID, Boundary: &boundary,
			Instructions: instructions, InstructionEntries: instructionEntries,
		},
	}
	// Copied rows reserve sequence slots through the boundary, including skipped active rows.
	if err := recordV2Sequence(ctx, tx, row.ID, lastCopiedSequence); err != nil {
		return V2ForkResult{}, err
	}
	notice, changed, noticeSeq, err := enqueueV2(ctx, tx, InboxItem{
		ID: "msg_fork_notice_" + row.ID, SessionID: row.ID, Type: "synthetic", Delivery: "steer",
		Time: InboxTime{Created: max(now+1, time.Now().UnixMilli())}, Payload: json.RawMessage(forkNotice),
	})
	if err != nil {
		return V2ForkResult{}, err
	}
	if !changed {
		return V2ForkResult{}, ErrInboxIDConflict
	}
	if err := tx.Commit(); err != nil {
		return V2ForkResult{}, fmt.Errorf("commit V2 fork: %w", err)
	}
	return V2ForkResult{Session: saved, Event: event, Notice: notice, NoticeSequence: noticeSeq}, nil
}

func forkV2Record(entry transcript.Entry, messageIDs map[string]string) (json.RawMessage, error) {
	raw := entry.Native
	if entry.Legacy != nil {
		if assistant := entry.Legacy.Info.Assistant; assistant != nil && assistant.Time.Completed == nil {
			return nil, nil
		}
		var err error
		raw, err = transcript.ProjectLegacy(*entry.Legacy, entry.LegacyPartTimes)
		if err != nil {
			return nil, err
		}
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, err
	}
	switch entry.Type {
	case "assistant":
		var timing struct{ Completed *float64 }
		if value := record["time"]; value != nil {
			if err := json.Unmarshal(value, &timing); err != nil {
				return nil, err
			}
		}
		if timing.Completed == nil {
			return nil, nil
		}
	case "shell", "compaction":
		var status string
		if value := record["status"]; value != nil {
			if err := json.Unmarshal(value, &status); err != nil {
				return nil, err
			}
		}
		if status == "" || status == "running" {
			return nil, nil
		}
	}
	if entry.Type == "compaction" && len(record["metadata"]) > 0 {
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(record["metadata"], &metadata); err != nil {
			return nil, err
		}
		_, hasSubagents := metadata["subagents"]
		_, hasBackground := metadata["background"]
		var keepID string
		_ = json.Unmarshal(metadata["keepID"], &keepID)
		rekeyed := messageIDs[keepID]
		if hasSubagents || hasBackground || rekeyed != "" {
			delete(metadata, "subagents")
			delete(metadata, "background")
			if rekeyed != "" {
				metadata["keepID"] = json.RawMessage(strconv.Quote(rekeyed))
			}
			if len(metadata) > 0 {
				encoded, err := json.Marshal(metadata)
				if err != nil {
					return nil, err
				}
				record["metadata"] = encoded
			} else {
				delete(record, "metadata")
			}
		}
	}
	record["id"] = json.RawMessage(strconv.Quote(messageIDs[entry.ID]))
	return json.Marshal(record)
}
