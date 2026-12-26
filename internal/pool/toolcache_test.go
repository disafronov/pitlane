package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker/docker/api/types/mount"
)

// The slot daemon must mount the job's tool cache at the path the runner
// passes to job containers as /__t.
func TestDindSpecMountsToolCache(t *testing.T) {
	const vol = "pitlane-toolcache-acme"
	cc, hc, _ := dindSpec(Config{DindImage: "dind:test"}, 2, vol)
	if cc.Labels[LabelToolVol] != vol {
		t.Fatalf("labels: %v", cc.Labels)
	}
	if !hasMount(hc.Mounts, vol, runnerToolDir, mount.TypeVolume) || len(hc.Mounts) != 4 {
		t.Fatalf("mounts: %+v", hc.Mounts)
	}
	cc, hc, _ = dindSpec(Config{DindImage: "dind:test", RAMDiskGB: 1, MemoryMB: 1024}, 2, vol)
	if cc.Labels[LabelToolVol] != vol {
		t.Fatalf("RAM disk labels: %v", cc.Labels)
	}
	if !hasMount(hc.Mounts, vol, runnerToolDir, mount.TypeVolume) || len(hc.Mounts) != 3 {
		t.Fatalf("RAM disk mounts: %+v", hc.Mounts)
	}
	// No tool volume for slots without a trusted owner (or before the first
	// job gives them one).
	cc, hc, _ = dindSpec(Config{DindImage: "dind:test"}, 2, "")
	if _, ok := cc.Labels[LabelToolVol]; ok || hasMount(hc.Mounts, vol, runnerToolDir, mount.TypeVolume) {
		t.Fatalf("unexpected tool cache mount: labels=%v mounts=%+v", cc.Labels, hc.Mounts)
	}
}

func hasMount(mounts []mount.Mount, source, target string, typ mount.Type) bool {
	for _, m := range mounts {
		if m.Source == source && m.Target == target && m.Type == typ {
			return true
		}
	}
	return false
}

// syncToolVol leaves a matching slot daemon alone, and recreates one with the
// wrong tool cache mount while keeping its volumes.
func TestDockerSlotOpsSyncToolVol(t *testing.T) {
	const vol = "pitlane-toolcache-acme"
	for _, tc := range []struct {
		name       string
		currentVol string
		wantVol    string
		recreate   bool
	}{
		{"already mounted", vol, vol, false},
		{"replace mount", "", vol, true},
		{"remove mount", vol, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool("owner", SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
			p.sops = &fakeSlotOps{}
			for _, v := range append(slotVolumes(0), vol) {
				p.chowned[v] = true
			}
			p.slots[0].toolVol = tc.currentVol

			removed := false
			var created struct {
				Labels     map[string]string `json:"Labels"`
				HostConfig struct {
					Mounts []struct {
						Type   string `json:"Type"`
						Source string `json:"Source"`
						Target string `json:"Target"`
					} `json:"Mounts"`
				} `json:"HostConfig"`
			}
			routes := map[string]http.HandlerFunc{
				"GET /networks/pitlane-slot-0": reply(map[string]string{"Id": "net"}),
				"GET /containers/pitlane-slot-0/json": func(w http.ResponseWriter, r *http.Request) {
					if removed {
						replyStatus(http.StatusNotFound)(w, r)
						return
					}
					labels := map[string]string{LabelSpec: slotSpecVersion}
					if tc.currentVol != "" {
						labels[LabelToolVol] = tc.currentVol
					}
					reply(map[string]any{"Id": "c", "Config": map[string]any{"Labels": labels}, "State": map[string]any{"Running": true}})(w, r)
				},
				"DELETE /containers/pitlane-slot-0": func(w http.ResponseWriter, r *http.Request) {
					removed = true
					replyStatus(http.StatusNoContent)(w, r)
				},
				"POST /containers/create": func(w http.ResponseWriter, r *http.Request) {
					if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
						t.Errorf("decode create: %v", err)
					}
					reply(map[string]string{"Id": "new"})(w, r)
				},
				"POST /containers/pitlane-slot-0/start": replyStatus(http.StatusNoContent),
			}
			api := newDockerAPI(t, p, routes)
			if err := (dockerSlotOps{p}).syncToolVol(context.Background(), 0, tc.wantVol); err != nil {
				t.Fatal(err)
			}
			if p.slotToolVol(0) != tc.wantVol {
				t.Fatalf("slot tool volume %q, want %q", p.slotToolVol(0), tc.wantVol)
			}
			if removed != tc.recreate {
				t.Fatalf("recreated=%v, want %v (calls %v)", removed, tc.recreate, api.called())
			}
			if !tc.recreate {
				if !slices.Equal(api.called(), []string{"GET /containers/pitlane-slot-0/json"}) {
					t.Fatalf("calls %v", api.called())
				}
				return
			}
			if created.Labels[LabelToolVol] != tc.wantVol {
				t.Fatalf("new labels: %v", created.Labels)
			}
			var found bool
			for _, m := range created.HostConfig.Mounts {
				if m.Source == tc.wantVol && m.Target == runnerToolDir && m.Type == string(mount.TypeVolume) && tc.wantVol != "" {
					found = true
				}
				if tc.wantVol == "" && m.Target == runnerToolDir {
					t.Fatalf("stale tool cache mount kept: %+v", m)
				}
			}
			if tc.wantVol != "" && !found {
				t.Fatalf("new container mounts: %+v", created.HostConfig.Mounts)
			}
			if !slices.Contains(api.called(), "DELETE /containers/pitlane-slot-0") {
				t.Fatalf("old daemon not removed: %v", api.called())
			}
		})
	}
}

