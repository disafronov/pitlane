package pool

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDiskStats is a host statfs whose answer tests change.
type fakeDiskStats struct {
	mu    sync.Mutex
	space DiskStats
	err   error
	asked []string
}

func (f *fakeDiskStats) statfs(path string) (DiskStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, path)
	return f.space, f.err
}

func (f *fakeDiskStats) set(space DiskStats, err error) {
	f.mu.Lock()
	f.space, f.err = space, err
	f.mu.Unlock()
}

func (f *fakeDiskStats) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

func ramOutput(total, free, inodes, inodesFree int64) string {
	return fmt.Sprintf("bytes_total=%d\nbytes_free=%d\ninodes_total=%d\ninodes_free=%d\n",
		total, free, inodes, inodesFree)
}

func diskAdmitPool(t *testing.T, minGB int, slots ...SlotState) (*Pool, *fakeDiskStats) {
	t.Helper()
	p := newTestPool("owner", slots...)
	p.env = testHost(t)
	p.cfg.MinFreeDiskGB = minGB
	f := &fakeDiskStats{space: DiskStats{TotalBytes: 100 * gib, FreeBytes: 50 * gib}}
	p.env.statfs = f.statfs
	return p, f
}

func TestDiskPathUsesDockerRootDirFromInfo(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	p.cfg.StateFile = filepath.Join(t.TempDir(), "slots.json")
	defaultRoot := filepath.Join(t.TempDir(), "default-docker")
	configured := filepath.Join(t.TempDir(), "configured-docker")
	for _, d := range []string{defaultRoot, configured} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p.env.dockerRoot = defaultRoot
	f := &fakeDiskStats{space: DiskStats{TotalBytes: 100, FreeBytes: 40}}
	p.env.statfs = f.statfs
	api := newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /info": reply(map[string]any{"DockerRootDir": configured}),
	})
	for range 2 {
		st, err := p.DiskStats(context.Background())
		if err != nil || st.TotalBytes != 100 || st.FreeBytes != 40 {
			t.Fatalf("DiskStats: %+v %v", st, err)
		}
	}
	if got := f.paths(); len(got) != 2 || got[0] != configured || got[1] != configured {
		t.Fatalf("measured %v, want %q from Docker info", got, configured)
	}
	if calls := strings.Count(strings.Join(api.called(), ","), "GET /info"); calls != 1 {
		t.Fatalf("Docker info asked %d times: %v", calls, api.called())
	}
}

func TestDiskPathInContainerMapsDockerRootMount(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	p.cfg.StateFile = "/data/slots.json"
	write(t, p.env.dockerEnv, "")
	p.env.hostname = func() (string, error) { return "abc", nil }
	f := &fakeDiskStats{space: DiskStats{TotalBytes: 100, FreeBytes: 40}}
	p.env.statfs = f.statfs
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /info": reply(map[string]any{"DockerRootDir": "/var/lib/docker"}),
		"GET /containers/abc/json": reply(map[string]any{"Id": "abc", "Mounts": []map[string]any{
			{"Type": "volume", "Source": "/var/lib/docker/volumes/pitlane-data/_data", "Destination": "/data"},
		}}),
	})
	if _, err := p.DiskStats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.paths(); len(got) != 1 || got[0] != "/data" {
		t.Fatalf("measured %v, want the container mount /data", got)
	}
}

func TestDiskPathInContainerUnknownWhenRootNotMounted(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	p.cfg.StateFile = "/data/slots.json"
	write(t, p.env.dockerEnv, "")
	p.env.hostname = func() (string, error) { return "abc", nil }
	f := &fakeDiskStats{space: DiskStats{TotalBytes: 100, FreeBytes: 40}}
	p.env.statfs = f.statfs
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /info": reply(map[string]any{"DockerRootDir": "/var/lib/docker"}),
		"GET /containers/abc/json": reply(map[string]any{"Id": "abc", "Mounts": []map[string]any{
			{"Type": "bind", "Source": "/srv/pitlane", "Destination": "/data"},
		}}),
	})
	if _, err := p.DiskStats(context.Background()); !errors.Is(err, errorNoDataDir) {
		t.Fatalf("DiskStats: %v, want an unknown data directory", err)
	}
	if got := f.paths(); len(got) != 0 {
		t.Fatalf("measured an unrelated filesystem: %v", got)
	}
}

