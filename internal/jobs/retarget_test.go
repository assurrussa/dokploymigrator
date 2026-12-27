package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/assurrussa/dokploymigrator/internal/model"
	"github.com/assurrussa/dokploymigrator/internal/state"
)

func testApplyOptions() ApplyOptions {
	return ApplyOptions{SchemaHashApproval: testSchemaHash, ConfirmationText: applyConfirmationText}
}

type bindingDB struct {
	fakeDBAdapter
	bindings map[string]string
}

func (db *bindingDB) ApplyRetargetPlan(_ context.Context, p model.MigrationPlan, _ string) error {
	for _, row := range p.Rows {
		db.bindings[row.ID] = row.NewServerID
	}
	return nil
}

func (db *bindingDB) RollbackRetargetPlan(_ context.Context, p model.MigrationPlan, _ string) error {
	for _, row := range p.Rows {
		db.bindings[row.ID] = row.OldServerID
	}
	return nil
}

func TestRollbackOnlyReversesAppliedSelection(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, ctx)
	db := &bindingDB{bindings: map[string]string{testResourceID: testSourceServerID, testComposeID: testSourceServerID}}
	manager := NewManager(store, db, nil)
	full := testPlan()
	other := full.Rows[0]
	other.ID = testComposeID
	full.Rows = append(full.Rows, other)
	job := createTestJob(t, ctx, store, full)
	options := RollbackOptions{SchemaHashApproval: testSchemaHash}
	if err := manager.Rollback(ctx, job.ID, full, options); err == nil {
		t.Fatal("dry-run rollback succeeded")
	}
	selected := full
	selected.Rows = full.Rows[:1]
	if err := manager.Apply(ctx, job.ID, selected, testApplyOptions()); err != nil {
		t.Fatal(err)
	}
	db.bindings[other.ID] = testTargetServerID // independent transfer
	if err := manager.Apply(ctx, job.ID, full, testApplyOptions()); err == nil {
		t.Fatal("second apply succeeded")
	}
	unselected := full
	unselected.Rows = full.Rows[1:]
	for _, invalid := range []model.MigrationPlan{full, unselected} {
		if err := manager.Rollback(ctx, job.ID, invalid, options); err == nil {
			t.Fatal("rollback accepted unrelated rows")
		}
	}
	if db.bindings[testResourceID] != testTargetServerID || db.bindings[other.ID] != testTargetServerID {
		t.Fatal("rejected rollback changed bindings")
	}
	if err := manager.Rollback(ctx, job.ID, selected, options); err != nil {
		t.Fatal(err)
	}
	if db.bindings[testResourceID] != testSourceServerID || db.bindings[other.ID] != testTargetServerID {
		t.Fatal("rollback did not preserve independent transfer")
	}
	if err := manager.Rollback(ctx, job.ID, selected, options); err == nil {
		t.Fatal("second rollback succeeded")
	}
	if _, err := store.AppliedPlan(ctx, job.ID); err == nil {
		t.Fatal("rolled back selection still active")
	}
}

type rejectedWriteError struct{ error }

func (rejectedWriteError) BeforeCommit() bool { return true }

func TestRetargetRetryRequiresKnownRejection(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, ctx)
	db := &fakeDBAdapter{applyErr: rejectedWriteError{errors.New("approval required")}}
	manager := NewManager(store, db, nil)
	plan := testPlan()
	job := createTestJob(t, ctx, store, plan)
	if err := manager.Apply(ctx, job.ID, plan, testApplyOptions()); err == nil {
		t.Fatal("expected approval error")
	}
	db.rollbackErr, db.applyErr = db.applyErr, nil
	if err := manager.Apply(ctx, job.ID, plan, testApplyOptions()); err != nil {
		t.Fatal(err)
	}
	opts := RollbackOptions{SchemaHashApproval: testSchemaHash}
	if err := manager.Rollback(ctx, job.ID, plan, opts); err == nil {
		t.Fatal("expected approval error")
	}
	db.rollbackErr = errors.New("commit outcome unknown")
	if err := manager.Rollback(ctx, job.ID, plan, opts); !errors.Is(err, db.rollbackErr) {
		t.Fatalf("unexpected error %v", err)
	}
	db.rollbackErr = nil
	if err := manager.Rollback(ctx, job.ID, plan, opts); err == nil {
		t.Fatal("retry after uncertain commit")
	}
}

func TestLegacyJobWithoutVerifiedSelection(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, ctx)
	plan := testPlan()
	job := state.Job{
		ID: testJobID, SourceServerID: plan.SourceServerID, TargetServerID: plan.TargetServerID,
		Status: state.JobSucceeded, Checkpoint: "metadata-retarget-complete",
	}
	if err := store.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendEvent(ctx, job.ID, "info", dryRunPlanReadyEvent, plan); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveReport(ctx, job.ID, "{}", "legacy"); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, &fakeDBAdapter{}, nil)
	if err := manager.Rollback(ctx, job.ID, plan, RollbackOptions{SchemaHashApproval: testSchemaHash}); err == nil {
		t.Fatal("legacy rollback accepted")
	}
	if err := store.ReserveRecovery(ctx, job.ID); err == nil {
		t.Fatal("legacy recovery accepted")
	}
}
