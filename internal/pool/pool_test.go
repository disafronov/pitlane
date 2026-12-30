package pool

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker/docker/api/types/volume"
)

// prepared reports whether ensureVolume marked the named volume prepared.
func prepared(p *Pool, name string) bool {
	_, ok := p.chowned[name]
	return ok
}

// markPrepared seeds ensureVolume's prepared memo for a test volume without
// running an init container. The test fakes report an empty CreatedAt.
func markPrepared(p *Pool, names ...string) {
	for _, name := range names {
		p.chowned[name] = volumeIdentity(volume.Volume{})
	}
}

// newTestPool builds a pool without Docker: Acquire only touches Docker when
// a slot must be wiped, which Prepare does (not tested here).
func newTestPool(scope string, slots ...SlotState) *Pool {
	p := &Pool{log: slog.New(slog.NewTextHandler(io.Discard, nil)), slots: map[int]*slot{}, externals: map[int]string{},
		chowned: map[string]string{}, restored: map[int]persistedSlot{}, released: make(chan struct{}, 1)}
	p.cfg = Config{CacheScope: scope}
	p.cfg.defaults()
	for _, s := range slots {
		p.slots[s.Index] = &slot{SlotState: s}
	}
	return p
}

func TestAcquirePrefersSameTargetThenOwner(t *testing.T) {
	p := newTestPool("owner",
		SlotState{Index: 0, Status: "ready", Owner: "acme", TargetID: 2},
		SlotState{Index: 1, Status: "ready", Owner: "acme", TargetID: 1},
		SlotState{Index: 2, Status: "ready"},
	)
	l, ok := p.Acquire(context.Background(), "acme", 1, false)
	if !ok || l.Slot != 1 || l.wipe {
		t.Fatalf("want slot 1 without wipe, got %+v ok=%v", l, ok)
	}
	l, ok = p.Acquire(context.Background(), "acme", 3, false)
	if !ok || l.Slot != 0 || l.wipe {
		t.Fatalf("want slot 0 (same owner) without wipe, got %+v", l)
	}
	l, ok = p.Acquire(context.Background(), "acme", 3, false)
	if !ok || l.Slot != 2 || l.wipe {
		t.Fatalf("want empty slot 2, got %+v", l)
	}
	if _, ok := p.Acquire(context.Background(), "acme", 3, false); ok {
		t.Fatal("all slots busy: Acquire must fail")
	}
}

func TestAcquireWipesOnOwnerChange(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready", Owner: "other", TargetID: 9})
	l, ok := p.Acquire(context.Background(), "acme", 1, false)
	if !ok || !l.wipe {
		t.Fatalf("slot of another owner must be wiped, got %+v", l)
	}
	if p.slots[0].Owner != "other" {
		t.Fatal("owner must only change after a successful wipe")
	}
}

func TestAcquireUnknownOwnerFailsClosed(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready", Owner: UnknownOwner})
	if l, _ := p.Acquire(context.Background(), "acme", 1, false); !l.wipe {
		t.Fatal("a slot with an unknown owner must be wiped")
	}
}

func TestAcquireSharedScopeNoWipe(t *testing.T) {
	p := newTestPool("shared", SlotState{Index: 0, Status: "ready", Owner: "other"})
	if l, _ := p.Acquire(context.Background(), "acme", 1, false); l.wipe {
		t.Fatal("shared cache scope must not wipe between owners")
	}
}

func TestAcquireSharedScopeWipesUnknownOwner(t *testing.T) {
	p := newTestPool("shared", SlotState{Index: 0, Status: "ready", Owner: UnknownOwner})
	if l, _ := p.Acquire(context.Background(), "acme", 1, false); !l.wipe {
		t.Fatal("an unknown owner may have been a strict job: it must be wiped in the shared scope too")
	}
}

