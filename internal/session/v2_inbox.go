package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rotemmiz/opcode42/internal/media"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

// ErrInboxNotFound indicates that no pending item can change to the requested mode.
var ErrInboxNotFound = errors.New("pending inbox item not found")

// ErrInboxIDConflict indicates that another input or message owns the ID.
var ErrInboxIDConflict = errors.New("inbox ID already in use")

// InboxTime holds the creation timestamp of a native inbox item.
type InboxTime struct {
	Created int64 `json:"created"`
}

// InboxItem is the wire representation of a native inbox admission or pending item.
type InboxItem struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionID"`
	Type      string          `json:"type"`
	Delivery  string          `json:"delivery"`
	Time      InboxTime       `json:"time"`
	Payload   json.RawMessage `json:"payload"`
}

// EnqueueV2 inserts an item and reserves the enqueue event sequence atomically.
// Retrying the ID of a pending item or a delivered input returns its receipt.
func (s *Store) EnqueueV2(ctx context.Context, item InboxItem) (InboxItem, bool, int64, error) {
	return s.EnqueueV2WithUpdate(ctx, item, nil)
}

// EnqueueV2WithUpdate performs a related update in the transaction that admits
// an inbox item. The update also runs if the item already has a receipt.
func (s *Store) EnqueueV2WithUpdate(ctx context.Context, item InboxItem, update func(*sql.Tx) error) (InboxItem, bool, int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return InboxItem{}, false, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	receipt, changed, seq, err := enqueueV2(ctx, tx, item)
	if err != nil || !changed && update == nil {
		return receipt, changed, seq, err
	}
	if update != nil {
		if err := update(tx); err != nil {
			return InboxItem{}, false, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return InboxItem{}, false, 0, fmt.Errorf("commit V2 inbox admission: %w", err)
	}
	return receipt, changed, seq, nil
}

// EnqueueV2Command commits the configured selection and command input together.
func (s *Store) EnqueueV2Command(ctx context.Context, item InboxItem, agent string, model *V2ModelRef) ([]V2MutationEvent, int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	events, err := commitV2Revert(ctx, tx, item.SessionID)
	if err != nil {
		return nil, 0, err
	}
	if agent != "" {
		updates, err := selectV2Agent(ctx, tx, item.SessionID, agent)
		if err != nil {
			return nil, 0, err
		}
		events = append(events, updates...)
	}
	if model != nil {
		updates, err := selectV2Model(ctx, tx, item.SessionID, *model)
		if err != nil {
			return nil, 0, err
		}
		events = append(events, updates...)
	}
	_, changed, seq, err := enqueueV2(ctx, tx, item)
	if err != nil {
		return nil, 0, err
	}
	if !changed {
		return nil, 0, ErrInboxIDConflict
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, fmt.Errorf("commit V2 command admission: %w", err)
	}
	return events, seq, nil
}

func enqueueV2(ctx context.Context, tx *sql.Tx, item InboxItem) (InboxItem, bool, int64, error) {
	seq, err := currentV2Sequence(ctx, tx, item.SessionID)
	if err != nil {
		return InboxItem{}, false, 0, err
	}
	receipt, _, found, err := findV2InboxReceipt(ctx, tx, item)
	if err != nil || found {
		return receipt, false, 0, err
	}
	payload, blobs, err := media.SplitSessionPayload(ctx, item.Payload, item.Type)
	if err != nil {
		return InboxItem{}, false, 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_v2_inbox (id, session_id, type, created, payload, delivery)
		VALUES (?, ?, ?, ?, ?, ?)`, item.ID, item.SessionID, item.Type, item.Time.Created,
		string(payload), item.Delivery); err != nil {
		return InboxItem{}, false, 0, fmt.Errorf("insert V2 inbox item: %w", err)
	}
	if err := media.SaveSessionRefs(ctx, tx, media.SessionOwner{ID: item.ID, Inbox: true}, blobs, false); err != nil {
		return InboxItem{}, false, 0, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE session SET time_updated = MAX(time_updated, ?) WHERE id = ?", item.Time.Created, item.SessionID); err != nil {
		return InboxItem{}, false, 0, fmt.Errorf("touch V2 prompt session: %w", err)
	}
	if err := recordV2Sequence(ctx, tx, item.SessionID, seq+1); err != nil {
		return InboxItem{}, false, 0, err
	}
	return item, true, seq + 1, nil
}

// FindInboxReceiptV2 looks up an existing receipt before resolving attachments.
// Pending receipts can wake the execution loop when a retry requests resume.
func (s *Store) FindInboxReceiptV2(ctx context.Context, item InboxItem) (receipt InboxItem, pending, found bool, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return InboxItem{}, false, false, err
	}
	defer func() { _ = tx.Rollback() }()
	return findV2InboxReceipt(ctx, tx, item)
}

func findV2InboxReceipt(ctx context.Context, tx *sql.Tx, item InboxItem) (InboxItem, bool, bool, error) {
	receipt, err := scanV2Inbox(tx.QueryRowContext(ctx, `
		SELECT id, session_id, type, delivery, created, payload FROM session_v2_inbox WHERE id = ?`, item.ID))
	if err == nil {
		if receipt.SessionID != item.SessionID || receipt.Type != item.Type {
			return InboxItem{}, false, false, ErrInboxIDConflict
		}
		owner := media.SessionOwner{ID: receipt.ID, Inbox: true}
		receipt.Payload, err = media.ProjectSessionPayload(ctx, tx, owner, receipt.Payload, receipt.Type, false)
		if err != nil {
			return InboxItem{}, false, false, err
		}
		return receipt, true, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return InboxItem{}, false, false, fmt.Errorf("read V2 inbox receipt: %w", err)
	}
	receipt, err = v2InboxTranscriptReceipt(ctx, tx, item)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxItem{}, false, false, nil
	}
	return receipt, false, err == nil, err
}

func v2InboxTranscriptReceipt(ctx context.Context, tx *sql.Tx, item InboxItem) (InboxItem, error) {
	var sessionID, recordType string
	var native sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT session_id, type, native FROM session_transcript WHERE id = ?", item.ID).
		Scan(&sessionID, &recordType, &native)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxItem{}, err
	}
	if err != nil {
		return InboxItem{}, fmt.Errorf("read transcript for V2 inbox receipt: %w", err)
	}
	if sessionID != item.SessionID || recordType != item.Type || !native.Valid ||
		(recordType != "user" && recordType != "synthetic") {
		return InboxItem{}, ErrInboxIDConflict
	}
	type inputPayload struct {
		Text        string          `json:"text"`
		Description json.RawMessage `json:"description,omitempty"`
		Files       json.RawMessage `json:"files,omitempty"`
		Agents      json.RawMessage `json:"agents,omitempty"`
		Skills      json.RawMessage `json:"skills,omitempty"`
		Metadata    json.RawMessage `json:"metadata,omitempty"`
	}
	var record struct {
		Time InboxTime `json:"time"`
		inputPayload
	}
	payload, err := media.ProjectSessionPayload(ctx, tx, media.SessionOwner{ID: item.ID}, json.RawMessage(native.String), recordType, false)
	if err != nil {
		return InboxItem{}, err
	}
	if err := json.Unmarshal(payload, &record); err != nil {
		return InboxItem{}, fmt.Errorf("decode transcript for V2 inbox receipt: %w", err)
	}
	if recordType == "user" || (len(record.Description) != 0 && record.Description[0] != '"') {
		record.Description = nil
	}
	if recordType == "synthetic" {
		record.Files, record.Agents, record.Skills = nil, nil, nil
	}
	payload, err = json.Marshal(record.inputPayload)
	if err != nil {
		return InboxItem{}, fmt.Errorf("encode V2 inbox receipt payload: %w", err)
	}
	item.Time = record.Time
	item.Payload = payload
	return item, nil
}

// ListInboxV2 returns the pending items in admission order.
func (s *Store) ListInboxV2(ctx context.Context, sessionID string) ([]InboxItem, error) {
	return s.ListInboxMediaV2(ctx, sessionID, false)
}

// ListInboxMediaV2 optionally leaves media refs in the pending inbox items.
func (s *Store) ListInboxMediaV2(ctx context.Context, sessionID string, refs bool) ([]InboxItem, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM session WHERE id = ?)", sessionID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check V2 inbox session: %w", err)
	}
	if !exists {
		return nil, ErrNotFound
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, session_id, type, delivery, created, payload FROM session_v2_inbox
		WHERE session_id = ? ORDER BY sequence`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list V2 inbox: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := []InboxItem{}
	for rows.Next() {
		item, err := scanV2Inbox(rows)
		if err != nil {
			return nil, fmt.Errorf("read V2 inbox item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list V2 inbox: %w", err)
	}
	for i := range items {
		item := &items[i]
		owner := media.SessionOwner{ID: item.ID, Inbox: true}
		item.Payload, err = media.ProjectSessionPayload(ctx, tx, owner, item.Payload, item.Type, refs)
		if err != nil {
			return nil, err
		}
	}
	return items, tx.Commit()
}

// SetInboxDeliveryV2 changes a pending item's delivery and reserves its event sequence.
func (s *Store) SetInboxDeliveryV2(ctx context.Context, sessionID, inboxID, delivery string) (bool, int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	seq, err := currentV2Sequence(ctx, tx, sessionID)
	if err != nil {
		return false, 0, err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE session_v2_inbox SET delivery = ? WHERE session_id = ? AND id = ? AND delivery <> ?`,
		delivery, sessionID, inboxID, delivery)
	if err != nil {
		return false, 0, fmt.Errorf("update V2 inbox delivery: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, 0, err
	}
	if updated == 0 {
		return false, 0, ErrInboxNotFound
	}
	if err := commitV2InboxChange(ctx, tx, sessionID, seq+1); err != nil {
		return false, 0, err
	}
	return true, seq + 1, nil
}

// CancelInboxV2 cancels a pending item and reserves the cancel event sequence.
// Unavailable items leave the session unchanged.
func (s *Store) CancelInboxV2(ctx context.Context, sessionID, inboxID string) (bool, int64, error) {
	return s.finishInboxV2(ctx, sessionID, inboxID, nil, "")
}

// DeliverInboxV2 atomically removes a pending item, appends its native
// transcript record, and returns the last reserved event sequence.
func (s *Store) DeliverInboxV2(ctx context.Context, sessionID, inboxID string, record json.RawMessage) (bool, int64, error) {
	var envelope struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(record, &envelope); err != nil {
		return false, 0, fmt.Errorf("decode V2 inbox delivery record: %w", err)
	}
	if envelope.ID != inboxID || (envelope.Type != "user" && envelope.Type != "synthetic" && envelope.Type != "compaction") {
		return false, 0, errors.New("V2 inbox delivery requires a user, synthetic, or compaction record matching the inbox ID")
	}
	return s.finishInboxV2(ctx, sessionID, inboxID, record, envelope.Type)
}

func (s *Store) finishInboxV2(ctx context.Context, sessionID, inboxID string, record json.RawMessage, recordType string) (bool, int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	seq, err := currentV2Sequence(ctx, tx, sessionID)
	if err != nil {
		return false, 0, err
	}
	var itemType string
	var files sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT type, CASE WHEN ? = 'user' AND EXISTS (
			SELECT 1 FROM session_v2_media_ref WHERE inbox_id = item.id
		) THEN json_extract(payload, '$.files') END
		FROM session_v2_inbox AS item WHERE session_id = ? AND id = ?`,
		recordType, sessionID, inboxID).Scan(&itemType, &files)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("finish V2 inbox item: %w", err)
	}
	seq++
	if record != nil {
		if itemType != recordType {
			return false, 0, ErrInboxIDConflict
		}
		// A delivered input keeps its stored media even if the flag has since changed.
		if files.Valid {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(record, &fields); err != nil {
				return false, 0, err
			}
			fields["files"] = json.RawMessage(files.String)
			record, err = json.Marshal(fields)
			if err != nil {
				return false, 0, err
			}
		}
		// Compaction also reserves a start event for the running checkpoint.
		if recordType == "compaction" {
			seq++
		}
		if err := transcript.AppendNativeEvent(ctx, tx, sessionID, record, seq); err != nil {
			if errors.Is(err, transcript.ErrNativeRecordExists) {
				return false, 0, ErrInboxIDConflict
			}
			return false, 0, err
		}
		if files.Valid {
			if err := media.CopySessionRefs(ctx, tx, media.SessionOwner{ID: inboxID, Inbox: true}, inboxID); err != nil {
				return false, 0, fmt.Errorf("transfer V2 inbox media: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM session_v2_inbox WHERE session_id = ? AND id = ?", sessionID, inboxID); err != nil {
		return false, 0, fmt.Errorf("delete V2 inbox item: %w", err)
	}
	if err := commitV2InboxChange(ctx, tx, sessionID, seq); err != nil {
		return false, 0, err
	}
	return true, seq, nil
}

func scanV2Inbox(row interface{ Scan(...any) error }) (InboxItem, error) {
	var item InboxItem
	var payload string
	err := row.Scan(&item.ID, &item.SessionID, &item.Type, &item.Delivery, &item.Time.Created, &payload)
	item.Payload = json.RawMessage(payload)
	return item, err
}

func currentV2Sequence(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, sessionID string) (int64, error) {
	var seq int64
	err := db.QueryRowContext(ctx, `
		SELECT `+v2LastSequence+` FROM session
		LEFT JOIN session_v2_sequence AS sequence ON sequence.session_id = session.id
		WHERE session.id = ?`, sessionID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("read V2 session sequence: %w", err)
	}
	return seq, nil
}

func commitV2InboxChange(ctx context.Context, tx *sql.Tx, sessionID string, seq int64) error {
	if err := recordV2Sequence(ctx, tx, sessionID, seq); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit V2 inbox change: %w", err)
	}
	return nil
}
