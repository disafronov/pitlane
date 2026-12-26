package pool

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// fakeSlotOps records the scripts run in slots and returns a canned result.
type fakeSlotOps struct {
	mu       sync.Mutex
	scripts  []string
	code     int
	err      error
	codes    map[string]int   // per-script exit code override
	errs     map[string]error // per-script error override
	wipes    int
	wipeErr  error
	wipeVols []string
	syncVols []string
	syncErr  error
	removed  []string
	// externals and pnpm store
	image       string
	copies      int
	copiedAfter []int // wipes done when each copy ran
	copyErr     error
	merges      []string
	recreates   int
	// failures to inject
	removeErr    error
	recreateErr  error
	mergeErr     error
	storeFull    bool                         // the slot already has a pnpm store
	stores       int                          // slotStoreEmpty calls
	outputs      map[string]string            // exec output per script
	outputsByBox map[string]map[string]string // exec output per container and script
	execFn       func(context.Context, string, string) (string, int, error)
	onWipe       func(slot int) // runs on each wipe (outside mu)
}

func (f *fakeSlotOps) removeVolume(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, name)
	return f.removeErr
}

func (f *fakeSlotOps) exec(ctx context.Context, box, script string) (string, int, error) {
	f.mu.Lock()
	if f.execFn != nil {
		fn := f.execFn
		f.mu.Unlock()
		return fn(ctx, box, script)
	}
	f.scripts = append(f.scripts, script)
	code, err := f.code, f.err
	if c, ok := f.codes[script]; ok {
		code = c
	}
	if e, ok := f.errs[script]; ok {
		err = e
	}
	out := f.outputs[script]
	if perBox, ok := f.outputsByBox[box]; ok {
		if v, ok := perBox[script]; ok {
			out = v
		}
	}
	f.mu.Unlock()
	return out, code, err
}

func (f *fakeSlotOps) auditBinfmt(context.Context) {}

func (f *fakeSlotOps) wipe(_ context.Context, slot int, toolVol string) error {
	f.mu.Lock()
	f.wipes++
	f.wipeVols = append(f.wipeVols, toolVol)
	err, hook := f.wipeErr, f.onWipe
	f.mu.Unlock()
	if hook != nil && err == nil {
		hook(slot)
	}
	return err
}

func (f *fakeSlotOps) syncToolVol(_ context.Context, _ int, toolVol string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncVols = append(f.syncVols, toolVol)
	return f.syncErr
}

func (f *fakeSlotOps) recreate(context.Context, int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recreates++
	return f.recreateErr
}

func (f *fakeSlotOps) imageID(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.image == "" {
		return "sha256:runner", nil
	}
	return f.image, nil
}

func (f *fakeSlotOps) copyExternals(context.Context, int, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.copies++
	f.copiedAfter = append(f.copiedAfter, f.wipes)
	return f.copyErr
}

func (f *fakeSlotOps) slotStoreEmpty(context.Context, int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stores++
	return !f.storeFull
}

func (f *fakeSlotOps) mergeStore(_ context.Context, _ int, vol string) (mergeStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.merges = append(f.merges, vol)
	return mergeStats{}, f.mergeErr
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func fillWorkDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range []string{"repo/src/main.go", ".hidden", "_actions/checkout/x", pnpmStoreDir + "/v10/files/aa", "_temp/secret"} {
		write(t, filepath.Join(dir, f), "data")
	}
	return dir
}

