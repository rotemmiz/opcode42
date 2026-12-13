package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrV2ExecutionClaimChanged means another listener claimed or finished the execution.
var ErrV2ExecutionClaimChanged = errors.New("V2 execution claim changed")

// V2ExecutionClaim identifies the listener responsible for a started turn.
type V2ExecutionClaim struct {
	SessionID  string
	ID         string
	OwnerPID   int
	OwnerStart string
	Attempts   int
	RestartID  string
}

const selectV2ExecutionClaims = `
	SELECT session_id, id, owner_pid, owner_start, attempts, restart_id
	FROM session_v2_execution_claim`

// GetV2ExecutionClaim reads the current claim, if there is one.
func (s *Store) GetV2ExecutionClaim(ctx context.Context, sessionID string) (*V2ExecutionClaim, error) {
	claim, err := scanV2ExecutionClaim(s.db.QueryRowContext(ctx, selectV2ExecutionClaims+" WHERE session_id = ?", sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &claim, nil
}

// ListV2ExecutionClaims reads the executions that have yet to reach a terminal outcome.
func (s *Store) ListV2ExecutionClaims(ctx context.Context) ([]V2ExecutionClaim, error) {
	rows, err := s.db.QueryContext(ctx, selectV2ExecutionClaims+" ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var claims []V2ExecutionClaim
	for rows.Next() {
		claim, err := scanV2ExecutionClaim(rows)
		if err != nil {
			return nil, err
		}
		claims = append(claims, claim)
	}
	return claims, rows.Err()
}

func scanV2ExecutionClaim(row interface{ Scan(...any) error }) (V2ExecutionClaim, error) {
	var claim V2ExecutionClaim
	err := row.Scan(&claim.SessionID, &claim.ID, &claim.OwnerPID, &claim.OwnerStart, &claim.Attempts, &claim.RestartID)
	return claim, err
}

// ClaimV2ExecutionRecovery transfers the observed claim and admits the restart
// notice together. If another listener took over meanwhile, it wins the claim.
func (s *Store) ClaimV2ExecutionRecovery(ctx context.Context, claim V2ExecutionClaim, previous string, notice *InboxItem) (bool, int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := writeV2ExecutionClaim(ctx, tx, claim, previous); err != nil {
		return false, 0, err
	}
	var changed bool
	var seq int64
	if notice != nil {
		_, changed, seq, err = enqueueV2(ctx, tx, *notice)
		if err != nil {
			return false, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, 0, fmt.Errorf("commit V2 execution recovery: %w", err)
	}
	return changed, seq, nil
}

func writeV2ExecutionClaim(ctx context.Context, tx *sql.Tx, claim V2ExecutionClaim, previous string) error {
	var result sql.Result
	var err error
	if previous == "" {
		result, err = tx.ExecContext(ctx, `
			INSERT INTO session_v2_execution_claim (session_id, id, owner_pid, owner_start, attempts, restart_id)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(session_id) DO NOTHING`,
			claim.SessionID, claim.ID, claim.OwnerPID, claim.OwnerStart, claim.Attempts, claim.RestartID)
	} else {
		result, err = tx.ExecContext(ctx, `
			UPDATE session_v2_execution_claim SET id = ?, owner_pid = ?, owner_start = ?, attempts = ?, restart_id = ?
			WHERE session_id = ? AND id = ?`,
			claim.ID, claim.OwnerPID, claim.OwnerStart, claim.Attempts, claim.RestartID, claim.SessionID, previous)
	}
	if err != nil {
		return fmt.Errorf("write V2 execution claim: %w", err)
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return ErrV2ExecutionClaimChanged
	}
	return err
}
