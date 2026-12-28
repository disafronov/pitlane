package pool

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeDisk simulates the disk: every prune action frees a known amount.
type fakeDisk struct {
	free    int64
	freed   map[string]int64 // "slot/what" or volume name -> bytes freed
	vols    []volInfo
	images  []string // old runner images
	calls   []string
	freeErr error
	otherFS bool // actions cache on another filesystem
	p       *Pool
	// observed slot states while a slot is being pruned
	statusDuring map[int]string
	// containers mounting managed tool cache volumes (nil: none)
	toolUsers    []toolCacheMountUser
	toolUsersErr error
}

func (f *fakeDisk) freeBytes() (int64, error) { return f.free, f.freeErr }

func (f *fakeDisk) execSlot(_ context.Context, slot int, script string) error {
	what := "image"
	switch {
	case strings.Contains(script, "buildx_buildkit_"):
		what = "buildx"
	case strings.Contains(script, "builder prune"):
		what = "build"
	}
	key := fmt.Sprintf("%d/%s", slot, what)
	f.calls = append(f.calls, key)
	f.p.mu.Lock()
	f.statusDuring[slot] = f.p.slots[slot].Status
	f.p.mu.Unlock()
	f.free += f.freed[key]
	return nil
}

func (f *fakeDisk) onDisk(string) bool { return !f.otherFS }

func (f *fakeDisk) toolCacheMountUsers(context.Context) ([]toolCacheMountUser, error) {
	return f.toolUsers, f.toolUsersErr
}

func (f *fakeDisk) volumes(context.Context) ([]volInfo, error) { return f.vols, nil }

func (f *fakeDisk) unusedVolumes(context.Context) ([]string, error) {
	var out []string
	for _, v := range f.vols {
		if !v.InUse {
			out = append(out, v.Name)
		}
	}
	return out, nil
}

func (f *fakeDisk) removeVolume(_ context.Context, name string) error {
	f.calls = append(f.calls, "vol:"+name)
	f.free += f.freed[name]
	return nil
}

func (f *fakeDisk) oldRunnerImages(context.Context) ([]string, error) { return f.images, nil }

func (f *fakeDisk) removeImage(_ context.Context, ref string) error {
	f.calls = append(f.calls, "img:"+ref)
	f.free += f.freed[ref]
	return nil
}

const gib = int64(1) << 30

func newFake(p *Pool, free int64) *fakeDisk {
	return &fakeDisk{p: p, free: free, freed: map[string]int64{}, statusDuring: map[int]string{}}
}

func TestReclaimDiskNothingWhenEnoughSpace(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready"})
	f := newFake(p, 30*gib)
	if n := p.reclaimDisk(context.Background(), 20*gib, f); n != 0 || len(f.calls) != 0 {
		t.Fatalf("pruned with enough space: %v", f.calls)
	}
}

func TestReclaimDiskOrderAndStopsWhenAbove(t *testing.T) {
	p := newTestPool("owner",
		SlotState{Index: 0, Status: "busy", Owner: "acme"},
		SlotState{Index: 1, Status: "ready", Owner: "acme"},
		SlotState{Index: 2, Status: "ready"},
		SlotState{Index: 3, Status: "cleaning"},
	)
	f := newFake(p, 10*gib)
	f.freed["1/build"] = 5 * gib
	f.freed["2/build"] = 3 * gib
	f.freed["1/image"] = 5 * gib
	f.vols = []volInfo{{Name: "pitlane-cache-acme", Size: 50 * gib}}
	n := p.reclaimDisk(context.Background(), 20*gib, f)
	want := []string{"1/buildx", "2/buildx", "1/build", "2/build", "1/image"}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls %v, want %v", f.calls, want)
	}
	if n != 13*gib {
		t.Fatalf("freed %d", n)
	}
	for slot, st := range f.statusDuring {
		if st != "cleaning" {
			t.Errorf("slot %d was %q while pruned: it could have been handed out", slot, st)
		}
	}
	for i, want := range map[int]string{0: "busy", 1: "ready", 2: "ready", 3: "cleaning"} {
		if got := p.slots[i].Status; got != want {
			t.Errorf("slot %d status %q, want %q", i, got, want)
		}
	}
}