func runSh(t *testing.T, script string) {
	t.Helper()
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

func TestClearDir(t *testing.T) {
	dir := fillWorkDir(t)
	runSh(t, clearDir(dir, "_actions", pnpmStoreDir))
	if got := listDir(t, dir); strings.Join(got, ",") != pnpmStoreDir+",_actions" {
		t.Fatalf("release cleanup must keep only the caches, left %v", got)
	}
	dir = fillWorkDir(t)
	runSh(t, clearDir(dir))
	if got := listDir(t, dir); len(got) != 0 {
		t.Fatalf("wipe must empty the whole work dir, left %v", got)
	}
}

func TestPrepareWipeFailureTakesSlotOutOfService(t *testing.T) {
	ops := &fakeSlotOps{wipeErr: errors.New("volume in use")}
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready", Owner: "other"})
	p.sops = ops
	l, ok := p.Acquire(context.Background(), "acme", 1, false)
	if !ok || !l.wipe {
		t.Fatalf("want a wipe, got %+v", l)
	}
	// Failure path only: success needs Docker (externals copy).
	if err := p.Prepare(context.Background(), l); !errors.Is(err, ErrSlotRebuilding) {
		t.Fatalf("failed wipe must report a rebuild, got %v", err)
	}
	if ops.wipes != 1 || len(ops.scripts) != 0 {
		t.Fatalf("owner change must rebuild from the host, not run scripts in the slot: wipes=%d scripts=%q", ops.wipes, ops.scripts)
	}
	s := p.slots[0]
	if !s.dirty || s.Owner != "other" || s.Status != "error" {
		t.Fatalf("failed wipe must keep the slot dirty with its previous owner, got %+v dirty=%v", s.SlotState, s.dirty)
	}
	if _, ok := p.Acquire(context.Background(), "other", 9, false); ok {
		t.Fatal("a slot whose wipe failed must not be handed out")
	}
}

func TestReleaseStrictRebuildsFromHost(t *testing.T) {
	ops := &fakeSlotOps{}
	p := newTestPool("owner", SlotState{Index: 0, Status: "busy", Owner: StrictOwner})
	p.sops = ops
	p.externals[0] = "sha256:x"
	p.Release(context.Background(), Lease{Slot: 0, Owner: StrictOwner, Strict: true})
	if s := p.slots[0]; ops.wipes != 1 || len(ops.scripts) != 0 || s.Owner != "" || s.Status != "ready" || s.dirty {
		t.Fatalf("strict release: wipes=%d scripts=%q state=%+v dirty=%v", ops.wipes, ops.scripts, s.SlotState, s.dirty)
	}
	if ops.copies != 1 || len(ops.copiedAfter) != 1 || ops.copiedAfter[0] != 1 {
		t.Fatalf("externals must be copied again once the slot is wiped: copies=%d after wipes %v", ops.copies, ops.copiedAfter)
	}
	if want := externalsKey("sha256:runner"); p.externals[0] != want {
		t.Fatalf("externals recorded %q, want %q", p.externals[0], want)
	}
	// The next job finds them ready: no copy on its clock.
	l, ok := p.Acquire(context.Background(), "acme", 1, false)
	if !ok || l.wipe {
		t.Fatalf("lease %+v ok=%v", l, ok)
	}
	if err := p.Prepare(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if ops.copies != 1 {
		t.Fatalf("the next job copied the externals again: copies=%d", ops.copies)
	}

	ops.wipeErr = errors.New("daemon gone")
	p.slots[0].Status, p.slots[0].Owner = "busy", StrictOwner
	p.Release(context.Background(), Lease{Slot: 0, Owner: StrictOwner, Strict: true})
	if s := p.slots[0]; !s.dirty || s.Status != "error" || s.Owner != StrictOwner {
		t.Fatalf("failed strict wipe must leave the slot dirty, got %+v dirty=%v", s.SlotState, s.dirty)
	}
}

// A failed copy after a strict job does not take the slot out of service:
// the next job copies the externals in Prepare, as before.
func TestReleaseStrictExternalsCopyFailure(t *testing.T) {
	ops := &fakeSlotOps{copyErr: errors.New("disk full")}
	p := newTestPool("owner", SlotState{Index: 0, Status: "busy", Owner: StrictOwner})
	p.sops = ops
	p.Release(context.Background(), Lease{Slot: 0, Owner: StrictOwner, Strict: true})
	if s := p.slots[0]; s.Status != "ready" || s.dirty || ops.copies != 1 {
		t.Fatalf("state %+v dirty=%v copies=%d", s.SlotState, s.dirty, ops.copies)
	}
	if _, ok := p.externals[0]; ok {
		t.Fatal("a failed copy must not be recorded")
	}
	ops.copyErr = nil
	l, ok := p.Acquire(context.Background(), "acme", 1, false)
	if !ok {
		t.Fatal("slot not handed out")
	}
	if err := p.Prepare(context.Background(), l); err != nil || ops.copies != 2 {
		t.Fatalf("Prepare: err=%v copies=%d", err, ops.copies)
	}
}

func TestReleaseCleanupFailureMarksSlotDirty(t *testing.T) {
	for _, tc := range []struct {
		name string
		ops  *fakeSlotOps
	}{
		{"script failed", &fakeSlotOps{code: 1}},
		{"exec failed", &fakeSlotOps{code: -1, err: errors.New("daemon gone")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool("owner", SlotState{Index: 0, Status: "busy", Owner: "acme", TargetID: 1})
			p.sops = tc.ops
			p.Release(context.Background(), Lease{Slot: 0, Owner: "acme", TargetID: 1})
			s := p.slots[0]
			if !s.dirty || s.Status != "error" || s.Owner != "acme" {
				t.Fatalf("failed cleanup must leave the slot dirty and in error, got %+v dirty=%v", s.SlotState, s.dirty)
			}
			if _, ok := p.Acquire(context.Background(), "acme", 1, false); ok {
				t.Fatal("a slot whose cleanup failed must not be handed out, even to its owner")
			}
		})
	}
}

func TestReleaseSuccess(t *testing.T) {
	ops := &fakeSlotOps{}
	// No owner: the pnpm store sync (which needs Docker) is skipped.
	p := newTestPool("owner", SlotState{Index: 0, Status: "busy"})
	p.sops = ops
	p.Release(context.Background(), Lease{Slot: 0})
	if s := p.slots[0]; s.dirty || s.Status != "ready" {
		t.Fatalf("got %+v dirty=%v", s.SlotState, s.dirty)
	}
	if len(ops.scripts) != 1 || ops.scripts[0] != releaseScript(p.cfg.KeepBuildGB) {
		t.Fatalf("Release ran %q", ops.scripts)
	}
	if strings.Contains(ops.scripts[0], "\ntrue") {
		t.Fatal("the cleanup result must not be masked")
	}
}

// A runner adopted after a restart must be released the way it was started:
// a strict one (or one from an older version, without the label) rebuilds
// its slot even with the shared cache scope, and its slot is never handed
// to another owner meanwhile.
func TestAdoptedStrictRunnerKeepsStrictRelease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
		strict bool
	}{
		{"strict", map[string]string{LabelStrict: "true"}, true},
		{"older version without label", map[string]string{}, true},
		{"unreadable label", map[string]string{LabelStrict: "yes"}, true},
		{"not strict", map[string]string{LabelStrict: "false"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := &fakeSlotOps{}
			p := newTestPool("shared", SlotState{Index: 0, Status: "ready"}, SlotState{Index: 1, Status: "ready", Owner: "other"})
			p.sops = ops
			tc.labels[LabelSlot], tc.labels[LabelTarget], tc.labels[LabelRunner], tc.labels[LabelOwner] = "0", "7", "pitlane-abc", "acme"
			o := p.adoptContainer("cid", tc.labels, "running", 0)
			l := o.Lease()
			if o.Strict != tc.strict || l.Strict != tc.strict || l.Runner != "pitlane-abc" || l.TargetID != 7 {
				t.Fatalf("orphan %+v lease %+v", o, l)
			}
			wantOwner := "acme"
			if tc.strict {
				wantOwner = StrictOwner
			}
			if s := p.slots[0]; s.Owner != wantOwner || s.Status != "busy" || l.Owner != wantOwner {
				t.Fatalf("adopted slot %+v lease owner %q, want owner %q", s.SlotState, l.Owner, wantOwner)
			}
			if !tc.strict {
				return // normal Release (covered elsewhere; its pnpm sync needs Docker)
			}
			p.Release(context.Background(), l)
			if ops.wipes != 1 || len(ops.scripts) != 0 || p.slots[0].Owner != "" {
				t.Fatalf("strict runner must rebuild its slot: wipes=%d scripts=%d owner=%q", ops.wipes, len(ops.scripts), p.slots[0].Owner)
			}
			cache, tools := strictVolumes("pitlane-abc")
			if strings.Join(ops.removed, ",") != cache+","+tools {
				t.Fatalf("throwaway caches not removed: %v", ops.removed)
			}
		})
	}
}

