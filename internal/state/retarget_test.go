package state

import (
	"path/filepath"
	"testing"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

func retargetFixture(t *testing.T) (*Store, model.MigrationPlan) {
	t.Helper()
	store, err := Open(t.Context(), filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	plan := model.MigrationPlan{
		ID: "plan", SchemaHash: "hash", SourceServerID: "a", TargetServerID: "b",
		Rows: []model.PlanRow{{Table: "compose", IDColumn: "composeId", ID: "example", OldServerID: "a", NewServerID: "b"}},
	}
	if err := store.CreateJob(t.Context(), Job{
		ID: "job", Status: JobPaused, Checkpoint: dryRunReady,
		SourceServerID: plan.SourceServerID, TargetServerID: plan.TargetServerID,
	}); err != nil {
		t.Fatal(err)
	}
	return store, plan
}

func TestFinishApplyAtomicFailure(t *testing.T) {
	ctx := t.Context()
	store, plan := retargetFixture(t)
	if err := store.BeginApply(ctx, "job", plan); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER stop_report BEFORE INSERT ON reports
		BEGIN SELECT RAISE(ABORT,'report failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishApply(ctx, "job", plan, "{}", "report"); err == nil {
		t.Fatal("expected report failure")
	}
	job, err := store.GetJob(ctx, "job")
	if err != nil || job.Status != JobRunning || job.Checkpoint != applyRunning {
		t.Fatalf("unexpected state %+v, %v", job, err)
	}
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM applied_plans`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unexpected applied records %d, %v", count, err)
	}
	if store.BeginApply(ctx, "job", plan) == nil || store.BeginRollback(ctx, "job", plan) == nil ||
		store.DeleteJob(ctx, "job") == nil {
		t.Fatal("unfinished apply allowed write or deletion")
	}
	events, err := store.ListEvents(ctx, "job")
	if err != nil || len(events) != 1 {
		t.Fatalf("expected only intent, got %v, %v", events, err)
	}
}

func TestExclusiveRetargetClaims(t *testing.T) {
	ctx := t.Context()
	store, plan := retargetFixture(t)
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- store.BeginApply(ctx, "job", plan) }()
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("expected exactly one apply: %v, %v", first, second)
	}
	if err := store.FinishApply(ctx, "job", plan, "{}", "report"); err != nil {
		t.Fatal(err)
	}
	go func() { results <- store.BeginRollback(ctx, "job", plan) }()
	go func() { results <- store.ReserveRecovery(ctx, "job") }()
	first, second = <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("expected rollback xor recovery: %v, %v", first, second)
	}
	if store.BeginRollback(ctx, "job", plan) == nil || store.ReserveRecovery(ctx, "job") == nil ||
		store.DeleteJob(ctx, "job") == nil {
		t.Fatal("active job allowed conflicting writes")
	}
}

func TestAppliedPlanAvailableDuringRecovery(t *testing.T) {
	ctx := t.Context()
	store, plan := retargetFixture(t)
	if err := store.BeginApply(ctx, "job", plan); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishApply(ctx, "job", plan, "{}", "report"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveRecovery(ctx, "job"); err != nil {
		t.Fatal(err)
	}
	if store.BeginRollback(ctx, "job", plan) == nil ||
		store.DeleteJob(ctx, "job") == nil {
		t.Fatal("recovery job changed")
	}
	got, err := store.AppliedPlan(ctx, "job")
	if err != nil || len(got.Rows) != 1 || got.Rows[0] != plan.Rows[0] {
		t.Fatalf("lost applied selection %v: %v", got, err)
	}
}