func TestDiskPathRejectsContainerRootfsPath(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	root := filepath.Join(t.TempDir(), "docker")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	p.cfg.StateFile = filepath.Join(t.TempDir(), "slots.json")
	write(t, p.env.dockerEnv, "")
	p.env.hostname = func() (string, error) { return "abc", nil }
	f := &fakeDiskStats{space: DiskStats{TotalBytes: 100, FreeBytes: 40}}
	p.env.statfs = f.statfs
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /info":                reply(map[string]any{"DockerRootDir": root}),
		"GET /containers/abc/json": reply(map[string]any{"Id": "abc", "Mounts": []map[string]any{}}),
	})
	if _, err := p.DiskStats(context.Background()); !errors.Is(err, errorNoDataDir) {
		t.Fatalf("DiskStats: %v, want an unknown data directory", err)
	}
	if got := f.paths(); len(got) != 0 {
		t.Fatalf("measured the container rootfs instead of Docker's filesystem: %v", got)
	}
}

func TestDiskPathHostUnknownWhenRootNotVisible(t *testing.T) {
	// With a Docker client and a root that does not exist, measurement is
	// reported unknown instead of falling back to the data directory.
	p := newTestPool("owner")
	p.env = testHost(t)
	p.cfg.StateFile = filepath.Join(t.TempDir(), "slots.json")
	f := &fakeDiskStats{}
	p.env.statfs = f.statfs
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /info": reply(map[string]any{"DockerRootDir": filepath.Join(t.TempDir(), "missing")}),
	})
	if _, err := p.DiskStats(context.Background()); !errors.Is(err, errorNoDataDir) {
		t.Fatalf("DiskStats: %v, want an unknown data directory", err)
	}
	if got := f.paths(); len(got) != 0 {
		t.Fatalf("measured a fallback path: %v", got)
	}
}

func TestDiskStatsRetriesDockerInfoAfterStartupFailure(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	root := filepath.Join(t.TempDir(), "docker")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fakeDiskStats{space: DiskStats{TotalBytes: 100, FreeBytes: 40}}
	p.env.statfs = f.statfs
	var mu sync.Mutex
	ready := false
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /info": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ok := ready
			mu.Unlock()
			if !ok {
				replyStatus(http.StatusInternalServerError)(w, r)
				return
			}
			reply(map[string]any{"DockerRootDir": root})(w, r)
		},
	})
	if _, err := p.DiskStats(context.Background()); err == nil {
		t.Fatal("Docker info failure must report unknown disk telemetry")
	}
	if got := f.paths(); len(got) != 0 {
		t.Fatalf("measured without DockerRootDir: %v", got)
	}
	mu.Lock()
	ready = true
	mu.Unlock()
	st, err := p.DiskStats(context.Background())
	if err != nil || st.FreeBytes != 40 {
		t.Fatalf("after Docker recovered: %+v %v", st, err)
	}
	if got := f.paths(); len(got) != 1 || got[0] != root {
		t.Fatalf("measured %v, want %q", got, root)
	}
}

func TestDiskPathInContainerMapsParentMount(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	p.cfg.StateFile = "/data/slots.json"
	write(t, p.env.dockerEnv, "")
	p.env.hostname = func() (string, error) { return "abc", nil }
	f := &fakeDiskStats{space: DiskStats{TotalBytes: 100, FreeBytes: 40}}
	p.env.statfs = f.statfs
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /info": reply(map[string]any{"DockerRootDir": "/var/lib/docker"}),
		"GET /containers/abc/json": reply(map[string]any{"Id": "abc", "Mounts": []map[string]any{
			{"Type": "bind", "Source": "/var/lib", "Destination": "/host-var-lib"},
		}}),
	})
	if _, err := p.DiskStats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.paths(); len(got) != 1 || got[0] != "/host-var-lib/docker" {
		t.Fatalf("measured %v, want /host-var-lib/docker", got)
	}
}

