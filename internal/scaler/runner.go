package scaler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/actions/scaleset"

	"github.com/TuroYT/pitlane/internal/pool"
	"github.com/TuroYT/pitlane/internal/store"
)

// runner is an ephemeral runner container. Once its target owns it, its
// mutable fields are guarded by the target's mu.
type runner struct {
	name        string
	containerID string
	runnerID    int64 // GitHub registration, 0 when unknown
	lease       pool.Lease
	busy        bool      // running a job (set by JobStarted, never cleared)
	exited      bool      // its container is gone
	killed      bool      // being stopped: over the job time limit, or on request
	busySince   time.Time // when its job started
	jobID       string    // GitHub job it runs, cleared on JobCompleted
	jobName     string
	repo        string
	startedAt   time.Time
	meter       *pool.Meter // resources used by its job (nil: not measured)
	predicted   int64       // memory reserved for its job (bytes)
}

// launch prepares an admitted slot and starts a runner in it, releasing the
// slot on failure. A runner nobody needs any more (its job was canceled
// while the slot was being prepared) is dropped before the slot is touched
// and again before the runner registers on GitHub.
func (t *target) launch(lease pool.Lease) {
	counted := true // the lease is still counted in t.starting
	defer func() {
		if counted {
			t.mu.Lock()
			t.starting--
			t.mu.Unlock()
		}
		t.m.changed()
	}()
	if t.dropSurplus() {
		counted = false
		t.m.pool.Abandon(context.Background(), lease)
		return
	}
	if lease.Strict && lease.Runner == "" {
		// Strict jobs use throwaway cache volumes named after the runner;
		// the slot's daemon needs them mounted before the runner starts.
		lease.Runner = "pitlane-" + randomSuffix()
	}
	if err := t.m.pool.Prepare(t.ctx, lease); err != nil {
		t.log.Error("prepare slot", "slot", lease.Slot, "error", err)
		if errors.Is(err, pool.ErrSlotRebuilding) {
			if lease.Strict {
				// The slot stays dirty for the pool to rebuild, but a strict
				// lease may already have allocated/mounted its throwaway
				// cache; Abandon detaches and removes it.
				t.m.pool.Abandon(context.Background(), lease)
			}
		} else {
			t.m.pool.Release(context.Background(), lease)
		}
		return
	}
	if cfg := t.cfg(); cfg.Strict && !lease.Strict {
		// Switched to strict while the slot was being prepared.
		t.m.pool.Release(context.Background(), lease)
		return
	}
	if t.dropSurplus() {
		counted = false
		t.m.pool.Abandon(context.Background(), lease)
		return
	}
	registered, err := t.startRunner(lease, true)
	if registered {
		counted = false
	}
	if err != nil {
		t.log.Error("start runner", "error", err)
		t.m.pool.Release(context.Background(), lease)
		t.setStatus("error", err.Error())
	}
}

// dropSurplus reports whether a runner being launched is no longer needed
// (more runners than the demand asks for), and if so stops counting it as
// starting. Checking and uncounting are one step, so launches that find the
// same surplus do not all give up.
func (t *target) dropSurplus() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx.Err() != nil {
		return false // stop() handles the runners
	}
	want := min(t.t.MaxRunners, t.t.MinRunners+effectiveDesired(t.desired, pruneLostJobs(t.lost, time.Now())))
	have := t.starting
	for _, r := range t.runners {
		if !r.exited && !staleForStrict(r, t.t.Strict) {
			have++
		}
	}
	if have <= want {
		return false
	}
	t.starting--
	t.log.Info("runner no longer needed, slot given back unused", "want", want, "have", have)
	return true
}