// The BuildKit state kept for named buildx builders is the first thing
// reclaimed: it has no size limit of its own.
func TestReclaimDiskRemovesBuildkitStateFirst(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready"})
	f := newFake(p, 10*gib)
	f.freed["0/buildx"] = 15 * gib
	if n := p.reclaimDisk(context.Background(), 20*gib, f); n != 15*gib {
		t.Fatalf("freed %d", n)
	}
	if got := strings.Join(f.calls, ","); got != "0/buildx" {
		t.Fatalf("calls %v, want only the buildx state", f.calls)
	}
	if slotPrunes[0].script != removeBuildkitStateScript {
		t.Fatalf("first slot prune is %q", slotPrunes[0].what)
	}
}

func TestReclaimDiskNeverTouchesBusyDirtyOrRetiringSlots(t *testing.T) {
	p := newTestPool("owner",
		SlotState{Index: 0, Status: "busy"},
		SlotState{Index: 1, Status: "ready"},
		SlotState{Index: 2, Status: "starting"},
		SlotState{Index: 3, Status: "error"},
	)
	p.slots[1].dirty = true
	f := newFake(p, 1*gib)
	p.reclaimDisk(context.Background(), 20*gib, f)
	for _, c := range f.calls {
		if !strings.HasPrefix(c, "vol:") {
			t.Fatalf("pruned a slot that is not idle: %s", c)
		}
	}
}

func TestReclaimDiskVolumesLargestUnusedFirst(t *testing.T) {
	p := newTestPool("owner")
	p.chowned["pitlane-cache-big"] = true
	f := newFake(p, 1*gib)
	f.vols = []volInfo{
		{Name: "pitlane-cache-used", Size: 90 * gib, InUse: true},
		{Name: "pitlane-cache-small", Size: 2 * gib},
		{Name: "pitlane-cache-big", Size: 10 * gib},
		{Name: "pitlane-toolcache-mid", Size: 5 * gib},
		{Name: "pitlane-slot-0-docker", Size: 80 * gib},
		{Name: "pitlane-slot-0-work", Size: 70 * gib},
		{Name: "pitlane-mirror-data", Size: 40 * gib},
	}
	f.freed["pitlane-cache-big"] = 10 * gib
	f.freed["pitlane-toolcache-mid"] = 5 * gib
	f.freed["pitlane-cache-small"] = 2 * gib
	p.reclaimDisk(context.Background(), 14*gib, f)
	want := []string{"vol:pitlane-cache-big", "vol:pitlane-toolcache-mid"}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls %v, want %v", f.calls, want)
	}
	if p.chowned["pitlane-cache-big"] {
		t.Fatal("removed volume still marked as prepared: it would be recreated root-owned")
	}
}

// Volumes no job can use any more go before anything a job would have to pull
// or build again, whatever the cache scope.
func TestReclaimDiskRemovesUnreachableVolumesFirst(t *testing.T) {
	names := []string{
		"pitlane-cache", "pitlane-cache.pnpm", "pitlane-toolcache",
		"pitlane-cache-acme", "pitlane-cache-acme.pnpm", "pitlane-toolcache-acme",
		"pitlane-strict-gone-cache", "pitlane-strict-gone-tools",
		"pitlane-mirror-data", "pitlane-slot-0-docker", "pitlane-slot-0-work",
	}
	strict := []string{"vol:pitlane-strict-gone-cache", "vol:pitlane-strict-gone-tools"}
	for scope, want := range map[string][]string{
		"shared": append([]string{"vol:pitlane-cache-acme", "vol:pitlane-cache-acme.pnpm", "vol:pitlane-toolcache-acme"}, strict...),
		"owner":  append([]string{"vol:pitlane-cache", "vol:pitlane-cache.pnpm", "vol:pitlane-toolcache"}, strict...),
	} {
		t.Run(scope, func(t *testing.T) {
			p := newTestPool(scope, SlotState{Index: 0, Status: "ready"})
			f := newFake(p, 10*gib)
			for _, n := range names {
				f.vols = append(f.vols, volInfo{Name: n})
			}
			f.vols = append(f.vols, volInfo{Name: "pitlane-strict-running-cache", InUse: true})
			f.freed["pitlane-strict-gone-tools"] = 15 * gib // the last one frees enough
			p.reclaimDisk(context.Background(), 20*gib, f)
			if strings.Join(f.calls, ",") != strings.Join(want, ",") {
				t.Fatalf("calls %v, want %v", f.calls, want)
			}
		})
	}
}

