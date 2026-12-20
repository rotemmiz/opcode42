package session

import (
	"context"
	"database/sql"
	"errors"
)

// V2SubagentJob is a recoverable generation of model-launched child work.
type V2SubagentJob struct {
	ReceiptID   string
	ChildID     string
	ParentID    string
	Agent       string
	Description string
	Started     int64
	CancelledAt *int64
}

// V2SubagentLaunch supplies the child selection, job, and first or follow-up prompt.
type V2SubagentLaunch struct {
	Parent   ReadRow
	Existing *ReadRow
	Model    *V2ModelRef
	Agent    string
	// Prepared means the child and its selection were saved before a prompt hook.
	Prepared bool
	Item     InboxItem
	Job      V2SubagentJob
}

// V2SubagentAdmission holds the committed records for publishing a child launch.
type V2SubagentAdmission struct {
	Child        ReadRow
	ChildCreated bool
	Events       []V2MutationEvent
	InboxSeq     int64
	Job          V2SubagentJob
	JobStarted   bool
}

// LaunchV2Subagent saves an optional new child, its prompt and job together.
func (s *Store) LaunchV2Subagent(ctx context.Context, input V2SubagentLaunch) (V2SubagentAdmission, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return V2SubagentAdmission{}, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := s.prepareV2Subagent(ctx, tx, input)
	if err != nil {
		return V2SubagentAdmission{}, err
	}
	_, changed, seq, err := enqueueV2(ctx, tx, input.Item)
	if err != nil || !changed {
		if err == nil {
			err = ErrInboxIDConflict
		}
		return V2SubagentAdmission{}, err
	}
	result.InboxSeq = seq
	write, err := tx.ExecContext(ctx, `
		INSERT INTO session_v2_subagent_job (receipt_id, prompt_id, child_id, parent_id, agent, description, started)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(child_id) WHERE cancelled_at IS NULL DO NOTHING`, input.Job.ReceiptID, input.Item.ID, input.Job.ChildID, input.Parent.ID,
		input.Job.Agent, input.Job.Description, input.Job.Started)
	if err != nil {
		return V2SubagentAdmission{}, err
	}
	count, err := write.RowsAffected()
	if err != nil {
		return V2SubagentAdmission{}, err
	}
	result.Job, result.JobStarted = input.Job, count != 0
	if !result.JobStarted {
		result.Job, err = scanV2SubagentJob(tx.QueryRowContext(ctx, selectV2SubagentJobs+" WHERE child_id = ? AND cancelled_at IS NULL", input.Job.ChildID))
		if err != nil {
			return V2SubagentAdmission{}, err
		}
	}
	return result, tx.Commit()
}

// PrepareV2Subagent saves a child and its selection before an admitted prompt
// hook that may separately read or update the session. The job and input still
// commit together through LaunchV2Subagent after the hook succeeds.
func (s *Store) PrepareV2Subagent(ctx context.Context, input V2SubagentLaunch) (V2SubagentAdmission, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return V2SubagentAdmission{}, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := s.prepareV2Subagent(ctx, tx, input)
	if err != nil {
		return V2SubagentAdmission{}, err
	}
	return result, tx.Commit()
}

func (s *Store) prepareV2Subagent(ctx context.Context, tx *sql.Tx, input V2SubagentLaunch) (V2SubagentAdmission, error) {
	parent, err := scanV2(tx.QueryRowContext(ctx, selectV2Columns+" WHERE session.id = ?", input.Parent.ID))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (parent.Slug != input.Parent.Slug ||
		parent.Time.Created != input.Parent.Time.Created || parent.Directory != input.Parent.Directory)) {
		return V2SubagentAdmission{}, ErrNotFound
	}
	if err != nil {
		return V2SubagentAdmission{}, err
	}
	return s.prepareV2SubagentChild(ctx, tx, parent, input)
}

