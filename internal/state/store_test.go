package state

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestStoreJobLifecycle(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()

	job := Job{
		ID:             "job-1",
		SourceServerID: "dead",
		TargetServerID: "live",
		Mode:           "dead_recovery",
	}
	if err := store.CreateJob(ctx, job); err != nil {
		t.Fatalf("CreateJob() error = %v", err)
	}
	if err := store.UpdateJob(ctx, "job-1", JobRunning, "preflight"); err != nil {
		t.Fatalf("UpdateJob() error = %v", err)
	}
	if err := store.AppendEvent(ctx, "job-1", "info", "preflight passed", map[string]string{"step": "preflight"}); err != nil {
		t.Fatalf("AppendEvent() error = %v", err)
	}

	got, err := store.GetJob(ctx, "job-1")
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	if got.Status != JobRunning || got.Checkpoint != "preflight" {
		t.Fatalf("unexpected job: %+v", got)
	}

	events, err := store.ListEvents(ctx, "job-1")
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}
	if len(events) != 1 || events[0].Message != "preflight passed" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestUpdateJobRequiresExistingJob(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()

	err = store.UpdateJob(ctx, "missing-job", JobRunning, "preflight")
	if !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("UpdateJob() error = %v, want %v", err, ErrJobNotFound)
	}
}

func TestAppendEventRequiresExistingJob(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()

	if err := store.AppendEvent(ctx, "missing-job", "info", "orphan", map[string]string{}); err == nil {
		t.Fatal("expected foreign key error for missing job")
	}
}

func TestProtectedJobsUseChronologicalUTCOrder(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for id, stamp := range map[string]string{
		"whole-second": "2026-10-01T00:00:00Z",
		"short":        "2026-10-01T00:00:00.1Z",
		"latest":       "2026-10-01T00:00:00.100001Z",
	} {
		if err = store.CreateJob(ctx, Job{ID: id, Status: JobSucceeded}); err != nil {
			t.Fatal(err)
		}
		if _, err = store.db.ExecContext(ctx, "UPDATE jobs SET updated_at = ? WHERE id = ?", stamp, id); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := store.ProtectedJobIDs(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ids["latest"]; !ok || len(ids) != 1 {
		t.Fatalf("wrong protected job: %v", ids)
	}
}

func TestDeleteJobRechecksWindowAfterFinishApply(t *testing.T) {
	ctx := t.Context()
	a, b, plan := claimFixture(t)
	if err := a.BeginApply(ctx, "unrelated", plan); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateJob(ctx, Job{ID: "recent", Status: JobSucceeded}); err != nil {
		t.Fatal(err)
	}
	ids, err := b.ProtectedJobIDs(ctx, 1)
	if _, protected := ids["unrelated"]; err != nil || protected {
		t.Fatalf("unexpected initial window %v, %v", ids, err)
	}
	if err := a.FinishApply(ctx, "unrelated", plan, "{}", "report"); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteJobOutsideWindow(ctx, "unrelated", 1); !errors.Is(err, ErrJobLocked) {
		t.Fatalf("expected protected job: %v", err)
	}
	if events, err := b.ListEvents(ctx, "unrelated"); err != nil || len(events) != 2 {
		t.Fatalf("lost job history %v: %v", events, err)
	}
	if err := b.DeleteJobOutsideWindow(ctx, "recent", 1); err != nil {
		t.Fatal(err)
	}
}