// Once enough is free the other unreachable volumes stay, and one that Docker
// refuses to remove does not stop the run.
func TestReclaimDiskUnreachableStopsOrGoesOn(t *testing.T) {
	p := newTestPool("shared", SlotState{Index: 0, Status: "ready"})
	p.chowned["pitlane-cache-b"] = true
	f := &volFailDisk{fakeDisk: newFake(p, 10*gib), fail: map[string]bool{"pitlane-cache-a": true}}
	f.vols = []volInfo{{Name: "pitlane-cache-a"}, {Name: "pitlane-cache-b"}, {Name: "pitlane-cache-c"}}
	f.freed["pitlane-cache-b"] = 10 * gib // exactly the minimum
	p.reclaimDisk(context.Background(), 20*gib, f)
	if got := strings.Join(f.calls, ","); got != "vol:pitlane-cache-a,vol:pitlane-cache-b" {
		t.Fatalf("calls %v", f.calls)
	}
	if p.chowned["pitlane-cache-b"] {
		t.Fatal("removed volume still marked as prepared")
	}
}

// The slots are still pruned when the volumes cannot be listed.
func TestReclaimDiskUnreachableListFails(t *testing.T) {
	p := newTestPool("shared", SlotState{Index: 0, Status: "ready"})
	f := &volFailDisk{fakeDisk: newFake(p, 10*gib), listErr: errors.New("daemon down")}
	f.freed["0/build"] = 15 * gib
	p.reclaimDisk(context.Background(), 20*gib, f)
	if got := strings.Join(f.calls, ","); got != "0/buildx,0/build" {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestReclaimDiskStopsWhenSpaceUnknown(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready"})
	f := newFake(p, 1*gib)
	f.freeErr = errors.New("statfs failed")
	if p.reclaimDisk(context.Background(), 20*gib, f); len(f.calls) != 0 {
		t.Fatalf("pruned without knowing free space: %v", f.calls)
	}
}

func TestEnsureFreeDiskDisabled(t *testing.T) {
	p := newTestPool("owner")
	p.cfg.MinFreeDiskGB = 0
	p.EnsureFreeDisk(context.Background()) // must not touch Docker (nil client)
}

// dockerDiskOps against a fake Docker API: only managed volumes are listed,
// in use when a container mounts them or Docker counts a reference.
func TestDockerDiskOpsVolumes(t *testing.T) {
	p := newTestPool("owner")
	managed := map[string]string{LabelManaged: "true"}
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /system/df": reply(map[string]any{"Volumes": []map[string]any{
			{"Name": "pitlane-cache-a", "Labels": managed, "UsageData": map[string]any{"Size": 10, "RefCount": 0}},
			{"Name": "pitlane-cache-b", "Labels": managed, "UsageData": map[string]any{"Size": 20, "RefCount": 0}},
			{"Name": "pitlane-cache-c", "Labels": managed, "UsageData": map[string]any{"Size": 30, "RefCount": 1}},
			{"Name": "pitlane-cache-d", "Labels": managed},
			{"Name": "other", "Labels": map[string]string{}},
		}}),
		"GET /containers/json": reply([]map[string]any{{"Id": "c1", "Mounts": []map[string]any{{"Name": "pitlane-cache-b"}}}}),
	})
	vols, err := dockerDiskOps{p}.volumes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []volInfo{{"pitlane-cache-a", 10, false}, {"pitlane-cache-b", 20, true}, {"pitlane-cache-c", 30, true}, {"pitlane-cache-d", -1, false}}
	if fmt.Sprint(vols) != fmt.Sprint(want) {
		t.Fatalf("volumes: %v", vols)
	}
}