// randomSuffix makes runner names unique.
func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// startRunner registers a runner on GitHub and starts its container in the
// prepared slot. With launched set, the lease stops counting as starting
// at the moment the runner is recorded (registered), so no one counts it
// twice.
func (t *target) startRunner(lease pool.Lease, launched bool) (registered bool, err error) {
	cfg := t.cfg()
	t.mu.Lock()
	client, ssID := t.client, t.scaleSetID
	t.mu.Unlock()
	name := lease.Runner
	if name == "" {
		name = "pitlane-" + randomSuffix()
		lease.Runner = name
	}
	jit, err := client.generateJIT(t.ctx, name, ssID)
	if err != nil {
		return false, fmt.Errorf("generate JIT config: %w", err)
	}
	if jit.runnerID != 0 {
		// Recorded before the container exists: if Pitlane dies now, the
		// orphan cleanup still finds this registration.
		if err := t.m.store.AddRunner(store.RegisteredRunner{ID: jit.runnerID, TargetID: cfg.ID, Name: name}); err != nil {
			// Not fatal, but the orphan cleanup will never see this runner.
			t.log.Error("record runner registration: it will not be cleaned up if it is orphaned", "runner", name, "id", jit.runnerID, "error", err)
		}
	}
	id, err := t.m.pool.StartRunner(t.ctx, pool.RunnerSpec{Name: name, JITConfig: jit.encoded, TargetID: cfg.ID, Owner: cfg.Owner, Repo: cfg.Repo, Lease: lease})
	if err != nil {
		if jit.runnerID != 0 {
			t.m.forgetRunner(jit.runnerID, client.removeRunner(context.Background(), jit.runnerID))
		}
		return false, err
	}
	r := &runner{name: name, containerID: id, lease: lease, runnerID: jit.runnerID, startedAt: time.Now(),
		meter: t.m.pool.MeasureJob(t.ctx, id, lease.Slot), predicted: lease.Predicted}
	t.mu.Lock()
	t.runners[name] = r
	if launched {
		t.starting--
	}
	t.mu.Unlock()
	t.log.Info("runner started", "runner", name, "slot", lease.Slot)
	go t.watch(r)
	return true, nil
}

// watch waits for a runner's container to exit, then finishes the runner.
func (t *target) watch(r *runner) {
	code := t.m.pool.Wait(context.Background(), r.containerID)
	t.log.Info("runner exited", "runner", r.name, "code", code)
	t.m.finishRunner(t, r)
}

// finishRunner archives logs, removes the container, frees the slot and
// makes sure the runner is gone from GitHub.
func (m *Manager) finishRunner(t *target, r *runner) {
	ctx := context.Background()
	// Before the slot cleanup, which is not part of the job.
	m.recordUsage(r.name, r.meter.Stop())
	m.archiveRunnerLog(ctx, r)
	m.pool.Remove(ctx, r.containerID)
	if t != nil {
		t.runnerGone(r)
		t.mu.Lock()
		r.exited = true
		client := t.client
		t.mu.Unlock()
		if client != nil && r.runnerID != 0 {
			// Usually already gone (ephemeral): NotFound also clears the record.
			m.forgetRunner(r.runnerID, client.removeRunner(ctx, r.runnerID))
		}
	}
	if r.lease.Slot >= 0 { // -1: the container had no valid slot label
		m.pool.Release(ctx, r.lease)
	}
	if t != nil {
		t.mu.Lock()
		delete(t.runners, r.name)
		t.mu.Unlock()
	}
	m.changed()
	m.pool.EnsureFreeDisk(ctx) // idle slots only; skipped while another prune runs
}

// beginJob marks a runner busy with the job GitHub just started on it. It
// reports whether the runner's memory reservation changed: a runner started
// before its job was known reserved what the heaviest pending job needed,
// and now reserves what its own job needs. Callers hold t.mu.
func (r *runner) beginJob(j *scaleset.JobStarted, predicted int64, now time.Time) (refined bool) {
	if !r.busy && r.predicted != predicted {
		r.predicted, refined = predicted, true
	}
	if !r.busy || r.busySince.IsZero() {
		r.busySince = jobStart(j.RunnerAssignTime, r.startedAt, now)
	}
	if !r.busy {
		r.meter.Begin() // usage counts from the job's start, not the warm runner's
	}
	r.busy, r.jobName, r.repo, r.jobID = true, j.JobDisplayName, j.RepositoryName, j.JobID
	return refined
}
