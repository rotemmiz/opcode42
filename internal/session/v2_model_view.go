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
)

// SelectV2Model updates the model, transcript and event sequence together.
func (s *Store) SelectV2Model(ctx context.Context, sessionID string, model V2ModelRef) ([]V2MutationEvent, error) {
	return s.updateV2Projection(ctx, func(tx *sql.Tx) ([]V2MutationEvent, error) {
		return selectV2Model(ctx, tx, sessionID, model)
	})
}

func selectV2Model(ctx context.Context, tx *sql.Tx, sessionID string, model V2ModelRef) ([]V2MutationEvent, error) {
	var modelID, providerID, variant sql.NullString
	err := tx.QueryRowContext(ctx, `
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

	created := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE session SET model_id = ?, provider_id = ?, time_updated = ? WHERE id = ?`,
		model.ID, model.ProviderID, created, sessionID); err != nil {
		return nil, fmt.Errorf("project V2 model selection: %w", err)
	}
	data := V2MutationData{SessionID: sessionID, Model: &model}
	if previous != nil {
		data.Previous = previous
	}
	events, err := recordV2Selection(ctx, tx, "session.model.selected", "model-switched", created, data)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_v2_fields (session_id, title_present, model_variant) VALUES (?, 1, ?)
		ON CONFLICT(session_id) DO UPDATE SET model_variant = excluded.model_variant`, sessionID, model.Variant); err != nil {
		return nil, fmt.Errorf("project V2 model variant: %w", err)
	}
	return events, nil
}

// SelectV2Agent updates the agent, transcript and event sequence together.
func (s *Store) SelectV2Agent(ctx context.Context, sessionID, agent string) ([]V2MutationEvent, error) {
	return s.updateV2Projection(ctx, func(tx *sql.Tx) ([]V2MutationEvent, error) {
		return selectV2Agent(ctx, tx, sessionID, agent)
	})
}

func selectV2Agent(ctx context.Context, tx *sql.Tx, sessionID, agent string) ([]V2MutationEvent, error) {
	var previous sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT agent FROM session WHERE id = ?`, sessionID).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read V2 agent selection: %w", err)
	}
	if previous.Valid && previous.String == agent {
		return nil, nil
	}
	created := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE session SET agent = ?, time_updated = ? WHERE id = ?`, agent, created, sessionID); err != nil {
		return nil, fmt.Errorf("project V2 agent selection: %w", err)
	}
	data := V2MutationData{SessionID: sessionID, Agent: &agent}
	if previous.Valid {
		data.Previous = previous.String
	}
	return recordV2Selection(ctx, tx, "session.agent.selected", "agent-switched", created, data)
}

func recordV2Selection(ctx context.Context, tx *sql.Tx, kind, messageType string, created int64, data V2MutationData) ([]V2MutationEvent, error) {
	eventID := id.Ascending(id.Event)
	message, err := v2MutationMessage(eventID, messageType, created, data)
	if err != nil {
		return nil, err
	}
	return recordV2Projection(ctx, tx, V2MutationEvent{
		ID: eventID, Type: kind, Created: created, Version: 1, Data: data,
	}, message)
}

func v2MutationMessage(eventID, messageType string, created int64, data V2MutationData) (json.RawMessage, error) {
	record := struct {
		ID   string           `json:"id"`
		Type string           `json:"type"`
		Time map[string]int64 `json:"time"`
		V2MutationData
	}{"msg_" + eventID[len("evt_"):], messageType, map[string]int64{"created": created}, data}
	record.SessionID = ""
	return json.Marshal(record)
}

// ViewV2 advances the viewed marker for an already observed idle timestamp.
func (s *Store) ViewV2(ctx context.Context, sessionID string, observed float64) ([]V2MutationEvent, error) {
	return s.updateV2Projection(ctx, func(tx *sql.Tx) ([]V2MutationEvent, error) {
		return viewV2(ctx, tx, sessionID, observed)
	})
}

func viewV2(ctx context.Context, tx *sql.Tx, sessionID string, observed float64) ([]V2MutationEvent, error) {
	var idle, viewed sql.NullFloat64
	err := tx.QueryRowContext(ctx, `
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
	return recordV2Projection(ctx, tx, V2MutationEvent{
		Type: "session.viewed", Created: time.Now().UnixMilli(), Version: 1,
		Data: V2MutationData{SessionID: sessionID, Idle: &observed},
	})
}

func recordV2Projection(ctx context.Context, tx *sql.Tx, event V2MutationEvent, records ...json.RawMessage) ([]V2MutationEvent, error) {
	sessionID := event.Data.SessionID
	seq, err := currentV2Sequence(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	event.Sequence = seq + 1
	if err := appendV2Projection(ctx, tx, sessionID, records, event.Sequence); err != nil {
		return nil, err
	}
	if err := recordV2Sequence(ctx, tx, sessionID, event.Sequence); err != nil {
		return nil, err
	}
	return []V2MutationEvent{event}, nil
}

func (s *Store) updateV2Projection(ctx context.Context, update func(*sql.Tx) ([]V2MutationEvent, error)) ([]V2MutationEvent, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	events, err := update(tx)
	if err != nil || len(events) == 0 {
		return events, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit V2 %s: %w", events[0].Type, err)
	}
	return events, nil
}