func TestDockerDiskOpsUnusedVolumes(t *testing.T) {
	p := newTestPool("owner")
	var query string
	volumes := func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Get("filters")
		reply(map[string]any{"Volumes": []map[string]any{{"Name": "pitlane-cache-b"}, {"Name": "pitlane-cache-c"}, {"Name": "pitlane-cache-a"}}})(w, r)
	}
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /volumes":         volumes,
		"GET /containers/json": reply([]map[string]any{{"Id": "c1", "Mounts": []map[string]any{{"Name": "pitlane-cache-b"}}}}),
	})
	got, err := dockerDiskOps{p}.unusedVolumes(context.Background())
	if err != nil || strings.Join(got, ",") != "pitlane-cache-a,pitlane-cache-c" {
		t.Fatalf("unused volumes %v, error %v", got, err)
	}
	if !strings.Contains(query, LabelManaged+"=true") {
		t.Fatalf("filters %q: only Pitlane's own volumes may be listed", query)
	}

	for name, routes := range map[string]map[string]http.HandlerFunc{
		"volumes":    {"GET /volumes": replyStatus(http.StatusInternalServerError)},
		"containers": {"GET /volumes": volumes, "GET /containers/json": replyStatus(http.StatusInternalServerError)},
	} {
		newDockerAPI(t, p, routes)
		if _, err := (dockerDiskOps{p}).unusedVolumes(context.Background()); err == nil {
			t.Fatalf("a failed list of %s must be reported", name)
		}
	}
}

// A slot prune that fails is logged and the run goes on with the next slot.
func TestReclaimDiskSlotPruneFailureGoesOn(t *testing.T) {
	p := newTestPool("owner",
		SlotState{Index: 0, Status: "ready"},
		SlotState{Index: 1, Status: "ready"},
	)
	f := &failingDisk{fakeDisk: newFake(p, 10*gib), failSlot: 0}
	f.freed["1/build"] = 15 * gib
	n := p.reclaimDisk(context.Background(), 20*gib, f)
	if n != 15*gib || strings.Join(f.calls, ",") != "0/buildx,1/buildx,0/build,1/build" {
		t.Fatalf("freed %d, calls %v", n, f.calls)
	}
	if p.slots[0].Status != "ready" {
		t.Fatalf("a slot whose prune failed must be released again, is %q", p.slots[0].Status)
	}
}

type failingDisk struct {
	*fakeDisk
	failSlot int
}

func (f *failingDisk) execSlot(ctx context.Context, slot int, script string) error {
	if err := f.fakeDisk.execSlot(ctx, slot, script); err != nil {
		return err
	}
	if slot == f.failSlot {
		return errExit(1)
	}
	return nil
}

// A slot retired while it was being pruned is removed, not handed out again.
func TestUnclaimRemovesSlotRetiredMeanwhile(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready"}, SlotState{Index: 1, Status: "ready"})
	routes, _ := execRoutes(t, func(_, _ string) (string, int) { return "", 0 })
	routes["DELETE /containers/pitlane-slot-0"] = replyStatus(http.StatusNoContent)
	newDockerAPI(t, p, routes)
	if !p.claimIdle(0) || !p.claimIdle(1) {
		t.Fatal("idle slots must be claimable")
	}
	if p.claimIdle(0) {
		t.Fatal("a slot being pruned must not be claimed twice")
	}
	p.slots[0].retire = true
	p.unclaim(context.Background(), 0)
	p.unclaim(context.Background(), 1)
	p.unclaim(context.Background(), 9) // gone meanwhile: nothing to do
	if _, ok := p.slots[0]; ok {
		t.Fatal("a slot retired during its prune must be removed")
	}
	if p.slots[1].Status != "ready" {
		t.Fatalf("slot 1 is %q", p.slots[1].Status)
	}
}

func TestIdleSlotsOnlyReadyAndClean(t *testing.T) {
	p := newTestPool("owner",
		SlotState{Index: 3, Status: "ready"},
		SlotState{Index: 1, Status: "ready"},
		SlotState{Index: 2, Status: "ready"},
		SlotState{Index: 4, Status: "busy"},
	)
	p.slots[2].retire = true
	got := p.idleSlots()
	if len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("idle slots %v, want [1 3]", got)
	}
}

