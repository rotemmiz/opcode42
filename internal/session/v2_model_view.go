package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

// SelectV2Model updates the model, transcript and event sequence together.
func (s *Store) SelectV2Model(ctx context.Context, sessionID string, model V2ModelRef) ([]V2MutationEvent, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var modelID, providerID, variant sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT session.model_id, session.provider_id, native.model_variant FROM session
		LEFT JOIN session_v2_fields AS native ON native.session_id = session.id WHERE session.id = ?`, sessionID).
		Scan(&modelID, &providerID, &variant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read V2 model selection: %w", err)
	}
	var previous *V2ModelRef
	if modelID.Valid && providerID.Valid {
		if !variant.Valid {
			variant.String = "default"
		}
		requestedVariant := "default"
		if model.Variant != nil {
			requestedVariant = *model.Variant
		}
		if modelID.String == model.ID && providerID.String == model.ProviderID && variant.String == requestedVariant {
			return nil, nil
		}
		previous = &V2ModelRef{ID: modelID.String, ProviderID: providerID.String, Variant: &variant.String}
	}

	eventID := id.Ascending(id.Event)
	created := time.Now().UnixMilli()
	message, err := json.Marshal(struct {
		ID       string           `json:"id"`
		Type     string           `json:"type"`
		Time     map[string]int64 `json:"time"`
		Model    V2ModelRef       `json:"model"`
		Previous *V2ModelRef      `json:"previous,omitempty"`
	}{"msg_" + eventID[len("evt_"):], "model-switched", map[string]int64{"created": created}, model, previous})
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session SET model_id = ?, provider_id = ?, time_updated = ? WHERE id = ?`,
		model.ID, model.ProviderID, created, sessionID); err != nil {
		return nil, fmt.Errorf("project V2 model selection: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_v2_fields (session_id, title_present, model_variant) VALUES (?, 1, ?)
		ON CONFLICT(session_id) DO UPDATE SET model_variant = excluded.model_variant`, sessionID, model.Variant); err != nil {
		return nil, fmt.Errorf("project V2 model variant: %w", err)
	}
	event, err := commitV2Projection(ctx, tx, V2MutationEvent{
		ID: eventID, Type: "session.model.selected", Created: created, Version: 1,
		Data: V2MutationData{SessionID: sessionID, Model: &model, Previous: previous},
	}, message)
	return event, err
}

// ViewV2 advances the viewed marker for an already observed idle timestamp.
func (s *Store) ViewV2(ctx context.Context, sessionID string, observed float64) ([]V2MutationEvent, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var idle, viewed sql.NullFloat64
	err = tx.QueryRowContext(ctx, `
		SELECT native.time_idle, native.time_viewed FROM session
		LEFT JOIN session_v2_fields AS native ON native.session_id = session.id WHERE session.id = ?`, sessionID).
		Scan(&idle, &viewed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read V2 viewed marker: %w", err)
	}
	observed = math.Trunc(observed)
	if !idle.Valid || observed > idle.Float64 || viewed.Valid && observed <= viewed.Float64 {
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session_v2_fields SET time_viewed = ? WHERE session_id = ?`, observed, sessionID); err != nil {
		return nil, fmt.Errorf("project V2 viewed marker: %w", err)
	}
	return commitV2Projection(ctx, tx, V2MutationEvent{
		Type: "session.viewed", Created: time.Now().UnixMilli(), Version: 1,
		Data: V2MutationData{SessionID: sessionID, Idle: &observed},
	})
}

func commitV2Projection(ctx context.Context, tx *sql.Tx, event V2MutationEvent, records ...json.RawMessage) ([]V2MutationEvent, error) {
	sessionID := event.Data.SessionID
	seq, err := currentV2Sequence(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := transcript.AppendNativeBatch(ctx, tx, sessionID, records); err != nil {
		return nil, err
	}
	event.Sequence = seq + 1
	if err := recordV2Sequence(ctx, tx, sessionID, event.Sequence); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit V2 %s: %w", event.Type, err)
	}
	return []V2MutationEvent{event}, nil
}
