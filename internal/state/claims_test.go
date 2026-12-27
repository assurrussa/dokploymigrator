package state

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

const (
	recoveryJob      = "restore"
	rollbackJob      = "undo"
	applyJob         = "write"
	finishedProgress = `{"status":"completed","steps":[{"status":"done"}]}`
)

func openClaimStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func claimFixture(t *testing.T) (first, second *Store, selection model.MigrationPlan) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claims.sqlite")
	a, b := openClaimStore(t, path), openClaimStore(t, path)
	ctx := t.Context()
	plan := model.MigrationPlan{
		ID: "selected", SchemaHash: "hash", SourceServerID: "old", TargetServerID: "new",
		Rows: []model.PlanRow{{Table: "compose", ID: "shared"}},
	}
	for _, id := range []string{recoveryJob, rollbackJob, applyJob, "unrelated"} {
		if err := a.CreateJob(ctx, Job{ID: id, Status: JobPaused, Checkpoint: dryRunReady}); err != nil {
			t.Fatal(err)
		}
		if id == recoveryJob {
			if err := a.BeginApply(ctx, id, plan); err != nil {
				t.Fatal(err)
			}
			if err := a.FinishApply(ctx, id, plan, "{}", "report"); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Simulate another completed apply recorded before supersession was
	// introduced. Claims must still protect these jobs across connections.
	if _, err := a.db.ExecContext(ctx, `UPDATE jobs SET status = ?, checkpoint = ? WHERE id = ?`,
		JobSucceeded, applyComplete, rollbackJob); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO applied_plans(job_id,plan)
		SELECT ?,plan FROM applied_plans WHERE job_id = ?`, rollbackJob, recoveryJob); err != nil {
		t.Fatal(err)
	}
	return a, b, plan
}

func TestRecoveryExcludesOnlyOverlappingRows(t *testing.T) {
	ctx := t.Context()
	a, b, plan := claimFixture(t)
	if err := a.ReserveRecovery(ctx, recoveryJob); err != nil {
		t.Fatal(err)
	}
	other := plan
	other.Rows = []model.PlanRow{{Table: "application", ID: "shared"}, {Table: plan.Rows[0].Table, ID: "different"}}
	partial := plan
	partial.Rows = append(partial.Rows[:0:0], other.Rows[0], plan.Rows[0])
	if b.BeginApply(ctx, applyJob, partial) == nil || b.BeginRollback(ctx, rollbackJob, plan) == nil ||
		b.ReserveRecovery(ctx, rollbackJob) == nil {
		t.Fatal("recovery did not exclude another writer")
	}
	if err := b.BeginApply(ctx, "unrelated", other); err != nil {
		t.Fatalf("non-overlapping rows were locked: %v", err)
	}
	if err := a.CompleteRecovery(ctx, recoveryJob, json.RawMessage(finishedProgress)); err != nil {
		t.Fatal(err)
	}
	if b.CompleteRecovery(ctx, recoveryJob, json.RawMessage(finishedProgress)) == nil ||
		b.BeginRollback(ctx, recoveryJob, plan) == nil {
		t.Fatal("completed recovery allowed a second completion or its own rollback")
	}
	events, err := b.ListEvents(ctx, recoveryJob)
	if err != nil || len(events) != 4 || events[3].Message != recoveryProgress || string(events[3].Payload) != finishedProgress {
		t.Fatalf("unexpected final journal %v, %v", events, err)
	}
	if err := b.BeginRollback(ctx, rollbackJob, plan); err != nil {
		t.Fatal(err)
	}
	if err := b.FinishRollback(ctx, rollbackJob, 1); err != nil {
		t.Fatal(err)
	}
	if err := a.BeginApply(ctx, applyJob, plan); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryAndRetargetRaceAcrossConnections(t *testing.T) {
	for _, direction := range []string{"apply", "rollback"} {
		t.Run(direction, func(t *testing.T) {
			a, b, plan := claimFixture(t)
			ctx := t.Context()
			rollback := direction == "rollback"
			begin := func() error {
				if rollback {
					return b.BeginRollback(ctx, rollbackJob, plan)
				}
				return b.BeginApply(ctx, applyJob, plan)
			}
			restore, write := make(chan error, 1), make(chan error, 1)
			go func() { restore <- a.ReserveRecovery(ctx, recoveryJob) }()
			go func() { write <- begin() }()
			x, y := <-restore, <-write
			if (x == nil) == (y == nil) {
				t.Fatalf("expected one writer: %v / %v", x, y)
			}
			if x == nil {
				if begin() == nil {
					t.Fatal("lost recovery claim")
				}
				return
			}
			if a.ReserveRecovery(ctx, recoveryJob) == nil {
				t.Fatal("lost write claim")
			}
			id := applyJob
			if rollback {
				id = rollbackJob
			}
			if err := b.FailRetarget(ctx, id, rollback, true, errors.New("rejected")); err != nil {
				t.Fatal(err)
			}
			if err := a.ReserveRecovery(ctx, recoveryJob); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUncertainWriteKeepsClaims(t *testing.T) {
	a, b, plan := claimFixture(t)
	ctx := t.Context()
	if err := b.BeginApply(ctx, applyJob, plan); err != nil {
		t.Fatal(err)
	}
	if err := b.FailRetarget(ctx, applyJob, false, false, errors.New("unknown outcome")); err != nil {
		t.Fatal(err)
	}
	job, err := a.GetJob(ctx, applyJob)
	if err != nil || job.Status != JobFailed || job.Checkpoint != "apply-retarget-uncertain" {
		t.Fatalf("unexpected state for uncertain apply: %+v, %v", job, err)
	}
	if !errors.Is(a.DeleteJob(ctx, applyJob), ErrJobLocked) || a.ReserveRecovery(ctx, recoveryJob) == nil {
		t.Fatal("uncertain write lost protection")
	}
	events, err := a.ListEvents(ctx, applyJob)
	if err != nil || len(events) != 2 {
		t.Fatalf("lost audit trail: %v, %v", events, err)
	}
}

func TestFailedRecoveryPreservesClaimsAndAudit(t *testing.T) {
	ctx := t.Context()
	a, b, plan := claimFixture(t)
	if err := a.ReserveRecovery(ctx, recoveryJob); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `CREATE TRIGGER stop_completion BEFORE INSERT ON events
		WHEN NEW.message = 'recovery progress' BEGIN SELECT RAISE(ABORT,'journal failure'); END`); err != nil {
		t.Fatal(err)
	}
	if a.CompleteRecovery(ctx, recoveryJob, json.RawMessage(finishedProgress)) == nil {
		t.Fatal("expected journal error")
	}
	if _, err := a.db.ExecContext(ctx, `DROP TRIGGER stop_completion`); err != nil {
		t.Fatal(err)
	}
	if b.BeginApply(ctx, applyJob, plan) == nil {
		t.Fatal("lost claim on journal error")
	}
	for _, data := range []string{
		`{"status":"completed"}`, `{"status":"completed","steps":[{"status":"running"}]}`, `{"status":"failed"}`,
	} {
		if a.CompleteRecovery(ctx, recoveryJob, json.RawMessage(data)) == nil {
			t.Fatal("accepted incomplete recovery")
		}
	}
	if err := a.AppendEvent(ctx, recoveryJob, "info", recoveryProgress, map[string]string{"status": "failed"}); err != nil {
		t.Fatal(err)
	}
	if a.CompleteRecovery(ctx, recoveryJob, json.RawMessage(finishedProgress)) == nil || b.BeginApply(ctx, applyJob, plan) == nil {
		t.Fatal("failed recovery lost claim")
	}
}

func TestUncertainRollbackBlocksOverlappingApply(t *testing.T) {
	ctx := t.Context()
	a, b, plan := claimFixture(t)
	if err := a.BeginRollback(ctx, rollbackJob, plan); err != nil {
		t.Fatal(err)
	}
	if err := a.FailRetarget(ctx, rollbackJob, true, false, errors.New("commit interrupted")); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(b.DeleteJob(ctx, rollbackJob), ErrJobLocked) || b.BeginApply(ctx, applyJob, plan) == nil {
		t.Fatal("uncertain rollback lost protection")
	}
}

func finishSelection(t *testing.T, s *Store, id string, plan model.MigrationPlan) {
	t.Helper()
	if err := s.BeginApply(t.Context(), id, plan); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishApply(t.Context(), id, plan, "{}", "report"); err != nil {
		t.Fatal(err)
	}
}

func TestOlderApplyCannotRegainOwnershipAfterReturn(t *testing.T) {
	ctx := t.Context()
	s, plan := retargetFixture(t)
	for _, id := range []string{"next", "return", "separate"} {
		if err := s.CreateJob(ctx, Job{ID: id, Status: JobPaused, Checkpoint: dryRunReady}); err != nil {
			t.Fatal(err)
		}
	}
	first := plan
	first.Rows = []model.PlanRow{plan.Rows[0], {Table: plan.Rows[0].Table, ID: "extra"}}
	finishSelection(t, s, "job", first)
	separate := plan
	separate.Rows = []model.PlanRow{{Table: "application", ID: plan.Rows[0].ID}}
	finishSelection(t, s, "separate", separate)
	plan.SourceServerID, plan.TargetServerID = "b", "c"
	plan.Rows[0].OldServerID, plan.Rows[0].NewServerID = "b", "c"
	if err := s.BeginApply(ctx, "next", plan); err != nil {
		t.Fatal(err)
	}
	if err := s.FailRetarget(ctx, "next", false, true, errors.New("no commit")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppliedPlan(ctx, "job"); err != nil {
		t.Fatal("failed write superseded owner", err)
	}
	finishSelection(t, s, "next", plan)
	plan.SourceServerID, plan.TargetServerID = "c", "b"
	plan.Rows[0].OldServerID, plan.Rows[0].NewServerID = "c", "b"
	finishSelection(t, s, "return", plan)
	if err := s.ReserveRecovery(ctx, "return"); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteRecovery(ctx, "return", json.RawMessage(finishedProgress)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"job", "next"} {
		job, err := s.GetJob(ctx, id)
		if err != nil || job.Status != JobSucceeded || job.Checkpoint != "metadata-retarget-superseded" {
			t.Fatalf("job %+v: %v", job, err)
		}
		if _, err := s.AppliedPlan(ctx, id); err == nil || s.ReserveRecovery(ctx, id) == nil || s.BeginRollback(ctx, id, first) == nil {
			t.Fatal("stale job still eligible", id)
		}
	}
	if err := s.BeginRollback(ctx, "separate", separate); err != nil {
		t.Fatal("unrelated job lost ownership", err)
	}
}

func TestSupersessionRollsBackWithReport(t *testing.T) {
	ctx := t.Context()
	a, b, plan := claimFixture(t)
	if err := b.BeginApply(ctx, applyJob, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(ctx, `CREATE TRIGGER reject_report BEFORE INSERT ON reports
		BEGIN SELECT RAISE(ABORT,'report failure'); END`); err != nil {
		t.Fatal(err)
	}
	if b.FinishApply(ctx, applyJob, plan, "{}", "report") == nil {
		t.Fatal("expected report failure")
	}
	for _, id := range []string{recoveryJob, rollbackJob} {
		if _, err := a.AppliedPlan(ctx, id); err != nil {
			t.Fatal("previous checkpoint was overwritten", err)
		}
		if a.ReserveRecovery(ctx, id) == nil {
			t.Fatal("uncertain job lost its claim")
		}
	}
	if _, err := b.db.ExecContext(ctx, `DROP TRIGGER reject_report`); err != nil {
		t.Fatal(err)
	}
	if err := b.FinishApply(ctx, applyJob, plan, "{}", "report"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{recoveryJob, rollbackJob} {
		if _, err := a.AppliedPlan(ctx, id); err == nil {
			t.Fatal("legacy apply was not superseded")
		}
		events, err := a.ListEvents(ctx, id)
		if err != nil || len(events) == 0 || events[len(events)-1].Message != "metadata retarget superseded" {
			t.Fatalf("missing event: %v", err)
		}
	}
}