// The volume pass stops as soon as there is enough space, keeps going past a
// volume Docker refuses to remove, and gives up when it cannot list them.
func TestReclaimDiskVolumeFailures(t *testing.T) {
	p := newTestPool("owner")
	f := &volFailDisk{fakeDisk: newFake(p, 1*gib), fail: map[string]bool{"pitlane-cache-big": true}}
	f.vols = []volInfo{{Name: "pitlane-cache-big", Size: 10 * gib}, {Name: "pitlane-cache-mid", Size: 5 * gib}, {Name: "pitlane-cache-small", Size: 1 * gib}}
	f.freed["pitlane-cache-mid"] = 30 * gib
	n := p.reclaimDisk(context.Background(), 20*gib, f)
	if got := strings.Join(f.calls, ","); got != "vol:pitlane-cache-big,vol:pitlane-cache-mid" || n != 30*gib {
		t.Fatalf("calls %v freed %d: must go past a failed removal and stop once there is room", f.calls, n)
	}

	f = &volFailDisk{fakeDisk: newFake(p, 1*gib), listErr: errors.New("daemon down")}
	f.vols = []volInfo{{Name: "pitlane-cache-big", Size: 10 * gib}}
	if p.reclaimDisk(context.Background(), 20*gib, f); len(f.calls) != 0 {
		t.Fatalf("removed volumes it could not list: %v", f.calls)
	}
}

type volFailDisk struct {
	*fakeDisk
	fail    map[string]bool
	listErr error
}

func (f *volFailDisk) volumes(ctx context.Context) ([]volInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.fakeDisk.volumes(ctx)
}

func (f *volFailDisk) unusedVolumes(ctx context.Context) ([]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.fakeDisk.unusedVolumes(ctx)
}

func (f *volFailDisk) removeVolume(ctx context.Context, name string) error {
	if f.fail[name] {
		f.calls = append(f.calls, "vol:"+name)
		return errors.New("volume in use")
	}
	return f.fakeDisk.removeVolume(ctx, name)
}

// Free space becoming unknown between two steps stops the run.
func TestReclaimDiskStopsWhenSpaceBecomesUnknown(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: "ready"}, SlotState{Index: 1, Status: "ready"})
	f := &flakyFree{fakeDisk: newFake(p, 1*gib)}
	f.vols = []volInfo{{Name: "pitlane-cache-big", Size: 10 * gib}}
	p.reclaimDisk(context.Background(), 20*gib, f)
	if got := strings.Join(f.calls, ","); got != "0/buildx" {
		t.Fatalf("calls %v: pruning must stop once the free space is unknown", f.calls)
	}
}

// flakyFree answers the first freeBytes, then fails.
type flakyFree struct {
	*fakeDisk
	asked int
}

func (f *flakyFree) freeBytes() (int64, error) {
	f.asked++
	if f.asked > 1 {
		return 0, errors.New("statfs failed")
	}
	return f.free, nil
}

func TestEnsureFreeDisk(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	p.cfg.MinFreeDiskGB = 20
	p.env.statfs = func(string) (int64, int64, error) { return 100 * gib, 50 * gib, nil }
	p.EnsureFreeDisk(context.Background()) // enough space: nothing to do, Docker never asked

	// A reclaim already running makes the call return at once.
	p.env.statfs = func(string) (int64, int64, error) {
		t.Error("statfs called while another reclaim runs")
		return 0, 0, nil
	}
	p.pruneMu.Lock()
	p.EnsureFreeDisk(context.Background())
	p.pruneMu.Unlock()
}