func TestStateWriteFailureForgetsOwners(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "slots.json")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p, err := New(Config{Slots: 1, StateFile: file, CacheScope: "shared"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	p.slots[0] = &slot{SlotState: SlotState{Index: 0, Owner: StrictOwner}}
	p.mu.Lock()
	p.saveLocked()
	p.mu.Unlock()
	if _, err := os.Stat(file); err != nil {
		t.Fatal("state not written")
	}
	// The next write fails (the temporary file cannot be created): the
	// stale file must not survive, it would restore the old owner.
	if err := os.Mkdir(file+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.slots[0].Owner = "acme"
	p.saveLocked()
	p.mu.Unlock()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("stale state file kept after a failed write: %v", err)
	}
	// After a restart the slot's owner is unknown, so it is wiped.
	p2, err := New(Config{Slots: 1, StateFile: file, CacheScope: "shared"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	if _, known := p2.restored[0]; known {
		t.Fatal("owner restored without a state file")
	}
}

func TestCorruptStateRestoresNothing(t *testing.T) {
	file := filepath.Join(t.TempDir(), "slots.json")
	if err := os.WriteFile(file, []byte(`{"0":{"owner":"acme"},"1":`), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{Slots: 2, StateFile: file}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.restored) != 0 {
		t.Fatalf("corrupt state partly restored: %+v", p.restored)
	}
}

func TestAcquireStrict(t *testing.T) {
	p := newTestPool("shared",
		SlotState{Index: 0, Status: "ready", Owner: "acme", TargetID: 1},
		SlotState{Index: 1, Status: "ready"},
	)
	l, ok := p.Acquire(context.Background(), "acme", 1, true)
	if !ok || l.Slot != 1 || l.wipe || !l.Strict || l.Owner != StrictOwner {
		t.Fatalf("strict job must prefer a clean slot, got %+v", l)
	}
	l, _ = p.Acquire(context.Background(), "acme", 1, true)
	if l.Slot != 0 || !l.wipe {
		t.Fatalf("strict job on a used slot (even same owner) must wipe, got %+v", l)
	}
	// A normal job after a strict one must wipe too, whatever the scope.
	p.slots[1].Status = "ready"
	p.slots[1].Owner = StrictOwner
	if l, _ := p.Acquire(context.Background(), "acme", 1, false); !l.wipe {
		t.Fatal("slot left by a strict job must be wiped")
	}
}

func TestAcquireSkipsDirtyRetiredAndPaused(t *testing.T) {
	p := newTestPool("owner",
		SlotState{Index: 0, Status: "ready"},
		SlotState{Index: 1, Status: "ready"},
	)
	p.slots[0].dirty = true
	p.slots[1].retire = true
	if _, ok := p.Acquire(context.Background(), "acme", 1, false); ok {
		t.Fatal("dirty and retiring slots must never be handed out")
	}
	p.slots[1].retire = false
	p.qemuBusy = true
	if _, ok := p.Acquire(context.Background(), "acme", 1, false); ok {
		t.Fatal("no slot may be handed out while QEMU registers")
	}
}

func TestTrustedQEMU(t *testing.T) {
	all := map[string]string{
		"qemu-aarch64": "enabled\ninterpreter /usr/bin/qemu-aarch64\nflags: POCF\noffset 0\nmagic 7f454c460201010000000000000000000200b700\n",
		"qemu-x86_64":  "enabled\ninterpreter /usr/bin/qemu-x86_64\nflags: POCF\noffset 0\nmagic 7f454c4602010100000000000000000002003e00\n",
		"evil":         "enabled\ninterpreter /tmp/x\nflags: F\noffset 0\nmagic 7f454c46\n",
		"qemu-arm":     "enabled\ninterpreter /tmp/qemu-arm\nflags: F\noffset 0\nmagic 7f454c4601010100000000000000000002002800\n",
	}
	got := trustedQEMU(all)
	if _, ok := got["evil"]; ok {
		t.Error("non-QEMU handler trusted")
	}
	if _, ok := got["qemu-arm"]; ok {
		t.Error("QEMU handler with a foreign interpreter path trusted")
	}
	if _, ok := got["qemu-x86_64"]; ok && hostMachine() == "3e00" {
		t.Error("handler matching the host architecture trusted")
	}
	if _, ok := got["qemu-aarch64"]; !ok && hostMachine() != "b700" {
		t.Error("legitimate foreign QEMU handler rejected")
	}
}

func TestCacheVolumeNames(t *testing.T) {
	if v := cacheVolume("owner", "Acme Corp/../x"); v != "pitlane-cache-acme_corp_.._x" {
		t.Fatalf("unsafe owner not sanitized: %s", v)
	}
	if v := cacheVolume("shared", "acme"); v != "pitlane-cache" {
		t.Fatal(v)
	}
	c, tl := strictVolumes("pitlane-1234")
	if c == tl || c == cacheVolume("owner", "pitlane-1234") {
		t.Fatal("strict volumes must be unique per runner")
	}
}

func TestPruneRetiredSlotState(t *testing.T) {
	state := map[int]persistedSlot{
		0: {Owner: "acme"},
		3: {Owner: "acme"},       // beyond the slot count, gone: dropped
		4: {Owner: "acme"},       // beyond the slot count but still live: kept
		5: {Owner: StrictOwner},  // dropped: an unknown owner is wiped in every scope
		6: {Owner: UnknownOwner}, // dropped: forgetting it is the same
	}
	live := map[int]*slot{0: {}, 4: {}}
	if n := pruneRetired(state, 2, live); n != 3 {
		t.Fatalf("dropped %d, want 3", n)
	}
	for _, i := range []int{0, 4} {
		if _, ok := state[i]; !ok {
			t.Errorf("slot %d dropped", i)
		}
	}
}

func TestStateFileDropsRetiredSlots(t *testing.T) {
	file := filepath.Join(t.TempDir(), "slots.json")
	old := map[int]persistedSlot{}
	for i := range 6 {
		old[i] = persistedSlot{Owner: "acme"}
	}
	b, _ := json.Marshal(old)
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{Slots: 2, StateFile: file}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	read := func() map[int]persistedSlot {
		var got map[int]persistedSlot
		b, _ := os.ReadFile(file)
		_ = json.Unmarshal(b, &got)
		return got
	}
	if got := read(); len(got) != 2 || got[0].Owner != "acme" || got[1].Owner != "acme" {
		t.Fatalf("state after load: %+v", got)
	}

	// Slot count reduced while slot 1 is live: kept until it is retired.
	p.slots[0] = &slot{SlotState: SlotState{Index: 0, Owner: "acme"}}
	p.slots[1] = &slot{SlotState: SlotState{Index: 1, Owner: "other"}}
	p.mu.Lock()
	p.cfg.Slots = 1
	p.saveLocked()
	p.mu.Unlock()
	if got := read(); len(got) != 2 || got[1].Owner != "other" {
		t.Fatalf("live retiring slot dropped: %+v", got)
	}
	p.mu.Lock()
	delete(p.slots, 1)
	p.saveLocked()
	p.mu.Unlock()
	if got := read(); len(got) != 1 {
		t.Fatalf("retired slot kept: %+v", got)
	}

	// The slot comes back: its owner is unknown, so it is wiped (fail closed).
	p.mu.Lock()
	_, known := p.restored[1]
	p.mu.Unlock()
	if known {
		t.Fatal("retired slot still known")
	}
}

func TestResizeLocked(t *testing.T) {
	p := newTestPool("owner",
		SlotState{Index: 0, Status: statusReady},
		SlotState{Index: 2, Status: statusBusy},
		SlotState{Index: 3, Status: statusReady},
	)
	p.slots[0].retire = true
	toStart, toRemove := p.resizeLocked(2)
	if len(toStart) != 1 || toStart[0] != 1 || p.slots[1].Owner != UnknownOwner {
		t.Fatalf("slot 1 must start with an unknown owner: %v %+v", toStart, p.slots[1])
	}
	if p.slots[0].retire || !p.slots[2].retire || !p.slots[3].retire {
		t.Fatal("retire flags")
	}
	if len(toRemove) != 1 || toRemove[0] != 3 {
		t.Fatalf("only the idle retired slot is removed now: %v", toRemove)
	}
}
