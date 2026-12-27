package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

const (
	dryRunReady       = "dry-run-ready"
	eventRowsKey      = "rows"
	applyComplete     = "metadata-retarget-complete"
	recoveryReserved  = "recovery-reserved"
	applyRunning      = "apply-retarget"
	rollbackRunning   = "rollback-retarget"
	applyUncertain    = "apply-retarget-uncertain"
	rollbackUncertain = "rollback-retarget-uncertain"
)

// AppliedPlan returns only the rows committed by a successful, still effective apply.
// Legacy jobs without a durable selection cannot authorize rollback or recovery.
func (s *Store) AppliedPlan(ctx context.Context, jobID string) (model.MigrationPlan, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT p.plan FROM applied_plans p JOIN jobs j ON p.job_id = j.id
		WHERE j.id = ? AND j.status = ? AND j.checkpoint IN (?, ?)`,
		jobID, JobSucceeded, applyComplete, recoveryReserved).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return model.MigrationPlan{}, fmt.Errorf("job %s has no verified active apply", jobID)
	}
	if err != nil {
		return model.MigrationPlan{}, fmt.Errorf("read applied plan for job %s: %w", jobID, err)
	}
	var plan model.MigrationPlan
	if err := json.Unmarshal([]byte(data), &plan); err != nil {
		return model.MigrationPlan{}, fmt.Errorf("decode applied plan for job %s: %w", jobID, err)
	}
	if len(plan.Rows) == 0 || plan.ID == "" || plan.SchemaHash == "" {
		return model.MigrationPlan{}, fmt.Errorf("job %s has an incomplete applied plan", jobID)
	}
	return plan, nil
}

type transition struct {
	from, to      JobStatus
	before, after string
	message       string
	payload       any
	failure       bool
}

// A committed start closes the retry window before calling PostgreSQL. If the
// process dies or finalization fails, the start event retains the exact intent.
func (s *Store) transition(ctx context.Context, id string, step transition, save func(*sql.Tx) error) error {
	data, err := json.Marshal(step.payload)
	if err != nil {
		return fmt.Errorf("marshal transition event: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("start transition: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := formatTime(time.Now().UTC())
	hasSelection := step.before == applyComplete || step.before == rollbackRunning || step.before == recoveryReserved
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET status = ?, checkpoint = ?, updated_at = ?
		WHERE id = ? AND status = ? AND checkpoint = ?
		AND EXISTS(SELECT 1 FROM applied_plans WHERE job_id = ?) = ?`,
		step.to, step.after, now, id, step.from, step.before, id, hasSelection)
	if err != nil {
		return fmt.Errorf("transition job %s: %w", id, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("transition job %s rows affected: %w", id, err)
	}
	if count != 1 {
		return fmt.Errorf("job %s cannot enter %s: expected %s/%s with matching apply history", id, step.after, step.from, step.before)
	}
	if err := step.updateClaims(ctx, tx, id); err != nil {
		return err
	}
	if save != nil {
		if err := save(tx); err != nil {
			return err
		}
	}
	level := "info"
	if step.failure {
		level = "error"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events (job_id, level, message, payload, created_at) VALUES (?, ?, ?, ?, ?)`,
		id, level, step.message, string(data), now); err != nil {
		return fmt.Errorf("record transition: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transition: %w", err)
	}
	return nil
}

// ReserveRecovery permanently excludes metadata rollback once restoration starts.
func (s *Store) ReserveRecovery(ctx context.Context, jobID string) error {
	return s.transition(ctx, jobID, transition{
		from: JobSucceeded, before: applyComplete, to: JobSucceeded, after: recoveryReserved,
		message: "recovery reserved", payload: struct{}{},
	}, nil)
}

// BeginApply claims a reviewed dry-run for one write attempt.
func (s *Store) BeginApply(ctx context.Context, id string, plan model.MigrationPlan) error {
	return s.transition(ctx, id, transition{
		from: JobPaused, before: dryRunReady, to: JobRunning, after: applyRunning,
		message: "applying metadata retarget", payload: map[string]any{eventRowsKey: len(plan.Rows), "plan": plan},
	}, func(tx *sql.Tx) error {
		return claimResources(ctx, tx, id, plan.Rows)
	})
}

// FinishApply commits the exact selection, report, audit and success together.
func (s *Store) FinishApply(ctx context.Context, id string, plan model.MigrationPlan, report, markdown string) error {
	return s.transition(ctx, id, transition{
		from: JobRunning, before: applyRunning, to: JobSucceeded, after: applyComplete,
		message: "report saved", payload: struct{}{},
	}, func(tx *sql.Tx) error {
		data, err := json.Marshal(plan)
		if err != nil {
			return fmt.Errorf("marshal applied plan: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO applied_plans (job_id, plan) VALUES (?, ?)`, id, string(data)); err != nil {
			return fmt.Errorf("record applied plan: %w", err)
		}
		if _, err := tx.ExecContext(ctx, upsertReportSQL, id, report, markdown, formatTime(time.Now().UTC())); err != nil {
			return fmt.Errorf("save report: %w", err)
		}
		return nil
	})
}

// BeginRollback claims the successful apply before reversing its selected rows.
func (s *Store) BeginRollback(ctx context.Context, id string, plan model.MigrationPlan) error {
	return s.transition(ctx, id, transition{
		from: JobSucceeded, before: applyComplete, to: JobRunning, after: rollbackRunning,
		message: "applying metadata rollback", payload: map[string]any{eventRowsKey: len(plan.Rows), "plan": plan},
	}, nil)
}

// FinishRollback records the reversal and closes the job.
func (s *Store) FinishRollback(ctx context.Context, id string, rows int) error {
	return s.transition(ctx, id, transition{
		from: JobRunning, before: rollbackRunning, to: JobRolledBack, after: "metadata-rollback-complete",
		message: "metadata rollback applied", payload: map[string]int{eventRowsKey: rows},
	}, nil)
}

// FailRetarget closes the attempt even if PostgreSQL's commit outcome is uncertain.
func (s *Store) FailRetarget(ctx context.Context, id string, rollback, retryable bool, cause error) error {
	checkpoint, message := applyRunning, "metadata retarget failed"
	next, after := JobFailed, applyUncertain
	if rollback {
		checkpoint, message = rollbackRunning, "metadata rollback failed"
		after = rollbackUncertain
	}
	if retryable {
		next, after = JobPaused, dryRunReady
		if rollback {
			next, after = JobSucceeded, applyComplete
		}
	}
	return s.transition(ctx, id, transition{
		from: JobRunning, before: checkpoint, to: next, after: after, failure: true,
		message: message, payload: map[string]string{"error": cause.Error()},
	}, nil)
}
