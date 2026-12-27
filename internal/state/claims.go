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

const recoveryProgress = "recovery progress"

// Recovery and rollback always lock the durable selection. Apply locks its
// submitted subset in BeginApply, before a durable selection exists.
func (step transition) updateClaims(ctx context.Context, tx *sql.Tx, id string) error {
	if step.before == applyRunning && step.to == JobSucceeded {
		if err := supersedeOverlappingApplies(ctx, tx, id); err != nil {
			return err
		}
	}
	switch {
	case step.before == applyComplete:
		var data string
		if err := tx.QueryRowContext(ctx, `SELECT plan FROM applied_plans WHERE job_id = ?`, id).Scan(&data); err != nil {
			return fmt.Errorf("read selection for job %s: %w", id, err)
		}
		var plan model.MigrationPlan
		if err := json.Unmarshal([]byte(data), &plan); err != nil {
			return fmt.Errorf("decode selection for job %s: %w", id, err)
		}
		return claimResources(ctx, tx, id, plan.Rows)
	case step.before == recoveryReserved || (step.from == JobRunning && step.to != JobFailed):
		result, err := tx.ExecContext(ctx, `DELETE FROM resource_claims WHERE job_id = ?`, id)
		if err != nil {
			return fmt.Errorf("release resources for job %s: %w", id, err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count released resources for job %s: %w", id, err)
		}
		if n == 0 {
			return fmt.Errorf("job %s has no active resource claims", id)
		}
	}
	return nil
}

func claimResources(ctx context.Context, tx *sql.Tx, id string, rows []model.PlanRow) error {
	if len(rows) == 0 {
		return errors.New("empty resource selection")
	}
	for _, row := range rows {
		if row.Table == "" || row.ID == "" {
			return errors.New("missing resource table or ID")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO resource_claims (resource_table, resource_id, job_id) VALUES (?, ?, ?)`,
			row.Table, row.ID, id)
		if err != nil {
			return fmt.Errorf("cannot reserve %s/%s for job %s: %w", row.Table, row.ID, id, err)
		}
	}
	return nil
}

// CompleteRecovery publishes the final checkpoint and frees the selection
// atomically. The job itself remains reserved, permanently disallowing rollback.
func (s *Store) CompleteRecovery(ctx context.Context, id string, progress any) error {
	raw, err := json.Marshal(progress)
	if err != nil {
		return fmt.Errorf("encode recovery progress: %w", err)
	}
	var snapshot struct {
		Status string `json:"status"`
		Steps  []struct {
			Status string `json:"status"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return fmt.Errorf("decode recovery progress: %w", err)
	}
	if snapshot.Status != "completed" || len(snapshot.Steps) == 0 {
		return errors.New("expected completed recovery with steps")
	}
	for _, step := range snapshot.Steps {
		if step.Status != "done" {
			return errors.New("recovery has unfinished steps")
		}
	}
	return s.transition(ctx, id, transition{
		from: JobSucceeded, before: recoveryReserved, to: JobSucceeded, after: recoveryReserved,
		message: recoveryProgress, payload: json.RawMessage(raw),
	}, func(tx *sql.Tx) error {
		var failed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events
			WHERE job_id = ? AND message = ? AND json_extract(payload, '$.status') IN ('failed', 'completed'))`,
			id, recoveryProgress).Scan(&failed); err != nil {
			return fmt.Errorf("read recovery status: %w", err)
		}
		if failed {
			return errors.New("recovery already has a terminal checkpoint")
		}
		return nil
	})
}

// An old job cannot regain ownership merely because a resource later returns
// to its former destination. A single shared row invalidates the whole job.
// Run before releasing this apply's claims, in the same transaction as its report.
func supersedeOverlappingApplies(ctx context.Context, tx *sql.Tx, id string) error {
	now := formatTime(time.Now().UTC())
	rows, err := tx.QueryContext(ctx, `UPDATE jobs SET checkpoint = 'metadata-retarget-superseded'
		WHERE status = ? AND checkpoint = ? AND id != ?
		AND EXISTS (
			SELECT 1 FROM applied_plans p, json_each(p.plan, '$.rows') r
			JOIN resource_claims c ON c.resource_table = json_extract(r.value, '$.table')
				AND c.resource_id = json_extract(r.value, '$.id')
			WHERE p.job_id = jobs.id AND c.job_id = ?
		) RETURNING id`, JobSucceeded, applyComplete, id, id)
	if err != nil {
		return fmt.Errorf("supersede previous applies: %w", err)
	}
	defer rows.Close()
	var previous []string
	for rows.Next() {
		var prev string
		if err := rows.Scan(&prev); err != nil {
			return fmt.Errorf("scan superseded job: %w", err)
		}
		previous = append(previous, prev)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list superseded jobs: %w", err)
	}
	for _, prev := range previous {
		if _, err := tx.ExecContext(ctx, `INSERT INTO events (job_id, level, message, payload, created_at)
			VALUES (?, 'info', 'metadata retarget superseded', json_object('jobId', ?), ?)`, prev, id, now); err != nil {
			return fmt.Errorf("record superseded job %s: %w", prev, err)
		}
	}
	return nil
}