func TestDiskStatsRAMFullThreshold(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   DiskStats
		full bool
	}{
		{"95 percent used is full", DiskStats{TotalBytes: 100, FreeBytes: 5}, true},
		{"below threshold is healthy", DiskStats{TotalBytes: 100, FreeBytes: 6}, false},
		{"no free inodes is full", DiskStats{TotalBytes: 100, FreeBytes: 50, TotalInodes: 10, FreeInodes: 0}, true},
		{"unknown inodes are ignored", DiskStats{TotalBytes: 100, FreeBytes: 50}, false},
		{"unknown capacity is not full", DiskStats{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.st.ramFull(); got != tc.full {
				t.Fatalf("ramFull(%+v) = %v, want %v", tc.st, got, tc.full)
			}
		})
	}
}

func TestAdmitUnknownBackingStoreAllows(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: statusReady})
	p.env = testHost(t)
	p.cfg.MinFreeDiskGB = 20
	f := &fakeDiskStats{}
	p.env.statfs = f.statfs
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /info": replyStatus(http.StatusInternalServerError),
	})
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != "" {
		t.Fatalf("unknown backing store blocked a job: %q", reason)
	}
	if got := f.paths(); len(got) != 0 {
		t.Fatalf("measured a fallback path: %v", got)
	}
}

func TestParseRAMUsage(t *testing.T) {
	u, err := parseRAMUsage(ramOutput(100, 40, 1000, 250))
	if err != nil || u.TotalBytes != 100 || u.FreeBytes != 40 || u.TotalInodes != 1000 || u.FreeInodes != 250 {
		t.Fatalf("parseRAMUsage: %+v %v", u, err)
	}
	if u, err := parseRAMUsage("bytes_total=100\nbytes_free=40\ninodes_total=-\ninodes_free=-\n"); err != nil || u.TotalInodes != 0 || u.FreeInodes != 0 {
		t.Fatalf("unknown inodes: %+v %v", u, err)
	}
	for _, out := range []string{"", "bytes_total=100\n", "bytes_total=100\nbytes_free=120\n", "bytes_total=0\nbytes_free=0\n"} {
		if _, err := parseRAMUsage(out); err == nil {
			t.Fatalf("parseRAMUsage(%q) must fail", out)
		}
	}
}

func TestReclaimDiskInodeExhaustion(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: statusReady})
	f := newFake(p, 100*gib)
	f.total = 200 * gib
	f.inodesTotal, f.inodesFree = 1000, 0
	f.freed["0/buildx"] = 10 * gib
	p.reclaimDisk(context.Background(), 20*gib, f)
	if !strings.Contains(strings.Join(f.calls, ","), "0/buildx") {
		t.Fatalf("inode exhaustion did not trigger reclaim: %v", f.calls)
	}
}

func TestAdmitHostDiskPressureBlocksAndRecovers(t *testing.T) {
	p, f := diskAdmitPool(t, 20, SlotState{Index: 0, Status: statusReady})
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 10 * gib}, nil)
	if l, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != WaitDisk || l.Slot != 0 {
		t.Fatalf("low disk: lease %+v reason %q", l, reason)
	}
	if p.slots[0].Status != statusReady {
		t.Fatalf("blocked slot changed: %+v", p.slots[0].SlotState)
	}
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 30 * gib}, nil)
	if l, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != "" || p.slots[0].Status != statusBusy {
		t.Fatalf("after recovery: lease %+v reason %q slot %+v", l, reason, p.slots[0].SlotState)
	}
}

func TestAdmitHostDiskUnknownTelemetryAllows(t *testing.T) {
	p, f := diskAdmitPool(t, 20, SlotState{Index: 0, Status: statusReady})
	f.set(DiskStats{}, errors.New("statfs failed"))
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != "" {
		t.Fatalf("unknown disk telemetry blocked a job: %q", reason)
	}
}

func TestAdmitHostDiskInodeExhaustionBlocks(t *testing.T) {
	p, f := diskAdmitPool(t, 20, SlotState{Index: 0, Status: statusReady})
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 50 * gib, TotalInodes: 1000, FreeInodes: 0}, nil)
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != WaitDisk {
		t.Fatalf("exhausted inodes: reason %q", reason)
	}
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 50 * gib, TotalInodes: 1000, FreeInodes: 10}, nil)
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != "" {
		t.Fatalf("recovered inodes: reason %q", reason)
	}
}