// Prepare ensures the slot daemon gets the lease's tool cache volume: the
// owner's (or shared) volume for normal jobs, the runner's throwaway volume
// for strict jobs. A wipe creates the new daemon with it directly.
func TestPrepareMountsToolCacheForLease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scope  string
		owner  string
		strict bool
		runner string
		wipe   bool
		want   string
	}{
		{"owner scope", scopeOwner, "acme", false, "", false, "pitlane-toolcache-acme"},
		{"shared scope", scopeShared, "acme", false, "", false, "pitlane-toolcache"},
		{"strict job", scopeOwner, StrictOwner, true, "pitlane-x", false, "pitlane-strict-pitlane-x-tools"},
		{"owner change wipe", scopeOwner, "acme", false, "", true, "pitlane-toolcache-acme"},
		{"strict wipe", scopeShared, StrictOwner, true, "pitlane-x", true, "pitlane-strict-pitlane-x-tools"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := &fakeSlotOps{}
			prev := tc.owner
			if tc.wipe {
				prev = "other"
			}
			p := newTestPool(tc.scope, SlotState{Index: 0, Status: statusReady, Owner: prev})
			p.sops = ops
			p.externals[0] = externalsKey("sha256:runner")
			l := Lease{Slot: 0, Owner: tc.owner, TargetID: 1, Strict: tc.strict, Runner: tc.runner, wipe: tc.wipe}
			if err := p.Prepare(context.Background(), l); err != nil {
				t.Fatal(err)
			}
			if len(ops.syncVols) != 1 || ops.syncVols[0] != tc.want {
				t.Fatalf("synced tool volumes %v, want [%s]", ops.syncVols, tc.want)
			}
			if p.slotToolVol(0) != tc.want {
				t.Fatalf("slot tool volume %q, want %q", p.slotToolVol(0), tc.want)
			}
			if tc.wipe {
				if len(ops.wipeVols) != 1 || ops.wipeVols[0] != tc.want {
					t.Fatalf("wipe tool volumes %v, want [%s]", ops.wipeVols, tc.want)
				}
			} else if len(ops.wipeVols) != 0 {
				t.Fatalf("unexpected wipes %v", ops.wipeVols)
			}
		})
	}
}

func TestPrepareReportsToolCacheSyncFailure(t *testing.T) {
	ops := &fakeSlotOps{syncErr: errNoHostAccess}
	p := newTestPool("owner", SlotState{Index: 0, Status: statusReady, Owner: "acme"})
	p.sops = ops
	p.externals[0] = externalsKey("sha256:runner")
	err := p.Prepare(context.Background(), Lease{Slot: 0, Owner: "acme", TargetID: 1})
	if err == nil || !strings.Contains(err.Error(), "tool cache") {
		t.Fatalf("Prepare: %v", err)
	}
}

func TestStrictReleaseUnmountsToolCache(t *testing.T) {
	ops := &fakeSlotOps{}
	p := newTestPool("owner", SlotState{Index: 0, Status: statusBusy, Owner: StrictOwner})
	p.sops = ops
	p.slots[0].toolVol = "pitlane-strict-pitlane-a-tools"
	p.Release(context.Background(), Lease{Slot: 0, Owner: StrictOwner, Strict: true, Runner: "pitlane-a"})
	if len(ops.wipeVols) != 1 || ops.wipeVols[0] != "" {
		t.Fatalf("strict release wipes with %v, want an empty tool cache", ops.wipeVols)
	}
	if p.slotToolVol(0) != "" {
		t.Fatalf("strict release left tool volume %q", p.slotToolVol(0))
	}
}