func TestDockerDiskOps(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	p.env.statfs = func(string) (int64, int64, error) { return 100, 40, nil }
	d := dockerDiskOps{p}
	if free, err := d.freeBytes(); err != nil || free != 40 {
		t.Fatalf("freeBytes: %d %v", free, err)
	}
	p.env.statfs = func(string) (int64, int64, error) { return 0, 0, errors.New("boom") }
	if _, err := d.freeBytes(); err == nil {
		t.Fatal("a statfs failure must be reported")
	}

	// A script's exit code is an error, as is a failed exec.
	for _, tc := range []struct {
		name string
		code int
		want string
	}{{"ok", 0, ""}, {"failed", 2, "exit code 2"}, {"no exec", -1, "fake error"}} {
		routes, _ := execRoutes(t, func(_, _ string) (string, int) { return "", tc.code }, "pitlane-slot-3")
		newDockerAPI(t, p, routes)
		err := d.execSlot(context.Background(), 3, "docker builder prune")
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
}

// removeVolume is not forced, and a volume already gone is a success.
func TestDockerDiskOpsRemoveVolume(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		wantErr bool
	}{{"removed", http.StatusNoContent, false}, {"already gone", http.StatusNotFound, false}, {"in use", http.StatusConflict, true}, {"daemon error", http.StatusInternalServerError, true}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool("owner")
			var force string
			newDockerAPI(t, p, map[string]http.HandlerFunc{"DELETE /volumes/pitlane-cache-a": func(w http.ResponseWriter, r *http.Request) {
				force = r.URL.Query().Get("force")
				replyStatus(tc.status)(w, r)
			}})
			err := dockerDiskOps{p}.removeVolume(context.Background(), "pitlane-cache-a")
			if (err != nil) != tc.wantErr {
				t.Fatalf("error %v, want error: %v", err, tc.wantErr)
			}
			if force == "1" || force == "true" {
				t.Fatal("a disk-pressure removal must not be forced: Docker has to refuse a volume in use")
			}
		})
	}
}

func TestDockerDiskOpsVolumesErrors(t *testing.T) {
	p := newTestPool("owner")
	newDockerAPI(t, p, map[string]http.HandlerFunc{"GET /system/df": replyStatus(http.StatusInternalServerError)})
	if _, err := (dockerDiskOps{p}).volumes(context.Background()); err == nil {
		t.Fatal("a failed disk usage call must be reported")
	}
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /system/df":       reply(map[string]any{"Volumes": []any{}}),
		"GET /containers/json": replyStatus(http.StatusInternalServerError),
	})
	if _, err := (dockerDiskOps{p}).volumes(context.Background()); err == nil {
		t.Fatal("without the container list a volume cannot be called unused: report it")
	}
}

func TestDockerDiskOpsOnDisk(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	dir := t.TempDir()
	p.cfg.StateFile = filepath.Join(dir, "slots.json")
	d := dockerDiskOps{p}
	if !d.onDisk(dir) {
		t.Fatal("a directory next to the state file is on the watched filesystem")
	}
	if d.onDisk(filepath.Join(dir, "missing")) {
		t.Fatal("a directory that cannot be statted is not known to be on the disk")
	}
}

func TestDiskPathFallbacks(t *testing.T) {
	p := newTestPool("owner")
	p.env = testHost(t)
	if got := p.DiskPath(); got != "." {
		t.Fatalf("no Docker directory and no state file: %q", got)
	}
	p.env.dockerRoot = ""
	p.cfg.StateFile = "/data/slots.json"
	if got := p.DiskPath(); got != "/data" {
		t.Fatalf("got %q", got)
	}
}

func TestDockerDiskUsageOfSlotVolumes(t *testing.T) {
	p := newTestPool("owner")
	managed := map[string]string{LabelManaged: "true"}
	newDockerAPI(t, p, map[string]http.HandlerFunc{"GET /system/df": reply(map[string]any{"Volumes": []map[string]any{
		{"Name": "pitlane-slot-0-docker", "Labels": managed, "UsageData": map[string]any{"Size": 7, "RefCount": 1}},
		{"Name": "pitlane-slot-1-docker", "Labels": managed},
		{"Name": "foreign", "Labels": map[string]string{}, "UsageData": map[string]any{"Size": 9}},
	}})})
	got := p.DiskUsage(context.Background())
	if len(got) != 1 || got["pitlane-slot-0-docker"] != 7 {
		t.Fatalf("disk usage %v", got)
	}
	newDockerAPI(t, p, map[string]http.HandlerFunc{"GET /system/df": replyStatus(http.StatusInternalServerError)})
	if got := p.DiskUsage(context.Background()); len(got) != 0 {
		t.Fatalf("on error: %v", got)
	}
}

