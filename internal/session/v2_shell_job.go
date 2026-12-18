package session

import (
	"context"
	"fmt"
)

// V2ShellJob holds the information needed to report a detached shell if its
// process is lost. Live process details remain with the shell manager.
type V2ShellJob struct {
	ShellID    string
	SessionID  string
	ReceiptID  string
	Command    string
	Created    int64
	OwnerPID   int
	OwnerStart string
	Cancelled  bool
}

// TrackV2ShellJobs records detached work and its optional session-wide
// background note together. An adopted job moves to the new listener.
func (s *Store) TrackV2ShellJobs(ctx context.Context, jobs []V2ShellJob, note *InboxItem) (int64, error) {
	return s.trackBackgroundJobs(ctx, jobs, nil, note)
}

// BackgroundV2Jobs moves the selected jobs and admits the session's notice in one transaction.
func (s *Store) BackgroundV2Jobs(ctx context.Context, shells []V2ShellJob, scripts []string, note InboxItem) (int64, error) {
	return s.trackBackgroundJobs(ctx, shells, scripts, &note)
}

func (s *Store) trackBackgroundJobs(ctx context.Context, jobs []V2ShellJob, scripts []string, note *InboxItem) (int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, job := range jobs {
		result, err := tx.ExecContext(ctx, `
			INSERT INTO session_v2_shell_job (shell_id, session_id, receipt_id, command, created, owner_pid, owner_start)
			SELECT ?, ?, ?, ?, ?, ?, ?
			WHERE NOT EXISTS (SELECT 1 FROM session_v2_inbox WHERE id = ?)
			  AND NOT EXISTS (SELECT 1 FROM session_transcript WHERE id = ?)
			ON CONFLICT(shell_id) DO UPDATE SET owner_pid = excluded.owner_pid, owner_start = excluded.owner_start
			WHERE session_id = excluded.session_id AND receipt_id = excluded.receipt_id`,
			job.ShellID, job.SessionID, job.ReceiptID, job.Command, job.Created, job.OwnerPID, job.OwnerStart,
			job.ReceiptID, job.ReceiptID)
		if err != nil {
			return 0, fmt.Errorf("record V2 shell job: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if count != 1 {
			return 0, ErrInboxIDConflict
		}
	}
	for _, script := range scripts {
		result, err := tx.ExecContext(ctx, `
			UPDATE session_v2_codemode_job SET backgrounded = 1
			WHERE id = ? AND session_id = ? AND status = 'running' AND backgrounded = 0`, script, note.SessionID)
		if err != nil {
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if count != 1 {
			return 0, fmt.Errorf("move Code Mode job %s to the background: %w", script, ErrInboxIDConflict)
		}
	}
	var seq int64
	if note != nil {
		_, changed, next, err := enqueueV2(ctx, tx, *note)
		if err != nil {
			return 0, err
		}
		if !changed {
			return 0, ErrInboxIDConflict
		}
		seq = next
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit V2 shell jobs: %w", err)
	}
	return seq, nil
}

// ListV2ShellJobs returns job receipts that have yet to enter the inbox.
func (s *Store) ListV2ShellJobs(ctx context.Context) ([]V2ShellJob, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT shell_id, session_id, receipt_id, command, created, owner_pid, owner_start, cancelled
		FROM session_v2_shell_job ORDER BY created, receipt_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []V2ShellJob
	for rows.Next() {
		var job V2ShellJob
		if err := rows.Scan(&job.ShellID, &job.SessionID, &job.ReceiptID, &job.Command,
			&job.Created, &job.OwnerPID, &job.OwnerStart, &job.Cancelled); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// CancelV2ShellJob records a caller's explicit stop until its notice is admitted.
func (s *Store) CancelV2ShellJob(ctx context.Context, job V2ShellJob) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE session_v2_shell_job SET cancelled = 1
		WHERE shell_id = ? AND receipt_id = ? AND owner_pid = ? AND owner_start = ?`,
		job.ShellID, job.ReceiptID, job.OwnerPID, job.OwnerStart)
	return err
}

// RecoverV2ShellJob admits a lost job's notice only while the observed job row
// still belongs to the same listener. A concurrent takeover wins over recovery.
func (s *Store) RecoverV2ShellJob(ctx context.Context, job V2ShellJob, item InboxItem) (bool, int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `
		DELETE FROM session_v2_shell_job WHERE shell_id = ? AND receipt_id = ? AND owner_pid = ? AND owner_start = ?`,
		job.ShellID, job.ReceiptID, job.OwnerPID, job.OwnerStart)
	if err != nil {
		return false, 0, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return false, 0, err
	}
	_, changed, seq, err := enqueueV2(ctx, tx, item)
	if err != nil {
		return false, 0, err
	}
	if err := tx.Commit(); err != nil {
		return false, 0, fmt.Errorf("commit recovered shell notice: %w", err)
	}
	return changed, seq, nil
}