func TestRestoredSlotToolCache(t *testing.T) {
	for _, tc := range []struct {
		scope string
		owner string
		want  string
	}{
		{scopeOwner, "acme", "pitlane-toolcache-acme"},
		{scopeShared, "acme", "pitlane-toolcache"},
		{scopeOwner, UnknownOwner, ""},
		{scopeOwner, StrictOwner, ""},
	} {
		p := newTestPool(tc.scope)
		p.restored[0] = persistedSlot{Owner: tc.owner}
		if got := p.restoredSlotLocked(0).toolVol; got != tc.want {
			t.Errorf("%s/%s: tool volume %q, want %q", tc.scope, tc.owner, got, tc.want)
		}
	}
}

func TestAdoptedRunnerToolCache(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: statusReady})
	p.adoptContainer("cid", map[string]string{
		LabelSlot: "0", LabelTarget: "7", LabelOwner: "acme", LabelRunner: "pitlane-a", LabelStrict: "true",
	}, "running", 0)
	if got := p.slotToolVol(0); got != "pitlane-strict-pitlane-a-tools" {
		t.Fatalf("adopted strict runner tool volume %q", got)
	}
}

type toolCreateRequest struct {
	Labels     map[string]string `json:"Labels"`
	HostConfig struct {
		Mounts []struct {
			Type   string `json:"Type"`
			Source string `json:"Source"`
			Target string `json:"Target"`
		} `json:"Mounts"`
	} `json:"HostConfig"`
}

// toolMountRoutes answers the chown init containers of vols (with distinct
// container IDs) and hands slot 0's daemon create request to dindCreate.
func toolMountRoutes(t *testing.T, vols []string, dindCreate func(*toolCreateRequest, http.ResponseWriter, *http.Request)) map[string]http.HandlerFunc {
	t.Helper()
	routes := map[string]http.HandlerFunc{}
	for _, v := range vols {
		routes["GET /volumes/"+v] = reply(map[string]string{"Name": v})
		id := "init-" + v
		routes["POST /containers/"+id+"/start"] = replyStatus(http.StatusNoContent)
		routes["POST /containers/"+id+"/wait"] = reply(map[string]any{"StatusCode": 0})
		routes["DELETE /containers/"+id] = replyStatus(http.StatusNoContent)
	}
	routes["POST /containers/create"] = func(w http.ResponseWriter, r *http.Request) {
		var req toolCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode create: %v", err)
			replyStatus(http.StatusBadRequest)(w, r)
			return
		}
		if r.URL.Query().Get("name") != slotName(0) {
			if len(req.HostConfig.Mounts) != 1 {
				t.Errorf("volume init container mounts: %+v", req.HostConfig.Mounts)
				replyStatus(http.StatusBadRequest)(w, r)
				return
			}
			reply(map[string]string{"Id": "init-" + req.HostConfig.Mounts[0].Source})(w, r)
			return
		}
		dindCreate(&req, w, r)
	}
	return routes
}