func (s *Store) prepareV2SubagentChild(ctx context.Context, tx *sql.Tx, parent ReadRow, input V2SubagentLaunch) (V2SubagentAdmission, error) {
	var result V2SubagentAdmission
	childID := input.Job.ChildID
	if input.Existing == nil {
		if input.Prepared {
			return result, ErrNotFound
		}
		native := &NativeFields{TitlePresent: true}
		if parent.Native != nil {
			native.Metadata, native.Permissions = parent.Native.Metadata, parent.Native.Permissions
		}
		child := ReadRow{
			Info: Info{
				ID: childID, ParentID: parent.ID, Title: input.Job.Description, Agent: input.Agent,
				Directory: parent.Directory, Path: parent.Path, ProjectID: parent.ProjectID,
				Time: Time{Created: input.Job.Started, Updated: input.Job.Started},
			},
			HasAgent: true, Native: native,
		}
		if input.Model != nil {
			child.HasModel, child.ModelID, child.ProviderID = true, input.Model.ID, input.Model.ProviderID
			child.Native.Variant = input.Model.Variant
		}
		saved, inserted, err := s.saveV2(ctx, tx, child, nil, false, nil)
		if err == nil && !inserted {
			err = ErrInboxIDConflict
		}
		result.Child, result.ChildCreated = saved, inserted
		return result, err
	}
	child, err := scanV2(tx.QueryRowContext(ctx, selectV2Columns+" WHERE session.id = ?", childID))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (child.ParentID != parent.ID ||
		child.Slug != input.Existing.Slug || child.Time.Created != input.Existing.Time.Created ||
		child.Directory != input.Existing.Directory)) {
		return result, ErrNotFound
	}
	if err != nil {
		return result, err
	}
	result.Child = child
	if input.Prepared {
		return result, nil
	}
	result.Events, err = selectV2Agent(ctx, tx, childID, input.Agent)
	if err != nil || input.Model == nil {
		return result, err
	}
	modelEvents, err := selectV2Model(ctx, tx, childID, *input.Model)
	result.Events = append(result.Events, modelEvents...)
	return result, err
}

const selectV2SubagentJobs = `SELECT receipt_id, child_id, parent_id, agent, description, started, cancelled_at FROM session_v2_subagent_job`

func scanV2SubagentJob(row interface{ Scan(...any) error }) (V2SubagentJob, error) {
	var job V2SubagentJob
	err := row.Scan(&job.ReceiptID, &job.ChildID, &job.ParentID, &job.Agent, &job.Description, &job.Started, &job.CancelledAt)
	return job, err
}

// V2SubagentJob returns the oldest unfinished generation for a child.
func (s *Store) V2SubagentJob(ctx context.Context, childID string) (*V2SubagentJob, error) {
	job, err := scanV2SubagentJob(s.db.QueryRowContext(ctx,
		selectV2SubagentJobs+" WHERE child_id = ? ORDER BY started, receipt_id LIMIT 1", childID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &job, err
}

// ListV2SubagentJobs returns recoverable child jobs in launch order.
func (s *Store) ListV2SubagentJobs(ctx context.Context) ([]V2SubagentJob, error) {
	rows, err := s.db.QueryContext(ctx, selectV2SubagentJobs+" ORDER BY started, receipt_id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []V2SubagentJob
	for rows.Next() {
		job, err := scanV2SubagentJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// CancelV2SubagentJob records the explicit stop before the listener cancels work.
func (s *Store) CancelV2SubagentJob(ctx context.Context, childID string, now int64) (*V2SubagentJob, error) {
	job, err := scanV2SubagentJob(s.db.QueryRowContext(ctx, `
		UPDATE session_v2_subagent_job SET cancelled_at = ? WHERE child_id = ? AND cancelled_at IS NULL
		RETURNING receipt_id, child_id, parent_id, agent, description, started, cancelled_at`, now, childID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &job, err
}

// ReconcileV2SubagentJobs removes jobs that an earlier listener already drained
// as direct child work. A pending prompt or execution claim keeps its job.
func (s *Store) ReconcileV2SubagentJobs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM session_v2_subagent_job AS job
		WHERE NOT EXISTS (SELECT 1 FROM session_v2_execution_claim WHERE session_id = job.child_id)
		  AND EXISTS (SELECT 1 FROM session_transcript WHERE id = job.prompt_id AND session_id = job.child_id AND type = 'user')
		  AND EXISTS (SELECT 1 FROM session_v2_fields WHERE session_id = job.child_id AND time_idle >= job.started)`)
	return err
}
