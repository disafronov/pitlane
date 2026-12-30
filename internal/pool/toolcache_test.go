package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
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