// Under disk pressure an idle slot daemon's tool cache mount may be detached
// and its volume removed, but only when no active or reserved lease needs it
// and no other container references it.
func TestReclaimDiskReclaimsIdleToolCacheSafely(t *testing.T) {
	const idleVol, busyVol, runnerVol = "pitlane-toolcache-acme", "pitlane-toolcache-other", "pitlane-toolcache-run"
	for _, tc := range []struct {
		name      string
		setup     func(*Pool)
		users     []toolCacheMountUser
		wantCalls []string
	}{
		{
			name: "all mounters are idle slots",
			setup: func(p *Pool) {
				p.slots[0].toolVol = idleVol
				p.slots[1].toolVol = idleVol
				p.slots[2].toolVol = busyVol
				p.slots[3].toolVol = runnerVol
			},
			users: []toolCacheMountUser{
				{Volume: idleVol, Slot: 0, Daemon: true},
				{Volume: idleVol, Slot: 1, Daemon: true},
				{Volume: busyVol, Slot: 2, Daemon: true},
				{Volume: runnerVol, Slot: 3, Daemon: true},
				{Volume: runnerVol, Slot: -1}, // a runner container still uses it
			},
			wantCalls: []string{"vol:" + idleVol},
		},
		{
			name: "reserved lease on the same idle-looking slot",
			setup: func(p *Pool) {
				p.slots[0].toolVol = idleVol
				p.reserved = map[int]int64{0: 1 << 20}
			},
			users: []toolCacheMountUser{{Volume: idleVol, Slot: 0, Daemon: true}},
		},
		{
			name: "another busy daemon mounts the same volume",
			setup: func(p *Pool) {
				p.slots[0].toolVol = idleVol
				p.slots[2].toolVol = idleVol
			},
			users: []toolCacheMountUser{
				{Volume: idleVol, Slot: 0, Daemon: true},
				{Volume: idleVol, Slot: 2, Daemon: true},
			},
		},
		{
			name: "pending owner-change wipe has an active lease",
			setup: func(p *Pool) {
				p.slots[0].toolVol = idleVol
				p.slots[2].wiping = true
			},
			users: []toolCacheMountUser{{Volume: idleVol, Slot: 0, Daemon: true}},
		},
		{
			name: "unmanaged container uses the volume",
			setup: func(p *Pool) {
				p.slots[0].toolVol = idleVol
			},
			users: []toolCacheMountUser{
				{Volume: idleVol, Slot: 0, Daemon: true},
				{Volume: idleVol, Slot: -1},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool("owner",
				SlotState{Index: 0, Status: statusReady, Owner: "acme"},
				SlotState{Index: 1, Status: statusReady, Owner: "acme"},
				SlotState{Index: 2, Status: statusBusy, Owner: "other"},
				SlotState{Index: 3, Status: statusBusy, Owner: "run"},
			)
			tc.setup(p)
			ops := &fakeSlotOps{}
			p.sops = ops
			f := newFake(p, 1*gib)
			f.vols = []volInfo{
				{Name: idleVol, Size: 10 * gib, InUse: true},
				{Name: busyVol, Size: 20 * gib, InUse: true},
				{Name: runnerVol, Size: 30 * gib, InUse: true},
			}
			f.toolUsers = tc.users
			f.freed[idleVol] = 10 * gib
			p.chowned[idleVol] = true
			n := p.reclaimDisk(context.Background(), 5*gib, f)
			var gotVols []string
			for _, c := range f.calls {
				if strings.HasPrefix(c, "vol:") {
					gotVols = append(gotVols, c)
				}
			}
			if !slices.Equal(gotVols, tc.wantCalls) {
				t.Fatalf("removed volumes %v, want %v (all calls %v)", gotVols, tc.wantCalls, f.calls)
			}
			if len(tc.wantCalls) == 0 {
				if len(ops.syncVols) != 0 || n != 0 {
					t.Fatalf("reclaimed a needed tool cache: synced %v freed %d", ops.syncVols, n)
				}
				return
			}
			if n != 10*gib {
				t.Fatalf("freed %d, want 10 GiB", n)
			}
			if len(ops.syncVols) != 2 || ops.syncVols[0] != "" || ops.syncVols[1] != "" {
				t.Fatalf("idle daemons were not detached one by one: synced %v", ops.syncVols)
			}
			for _, i := range []int{0, 1} {
				if s := p.slots[i]; s.Status != statusReady || s.toolVol != "" {
					t.Fatalf("slot %d after reclaim: %+v toolVol=%q", i, s.SlotState, s.toolVol)
				}
			}
			if p.slots[2].toolVol != busyVol || p.slots[3].toolVol != runnerVol {
				t.Fatalf("busy slot tool caches changed: %q %q", p.slots[2].toolVol, p.slots[3].toolVol)
			}
			if p.chowned[idleVol] {
				t.Fatal("removed tool cache volume still marked as prepared")
			}
		})
	}
}