// Every path that creates a slot daemon with the tool cache volume must hold
// volMu.RLock across the volume's chown and its ContainerCreate, just like
// StartRunner: otherwise a concurrent disk reclaim can remove the chowned
// (but not yet mounted) volume and Docker recreates it root-owned.
func TestMountToolCachePathsHoldVolumeLock(t *testing.T) {
	const vol = "pitlane-toolcache-acme"
	checkMount := func(t *testing.T, p *Pool, createdCh <-chan toolCreateRequest, unprotected *atomic.Bool) {
		t.Helper()
		if unprotected.Load() {
			t.Fatal("slot daemon was created without volMu.RLock held")
		}
		created := <-createdCh
		if !hasMountRequest(created, vol) {
			t.Fatalf("created without the tool cache mount: %+v", created.HostConfig.Mounts)
		}
		if !p.chowned[vol] {
			t.Fatal("tool cache volume was not prepared (chowned) before its mount")
		}
	}
	makeCreate := func(t *testing.T, p *Pool, createdCh chan<- toolCreateRequest, unprotected *atomic.Bool) func(*toolCreateRequest, http.ResponseWriter, *http.Request) {
		return func(req *toolCreateRequest, w http.ResponseWriter, r *http.Request) {
			if p.volMu.TryLock() {
				p.volMu.Unlock()
				unprotected.Store(true)
			}
			createdCh <- *req
			reply(map[string]string{"Id": "dind"})(w, r)
		}
	}

	t.Run("syncToolVol", func(t *testing.T) {
		p := newTestPool("owner", SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
		p.sops = &fakeSlotOps{}
		for _, v := range slotVolumes(0) {
			p.chowned[v] = true
		}
		var removed atomic.Bool
		createdCh := make(chan toolCreateRequest, 1)
		var unprotected atomic.Bool
		routes := toolMountRoutes(t, []string{vol}, makeCreate(t, p, createdCh, &unprotected))
		routes["GET /networks/pitlane-slot-0"] = reply(map[string]string{"Id": "net"})
		routes["GET /containers/pitlane-slot-0/json"] = func(w http.ResponseWriter, r *http.Request) {
			if removed.Load() {
				replyStatus(http.StatusNotFound)(w, r)
				return
			}
			reply(map[string]any{"Id": "c", "Config": map[string]any{"Labels": map[string]string{
				LabelSpec: slotSpecVersion, LabelToolVol: "pitlane-toolcache-old",
			}}, "State": map[string]any{"Running": true}})(w, r)
		}
		routes["DELETE /containers/pitlane-slot-0"] = func(w http.ResponseWriter, r *http.Request) {
			removed.Store(true)
			replyStatus(http.StatusNoContent)(w, r)
		}
		routes["POST /containers/pitlane-slot-0/start"] = replyStatus(http.StatusNoContent)
		newDockerAPI(t, p, routes)
		if err := (dockerSlotOps{p}).syncToolVol(context.Background(), 0, vol); err != nil {
			t.Fatal(err)
		}
		checkMount(t, p, createdCh, &unprotected)
		if got := p.slotToolVol(0); got != vol {
			t.Fatalf("slot tool volume %q, want %q", got, vol)
		}
	})

	t.Run("wipe", func(t *testing.T) {
		p := newTestPool("owner", SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
		p.sops = &fakeSlotOps{}
		createdCh := make(chan toolCreateRequest, 1)
		var unprotected atomic.Bool
		vols := append(slotDiskVolumes(0, false), vol)
		routes := toolMountRoutes(t, vols, makeCreate(t, p, createdCh, &unprotected))
		routes["GET /networks/pitlane-slot-0"] = reply(map[string]string{"Id": "net"})
		routes["GET /containers/json"] = reply([]map[string]string{})
		routes["DELETE /containers/pitlane-slot-0"] = replyStatus(http.StatusNoContent)
		for _, v := range slotVolumes(0) {
			routes["DELETE /volumes/"+v] = replyStatus(http.StatusNoContent)
		}
		routes["GET /containers/pitlane-slot-0/json"] = replyStatus(http.StatusNotFound)
		routes["POST /containers/pitlane-slot-0/start"] = replyStatus(http.StatusNoContent)
		newDockerAPI(t, p, routes)
		if err := (dockerSlotOps{p}).wipe(context.Background(), 0, vol); err != nil {
			t.Fatal(err)
		}
		checkMount(t, p, createdCh, &unprotected)
		if got := p.slotToolVol(0); got != vol {
			t.Fatalf("slot tool volume %q, want %q", got, vol)
		}
	})

	t.Run("restored slot", func(t *testing.T) {
		p := newTestPool("owner")
		p.sops = &fakeSlotOps{}
		p.restored[0] = persistedSlot{Owner: "acme"}
		p.slots[0] = p.restoredSlotLocked(0)
		for _, v := range slotVolumes(0) {
			p.chowned[v] = true
		}
		if got := p.slotToolVol(0); got != vol {
			t.Fatalf("restored tool volume %q, want %q", got, vol)
		}
		createdCh := make(chan toolCreateRequest, 1)
		var unprotected atomic.Bool
		routes := toolMountRoutes(t, []string{vol}, makeCreate(t, p, createdCh, &unprotected))
		routes["GET /networks/pitlane-slot-0"] = reply(map[string]string{"Id": "net"})
		routes["GET /containers/pitlane-slot-0/json"] = replyStatus(http.StatusNotFound)
		routes["POST /containers/pitlane-slot-0/start"] = replyStatus(http.StatusNoContent)
		newDockerAPI(t, p, routes)
		if err := p.ensureSlot(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		checkMount(t, p, createdCh, &unprotected)
	})

	t.Run("upgrade", func(t *testing.T) {
		p := newTestPool("owner", SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
		p.slots[0].toolVol = vol
		p.sops = &fakeSlotOps{}
		for _, v := range slotVolumes(0) {
			p.chowned[v] = true
		}
		var removed atomic.Bool
		createdCh := make(chan toolCreateRequest, 1)
		var unprotected atomic.Bool
		routes := toolMountRoutes(t, []string{vol}, makeCreate(t, p, createdCh, &unprotected))
		routes["GET /networks/pitlane-slot-0"] = reply(map[string]string{"Id": "net"})
		routes["GET /containers/json"] = reply([]map[string]string{})
		routes["GET /containers/pitlane-slot-0/json"] = func(w http.ResponseWriter, r *http.Request) {
			if removed.Load() {
				replyStatus(http.StatusNotFound)(w, r)
				return
			}
			reply(map[string]any{"Id": "c", "Config": map[string]any{"Labels": map[string]string{
				LabelSpec: "5", LabelToolVol: vol,
			}}, "State": map[string]any{"Running": true}})(w, r)
		}
		routes["DELETE /containers/pitlane-slot-0"] = func(w http.ResponseWriter, r *http.Request) {
			removed.Store(true)
			replyStatus(http.StatusNoContent)(w, r)
		}
		routes["POST /containers/pitlane-slot-0/start"] = replyStatus(http.StatusNoContent)
		newDockerAPI(t, p, routes)
		if err := p.ensureSlot(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		checkMount(t, p, createdCh, &unprotected)
	})
}

func hasMountRequest(req toolCreateRequest, source string) bool {
	for _, m := range req.HostConfig.Mounts {
		if m.Source == source && m.Target == runnerToolDir && m.Type == string(mount.TypeVolume) {
			return true
		}
	}
	return false
}

// A syncToolVol that removed the old daemon and then failed must leave the
// slot in error; Abandon after that Prepare failure must not mark the missing
// daemon ready again.
func TestSyncToolVolFailureAfterRemoveNotReady(t *testing.T) {
	const vol = "pitlane-toolcache-acme"
	p := newTestPool("owner", SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
	p.slots[0].toolVol = "pitlane-toolcache-old"
	for _, v := range slotVolumes(0) {
		p.chowned[v] = true
	}
	var removed atomic.Bool
	routes := toolMountRoutes(t, []string{vol}, func(_ *toolCreateRequest, w http.ResponseWriter, r *http.Request) {
		replyStatus(http.StatusInternalServerError)(w, r)
	})
	routes["GET /networks/pitlane-slot-0"] = reply(map[string]string{"Id": "net"})
	routes["GET /containers/pitlane-slot-0/json"] = func(w http.ResponseWriter, r *http.Request) {
		if removed.Load() {
			replyStatus(http.StatusNotFound)(w, r)
			return
		}
		reply(map[string]any{"Id": "c", "Config": map[string]any{"Labels": map[string]string{
			LabelSpec: slotSpecVersion, LabelToolVol: "pitlane-toolcache-old",
		}}, "State": map[string]any{"Running": true}})(w, r)
	}
	routes["DELETE /containers/pitlane-slot-0"] = func(w http.ResponseWriter, r *http.Request) {
		removed.Store(true)
		replyStatus(http.StatusNoContent)(w, r)
	}
	newDockerAPI(t, p, routes)

	l := Lease{Slot: 0, Owner: "acme", TargetID: 1}
	err := p.Prepare(context.Background(), l)
	if err == nil || !strings.Contains(err.Error(), "prepare tool cache") {
		t.Fatalf("Prepare: %v", err)
	}
	if !removed.Load() {
		t.Fatal("test did not reach the failure after ContainerRemove")
	}
	p.Abandon(context.Background(), l)
	s := p.slots[0]
	if s.Status == statusReady {
		t.Fatalf("Abandon marked the slot ready after its daemon was removed: %+v", s.SlotState)
	}
	if s.Status != statusError || s.dirty {
		t.Fatalf("failure after remove must keep the slot in error (volumes kept), got %+v dirty=%v", s.SlotState, s.dirty)
	}
	if _, ok := p.Acquire(context.Background(), "acme", 1, false); ok {
		t.Fatal("a slot whose daemon is missing must not be acquired")
	}
}