func TestAdmitNoReadySlotIsNotDiskPressure(t *testing.T) {
	p, f := diskAdmitPool(t, 20)
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 1 * gib}, nil)
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != WaitSlot {
		t.Fatalf("no ready slot: reason %q, want slot", reason)
	}
}

func TestAdmitDiskPressureDisablesAdmissionWhenSettingOff(t *testing.T) {
	p, f := diskAdmitPool(t, 0, SlotState{Index: 0, Status: statusReady})
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 1 * gib}, nil)
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != "" {
		t.Fatalf("minimum free disk space off: reason %q", reason)
	}
	if got := f.paths(); len(got) != 0 {
		t.Fatalf("measured disk though the setting is off: %v", got)
	}
}

func TestAdmitRAMDiskPressureSkipsOnlyFullStore(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: statusReady}, SlotState{Index: 1, Status: statusReady})
	p.slots[0].ramGB, p.slots[1].ramGB = 8, 8
	p.sops = &fakeSlotOps{outputsByBox: map[string]map[string]string{
		"pitlane-slot-0": {ramSpaceScript: ramOutput(100, 1, 1000, 1000)}, // 99% used
		"pitlane-slot-1": {ramSpaceScript: ramOutput(100, 50, 1000, 1000)},
	}}
	l, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1})
	if reason != "" || l.Slot != 1 {
		t.Fatalf("lease %+v reason %q, want the healthy RAM slot 1", l, reason)
	}
	// All RAM slots full: wait for disk space, not for a slot.
	p = newTestPool("owner", SlotState{Index: 0, Status: statusReady})
	p.slots[0].ramGB = 8
	p.sops = &fakeSlotOps{outputsByBox: map[string]map[string]string{
		"pitlane-slot-0": {ramSpaceScript: ramOutput(100, 0, 1000, 1000)},
	}}
	if l, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != WaitDisk || l.Slot != 0 {
		t.Fatalf("full RAM slot: lease %+v reason %q", l, reason)
	}
}

func TestAdmitRAMDiskInodeExhaustionAndRecovery(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: statusReady})
	p.slots[0].ramGB = 8
	ops := &fakeSlotOps{outputsByBox: map[string]map[string]string{
		"pitlane-slot-0": {ramSpaceScript: ramOutput(100, 50, 1000, 0)},
	}}
	p.sops = ops
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != WaitDisk {
		t.Fatalf("exhausted RAM inodes: reason %q", reason)
	}
	ops.outputsByBox["pitlane-slot-0"][ramSpaceScript] = ramOutput(100, 50, 1000, 100)
	if l, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != "" || l.Slot != 0 {
		t.Fatalf("after RAM recovery: lease %+v reason %q", l, reason)
	}
}

func TestAdmitRAMDiskUnknownTelemetryAllows(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: statusReady})
	p.slots[0].ramGB = 8
	p.sops = &fakeSlotOps{err: errors.New("exec failed")}
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != "" {
		t.Fatalf("unknown RAM telemetry blocked a job: %q", reason)
	}
	p2 := newTestPool("owner", SlotState{Index: 0, Status: statusReady})
	p2.slots[0].ramGB = 8
	p2.sops = &fakeSlotOps{outputs: map[string]string{ramSpaceScript: "not df output"}}
	if _, reason := p2.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != "" {
		t.Fatalf("unreadable RAM usage blocked a job: %q", reason)
	}
}

func TestAdmitHostDiskLowDoesNotBlockHealthyRAMSlot(t *testing.T) {
	p, f := diskAdmitPool(t, 20,
		SlotState{Index: 0, Status: statusReady},
		SlotState{Index: 1, Status: statusReady},
	)
	p.slots[1].ramGB = 8
	p.sops = &fakeSlotOps{outputsByBox: map[string]map[string]string{
		"pitlane-slot-1": {ramSpaceScript: ramOutput(100, 50, 1000, 1000)},
	}}
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 1 * gib}, nil)
	l, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1})
	if reason != "" || l.Slot != 1 {
		t.Fatalf("lease %+v reason %q, want the independent healthy RAM slot", l, reason)
	}
}