// A runner container whose target label is missing or invalid (older
// version, label lost) is untrusted: adopted as strict for no target, so its
// slot is rebuilt. Without a valid slot label no slot is touched.
func TestAdoptedRunnerWithoutTarget(t *testing.T) {
	for _, tc := range []struct {
		name, target string
	}{{"missing", ""}, {"invalid", "x"}, {"zero", "0"}, {"negative", "-3"}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool("shared", SlotState{Index: 0, Status: "ready"})
			labels := map[string]string{LabelSlot: "0", LabelRunner: "pitlane-abc", LabelOwner: "acme", LabelStrict: "false"}
			if tc.target != "" {
				labels[LabelTarget] = tc.target
			}
			o := p.adoptContainer("cid", labels, "running", 0)
			l := o.Lease()
			if !o.Untrusted || !o.Strict || o.TargetID != 0 || !l.Strict || l.Owner != StrictOwner || l.TargetID != 0 {
				t.Fatalf("orphan %+v lease %+v", o, l)
			}
			if s := p.slots[0]; s.Status != "busy" || s.Owner != StrictOwner {
				t.Fatalf("slot of an untrusted runner must stay busy for the strict owner: %+v", s.SlotState)
			}
		})
	}
	t.Run("valid target", func(t *testing.T) {
		p := newTestPool("shared", SlotState{Index: 0, Status: "ready"})
		o := p.adoptContainer("cid", map[string]string{LabelSlot: "0", LabelTarget: "7", LabelOwner: "acme", LabelStrict: "false"}, "running", 0)
		if o.Untrusted || o.Strict || o.TargetID != 7 {
			t.Fatalf("orphan %+v", o)
		}
	})
	t.Run("no slot label", func(t *testing.T) {
		p := newTestPool("shared", SlotState{Index: 0, Status: "ready"})
		o := p.adoptContainer("cid", map[string]string{LabelTarget: "7"}, "running", 0)
		if o.Slot != -1 || p.slots[0].Status != "ready" || len(p.slots) != 1 {
			t.Fatalf("orphan %+v slots %+v", o, p.slots)
		}
	})
}

