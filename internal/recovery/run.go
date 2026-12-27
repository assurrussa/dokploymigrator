package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"
)

const (
	completed    = "completed"
	failed       = "failed"
	running      = "running"
	journalEvent = "recovery progress"
)

// Progress reports only durable checkpoints. A missing final event is not success.
type Progress struct {
	Status string `json:"status"`
	Steps  []Step `json:"steps"`
}

// Run downloads and validates the whole selection, then exclusively claims this
// apply and records each intent before executing it. Interrupted steps need review.
func (e *Engine) Run(ctx context.Context, req Request) (Progress, error) {
	if req.ConfirmationText != "RESTORE" || req.Digest == "" {
		return Progress{}, errors.New("review preview and type RESTORE")
	}
	if !e.lock.TryLock() {
		return Progress{}, errors.New("another recovery is in progress")
	}
	defer e.lock.Unlock()
	p, err := e.reviewed(ctx, req)
	if err != nil {
		return Progress{}, err
	}
	files := map[int]*os.File{}
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	if err = e.stage(ctx, p, files); err != nil {
		return Progress{}, err
	}
	// Re-check target occupancy, ownership, schedules and object versions after staging.
	if _, err = e.reviewed(ctx, req); err != nil {
		return Progress{}, err
	}
	if err = e.store.ReserveRecovery(ctx, req.JobID); err != nil {
		return Progress{}, errors.New("cannot reserve recovery")
	}
	return e.runSteps(ctx, p, req.SchemaHashApproval, files)
}

func (e *Engine) reviewed(ctx context.Context, req Request) (Preview, error) {
	p, err := e.Preview(ctx, req)
	if err != nil {
		return Preview{}, err
	}
	if len(p.Blockers) != 0 || len(p.Steps) == 0 || p.Digest == "" || p.Digest != req.Digest {
		return Preview{}, errors.New("blocked or changed recovery, review a fresh preview")
	}
	return p, nil
}

func (e *Engine) runSteps(ctx context.Context, p Preview, approval string, files map[int]*os.File) (Progress, error) {
	progress := Progress{Status: running, Steps: p.Steps}
	for i, step := range p.Steps {
		progress.Steps[i].Status = running
		if err := e.record(ctx, p.JobID, progress); err != nil {
			return progress, err
		}
		err := e.db.ValidateRecovery(ctx, p.plan, approval)
		if err == nil {
			if files[i] == nil {
				err = e.execute(ctx, p.TargetServerID, step, nil)
			} else {
				err = e.execute(ctx, p.TargetServerID, step, files[i])
			}
		}
		if err != nil {
			progress.Steps[i].Status = failed
			progress.Status = failed
			return progress, e.record(ctx, p.JobID, progress)
		}
		progress.Steps[i].Status = "done"
	}
	progress.Status = completed
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := e.store.CompleteRecovery(save, p.JobID, progress); err != nil {
		return Progress{}, errors.New("cannot confirm recovery completion, reconcile target manually")
	}
	return progress, nil
}

func (e *Engine) record(ctx context.Context, id string, progress Progress) error {
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := e.store.AppendEvent(save, id, "info", journalEvent, progress); err != nil {
		return errors.New("cannot save recovery progress, reconcile target manually")
	}
	return nil
}

// Status returns the most recent persisted recovery snapshot for this job.
func (e *Engine) Status(ctx context.Context, id string) (Progress, error) {
	events, err := e.store.ListEvents(ctx, id)
	if err != nil {
		return Progress{}, errors.New("cannot read recovery journal")
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Message != journalEvent {
			continue
		}
		var out Progress
		if json.Unmarshal(events[i].Payload, &out) != nil {
			return Progress{}, errors.New("invalid recovery journal")
		}
		return out, nil
	}
	return Progress{}, errors.New("no recovery checkpoint recorded, check target manually")
}