func TestAdmitRAMFullDoesNotBlockHealthyDiskSlot(t *testing.T) {
	p, f := diskAdmitPool(t, 20,
		SlotState{Index: 0, Status: statusReady},
		SlotState{Index: 1, Status: statusReady},
	)
	p.slots[0].ramGB = 8
	p.sops = &fakeSlotOps{outputsByBox: map[string]map[string]string{
		"pitlane-slot-0": {ramSpaceScript: ramOutput(100, 0, 1000, 1000)},
	}}
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 50 * gib}, nil)
	l, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1})
	if reason != "" || l.Slot != 1 {
		t.Fatalf("lease %+v reason %q, want the healthy disk slot", l, reason)
	}
}

func TestAdmitCanceledContextDoesNotAllocate(t *testing.T) {
	p, _ := diskAdmitPool(t, 20, SlotState{Index: 0, Status: statusReady})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if l, reason := p.Admit(ctx, Request{Owner: "o", TargetID: 1}); l.Slot != 0 || reason != WaitSlot {
		t.Fatalf("canceled Admit: lease %+v reason %q", l, reason)
	}
	if p.slots[0].Status != statusReady {
		t.Fatalf("canceled Admit changed the slot: %+v", p.slots[0].SlotState)
	}

	p2 := newTestPool("owner", SlotState{Index: 0, Status: statusReady})
	p2.slots[0].ramGB = 8
	started := make(chan struct{})
	p2.sops = &fakeSlotOps{execFn: func(ctx context.Context, _, _ string) (string, int, error) {
		close(started)
		<-ctx.Done()
		return "", -1, ctx.Err()
	}}
	ctx2, cancel2 := context.WithCancel(context.Background())
	type result struct {
		l      Lease
		reason string
	}
	done := make(chan result, 1)
	go func() {
		l, reason := p2.Admit(ctx2, Request{Owner: "o", TargetID: 1})
		done <- result{l, reason}
	}()
	<-started
	cancel2()
	select {
	case got := <-done:
		if got.l.Slot != 0 || got.reason != WaitSlot {
			t.Fatalf("canceled measurement: lease %+v reason %q", got.l, got.reason)
		}
	case <-time.After(time.Second):
		t.Fatal("Admit did not stop when its context was canceled")
	}
	if p2.slots[0].Status != statusReady {
		t.Fatalf("canceled measurement changed the slot: %+v", p2.slots[0].SlotState)
	}
}

func TestAdmitDiskPressureConcurrent(t *testing.T) {
	p, f := diskAdmitPool(t, 20,
		SlotState{Index: 0, Status: statusReady},
		SlotState{Index: 1, Status: statusReady},
		SlotState{Index: 2, Status: statusReady},
		SlotState{Index: 3, Status: statusReady},
	)
	for i := range 4 {
		p.slots[i].ramGB = 8
	}
	outputs := map[string]map[string]string{}
	for i := range 4 {
		outputs[slotName(i)] = map[string]string{ramSpaceScript: ramOutput(100, 50, 1000, 1000)}
	}
	p.sops = &fakeSlotOps{outputsByBox: outputs}

	var wg sync.WaitGroup
	leases := make([]Lease, 4)
	reasons := make([]string, 4)
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			leases[i], reasons[i] = p.Admit(context.Background(), Request{Owner: "o", TargetID: 1})
		}(i)
	}
	wg.Wait()
	seen := map[int]bool{}
	for i, reason := range reasons {
		if reason != "" {
			t.Fatalf("admit %d reason %q", i, reason)
		}
		if seen[leases[i].Slot] {
			t.Fatalf("slot %d admitted twice", leases[i].Slot)
		}
		seen[leases[i].Slot] = true
	}
	if len(seen) != 4 {
		t.Fatalf("admitted slots %v", seen)
	}
	if _, reason := p.Admit(context.Background(), Request{Owner: "o", TargetID: 1}); reason != WaitSlot {
		t.Fatalf("all busy: reason %q", reason)
	}
	// Low host disk is safe to observe concurrently too.
	f.set(DiskStats{TotalBytes: 100 * gib, FreeBytes: 1 * gib}, nil)
	var low sync.WaitGroup
	for range 4 {
		low.Add(1)
		go func() {
			defer low.Done()
			p.Admit(context.Background(), Request{Owner: "o", TargetID: 1})
		}()
	}
	low.Wait()
}