// If detaching an idle slot from its tool cache fails, the slot must not be
// returned to the ready pool and the volume must not be removed.
func TestReclaimDiskIdleToolCacheDetachFailure(t *testing.T) {
	const vol = "pitlane-toolcache-acme"
	p := newTestPool("owner", SlotState{Index: 0, Status: statusReady, Owner: "acme"})
	p.slots[0].toolVol = vol
	p.sops = &fakeSlotOps{syncErr: errors.New("daemon down")}
	f := newFake(p, 1*gib)
	f.vols = []volInfo{{Name: vol, Size: 10 * gib, InUse: true}}
	f.toolUsers = []toolCacheMountUser{{Volume: vol, Slot: 0, Daemon: true}}
	p.reclaimDisk(context.Background(), 5*gib, f)
	for _, c := range f.calls {
		if strings.HasPrefix(c, "vol:") {
			t.Fatalf("removed a tool cache whose mount could not be detached: %v", f.calls)
		}
	}
	if s := p.slots[0]; s.Status != statusError || s.toolVol != vol {
		t.Fatalf("slot after failed detach: %+v toolVol=%q", s.SlotState, s.toolVol)
	}
}

// dockerDiskOps.toolCacheMountUsers reports which containers mount managed
// tool cache volumes and which of them are slot daemons.
func TestDockerDiskOpsToolCacheMountUsers(t *testing.T) {
	p := newTestPool("owner")
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /containers/json": reply([]map[string]any{
			{"Id": "dind", "Labels": map[string]string{LabelManaged: "true", LabelRole: "dind", LabelSlot: "0"},
				"Mounts": []map[string]any{{"Type": "volume", "Name": "pitlane-toolcache-acme", "Destination": runnerToolDir}}},
			{"Id": "runner", "Labels": map[string]string{LabelManaged: "true", LabelRole: "runner", LabelSlot: "0"},
				"Mounts": []map[string]any{{"Type": "volume", "Name": "pitlane-toolcache-acme", "Destination": runnerToolDir}}},
			{"Id": "foreign", "Mounts": []map[string]any{{"Name": "pitlane-toolcache-foreign"}}},
			{"Id": "no-slot", "Labels": map[string]string{LabelManaged: "true", LabelRole: "dind"},
				"Mounts": []map[string]any{{"Name": "pitlane-toolcache-noslot"}}},
			{"Id": "label-only", "Labels": map[string]string{LabelManaged: "true", LabelRole: "dind", LabelSlot: "2", LabelToolVol: "pitlane-toolcache-labeled"}},
			{"Id": "unrelated", "Labels": map[string]string{LabelManaged: "true", LabelRole: "dind", LabelSlot: "1"},
				"Mounts": []map[string]any{{"Name": "pitlane-cache-acme"}}},
		}),
	})
	got, err := dockerDiskOps{p}.toolCacheMountUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []toolCacheMountUser{
		{Volume: "pitlane-toolcache-acme", Slot: 0, Daemon: true},
		{Volume: "pitlane-toolcache-acme", Slot: -1},
		{Volume: "pitlane-toolcache-foreign", Slot: -1},
		{Volume: "pitlane-toolcache-noslot", Slot: -1},
		{Volume: "pitlane-toolcache-labeled", Slot: 2, Daemon: true},
	}
	if len(got) != len(want) {
		t.Fatalf("mount users %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("mount users[%d] = %+v, want %+v (all %+v)", i, got[i], want[i], got)
		}
	}
}