// A non-strict runner container without an owner label must not leave its
// slot ownerless: an ownerless slot counts as empty and would go to another
// owner's job without a wipe. It is adopted as untrusted (strict release).
func TestAdoptedRunnerWithoutOwner(t *testing.T) {
	ops := &fakeSlotOps{}
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready"})
	p.sops = ops
	o := p.adoptContainer("cid", map[string]string{LabelSlot: "0", LabelTarget: "7", LabelRunner: "pitlane-abc", LabelStrict: "false"}, "running", 0)
	l := o.Lease()
	if !o.Untrusted || !o.Strict || !l.Strict || l.Owner != StrictOwner {
		t.Fatalf("orphan %+v lease %+v", o, l)
	}
	if s := p.slots[0]; s.Status != "busy" || s.Owner != StrictOwner {
		t.Fatalf("slot of a runner without owner must stay busy for the strict owner: %+v", s.SlotState)
	}
	p.Release(context.Background(), l)
	if ops.wipes != 1 || len(ops.scripts) != 0 {
		t.Fatalf("the slot must be rebuilt: wipes=%d scripts=%d", ops.wipes, len(ops.scripts))
	}
	if _, ok := p.Acquire(context.Background(), "other", 9, false); !ok {
		t.Fatal("the rebuilt slot must be available")
	}
}
