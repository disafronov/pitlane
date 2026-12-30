package pool

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
)

// cacheCheckContainer is one container created by ensureRunnerCaches.
type cacheCheckMount struct {
	Type   string `json:"Type"`
	Source string `json:"Source"`
	Target string `json:"Target"`
}

type cacheCheckContainer struct {
	Role       string
	User       string
	Image      string
	Entrypoint []string
	Mounts     []cacheCheckMount
}

// cacheCheckRoute is the behavior of one created container in the fake API.
type cacheCheckRoute struct {
	startStatus int // 0 means 204
	waitCode    int
}

// newCacheCheckAPI fakes the Docker calls ensureRunnerCaches makes. Every
// created container is c1, c2, ... in order, with the given start/wait result.
func newCacheCheckAPI(t *testing.T, p *Pool, volumes map[string]int, routes []cacheCheckRoute, createStatus int) (*dockerAPI, *[]cacheCheckContainer) {
	t.Helper()
	var created []cacheCheckContainer
	next := 0
	apiRoutes := map[string]http.HandlerFunc{
		"POST /volumes/create": reply(map[string]string{"Name": "v"}),
		"POST /containers/create": func(w http.ResponseWriter, r *http.Request) {
			if createStatus != 0 {
				replyStatus(createStatus)(w, r)
				return
			}
			var body struct {
				container.Config
				HostConfig struct {
					Mounts []cacheCheckMount `json:"Mounts"`
				} `json:"HostConfig"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create: %v", err)
			}
			next++
			id := fmt.Sprintf("c%d", next)
			var recorded cacheCheckContainer
			recorded.Role = body.Labels[LabelRole]
			recorded.User = body.User
			recorded.Image = body.Image
			recorded.Entrypoint = body.Entrypoint
			recorded.Mounts = body.HostConfig.Mounts
			created = append(created, recorded)
			reply(map[string]string{"Id": id})(w, r)
		},
	}
	for name, code := range volumes {
		if code == http.StatusNotFound {
			apiRoutes["GET /volumes/"+name] = replyStatus(http.StatusNotFound)
		} else {
			apiRoutes["GET /volumes/"+name] = reply(map[string]string{"Name": name})
		}
	}
	// c1 is the probe, c2 the repair, c3 the re-probe in the full path.
	for i, rt := range routes {
		id := fmt.Sprintf("c%d", i+1)
		apiRoutes["POST /containers/"+id+"/start"] = func() http.HandlerFunc {
			code := rt.startStatus
			return func(w http.ResponseWriter, r *http.Request) {
				if code != 0 {
					replyStatus(code)(w, r)
					return
				}
				replyStatus(http.StatusNoContent)(w, r)
			}
		}()
		code := rt.waitCode
		apiRoutes["POST /containers/"+id+"/wait"] = reply(map[string]int{"StatusCode": code})
		apiRoutes["DELETE /containers/"+id] = replyStatus(http.StatusNoContent)
	}
	api := newDockerAPI(t, p, apiRoutes)
	return api, &created
}

func assertCacheCheckMounts(t *testing.T, c cacheCheckContainer, cacheVol, toolVol string) {
	t.Helper()
	want := []struct{ source, target string }{
		{toolVol, runnerToolDir},
		{cacheVol, runnerCacheDir},
	}
	if len(c.Mounts) != len(want) {
		t.Fatalf("mounts %+v, want %+v", c.Mounts, want)
	}
	for i, m := range c.Mounts {
		if m.Type != "volume" || m.Source != want[i].source || m.Target != want[i].target {
			t.Fatalf("mount %d is %+v, want %s -> %s", i, m, want[i].source, want[i].target)
		}
	}
}

// A working cache mount is probed as the runner image/user and left alone.
func TestEnsureRunnerCachesWritable(t *testing.T) {
	p := newTestPool("owner")
	api, created := newCacheCheckAPI(t, p, map[string]int{
		"pitlane-cache-acme": 200, "pitlane-toolcache-acme": 200,
	}, []cacheCheckRoute{{waitCode: 0}}, 0)
	cfg := Config{RunnerImage: "runner-image:test"}
	if err := p.ensureRunnerCaches(t.Context(), cfg, "pitlane-cache-acme", "pitlane-toolcache-acme"); err != nil {
		t.Fatal(err)
	}
	if len(*created) != 1 {
		t.Fatalf("created %d containers, want one probe", len(*created))
	}
	probe := (*created)[0]
	if probe.Role != "init" || probe.User != "runner" || probe.Image != cfg.RunnerImage {
		t.Fatalf("probe %+v", probe)
	}
	if !slices.Equal(probe.Entrypoint, []string{"sh", "-c", runnerCacheCheckScript}) {
		t.Fatalf("probe entrypoint %q", probe.Entrypoint)
	}
	assertCacheCheckMounts(t, probe, "pitlane-cache-acme", "pitlane-toolcache-acme")
	if !slices.Contains(api.called(), "DELETE /containers/c1") {
		t.Fatalf("probe not cleaned up: %v", api.called())
	}
}

// An existing wrongly owned or unwritable cache root is repaired without
// touching its content, then verified again.
func TestEnsureRunnerCachesRepairsWrongOwnership(t *testing.T) {
	p := newTestPool("owner")
	api, created := newCacheCheckAPI(t, p, map[string]int{
		"pitlane-cache-acme": 200, "pitlane-toolcache-acme": 200,
	}, []cacheCheckRoute{{waitCode: 1}, {waitCode: 0}, {waitCode: 0}}, 0)
	cfg := Config{RunnerImage: "runner-image:test"}
	if err := p.ensureRunnerCaches(t.Context(), cfg, "pitlane-cache-acme", "pitlane-toolcache-acme"); err != nil {
		t.Fatal(err)
	}
	if len(*created) != 3 {
		t.Fatalf("created %d containers, want probe, repair and re-probe", len(*created))
	}
	probe, repair, recheck := (*created)[0], (*created)[1], (*created)[2]
	if probe.User != "runner" || repair.User != "root" || recheck.User != "runner" {
		t.Fatalf("users probe=%q repair=%q recheck=%q", probe.User, repair.User, recheck.User)
	}
	if !slices.Equal(repair.Entrypoint, []string{"sh", "-c", runnerCacheRepairScript}) {
		t.Fatalf("repair entrypoint %q", repair.Entrypoint)
	}
	for i, c := range *created {
		assertCacheCheckMounts(t, c, "pitlane-cache-acme", "pitlane-toolcache-acme")
		if !slices.Contains(api.called(), "DELETE /containers/"+fmt.Sprintf("c%d", i+1)) {
			t.Fatalf("container c%d not cleaned up: %v", i+1, api.called())
		}
	}
}

func TestEnsureRunnerCachesRepairFailures(t *testing.T) {
	t.Run("repair fails", func(t *testing.T) {
		p := newTestPool("owner")
		_, created := newCacheCheckAPI(t, p, map[string]int{
			"pitlane-cache-acme": 200, "pitlane-toolcache-acme": 200,
		}, []cacheCheckRoute{{waitCode: 1}, {waitCode: 1}}, 0)
		err := p.ensureRunnerCaches(t.Context(), Config{}, "pitlane-cache-acme", "pitlane-toolcache-acme")
		if err == nil || err.Error() != "repair runner caches: exit code 1" {
			t.Fatalf("err %v", err)
		}
		if len(*created) != 2 {
			t.Fatalf("created %d containers", len(*created))
		}
	})
	t.Run("still unwritable", func(t *testing.T) {
		p := newTestPool("owner")
		_, created := newCacheCheckAPI(t, p, map[string]int{
			"pitlane-cache-acme": 200, "pitlane-toolcache-acme": 200,
		}, []cacheCheckRoute{{waitCode: 1}, {waitCode: 0}, {waitCode: 1}}, 0)
		err := p.ensureRunnerCaches(t.Context(), Config{}, "pitlane-cache-acme", "pitlane-toolcache-acme")
		if err == nil || err.Error() != "runner caches are not writable by the runner user (exit code 1)" {
			t.Fatalf("err %v", err)
		}
		if len(*created) != 3 {
			t.Fatalf("created %d containers", len(*created))
		}
	})
	t.Run("probe infrastructure error does not repair", func(t *testing.T) {
		p := newTestPool("owner")
		_, created := newCacheCheckAPI(t, p, map[string]int{
			"pitlane-cache-acme": 200, "pitlane-toolcache-acme": 200,
		}, []cacheCheckRoute{{startStatus: http.StatusInternalServerError}}, 0)
		err := p.ensureRunnerCaches(t.Context(), Config{}, "pitlane-cache-acme", "pitlane-toolcache-acme")
		if err == nil || !strings.Contains(err.Error(), "verify runner caches:") {
			t.Fatalf("err %v", err)
		}
		if len(*created) != 1 {
			t.Fatalf("created %d containers, want only the failed probe", len(*created))
		}
	})
	t.Run("probe create error", func(t *testing.T) {
		p := newTestPool("owner")
		_, _ = newCacheCheckAPI(t, p, map[string]int{
			"pitlane-cache-acme": 200, "pitlane-toolcache-acme": 200,
		}, nil, http.StatusInternalServerError)
		err := p.ensureRunnerCaches(t.Context(), Config{}, "pitlane-cache-acme", "pitlane-toolcache-acme")
		if err == nil || !strings.Contains(err.Error(), "verify runner caches:") {
			t.Fatalf("err %v", err)
		}
	})
}

// A stale ownership memo that skipped ensureVolume for a removed volume must
// not let Docker auto-create an unlabeled volume: the cache volume is created
// before the probe and repaired.
func TestEnsureRunnerCachesRecreatesMissingVolumes(t *testing.T) {
	p := newTestPool("owner")
	api, created := newCacheCheckAPI(t, p, map[string]int{
		"pitlane-cache-acme": http.StatusNotFound, "pitlane-toolcache-acme": http.StatusNotFound,
	}, []cacheCheckRoute{{waitCode: 1}, {waitCode: 0}, {waitCode: 0}}, 0)
	cfg := Config{RunnerImage: "runner-image:test"}
	if err := p.ensureRunnerCaches(t.Context(), cfg, "pitlane-cache-acme", "pitlane-toolcache-acme"); err != nil {
		t.Fatal(err)
	}
	calls := api.called()
	if !slices.Contains(calls, "POST /volumes/create") {
		t.Fatalf("missing volume not recreated: %v", calls)
	}
	if len(*created) != 3 {
		t.Fatalf("created %d containers, want probe, repair and re-probe", len(*created))
	}
}

// A runner is not created when its cache mounts cannot be repaired.
func TestStartRunnerStopsOnUnwritableCaches(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: statusBusy})
	p.chowned["pitlane-cache-acme"], p.chowned["pitlane-toolcache-acme"] = true, true
	_, created := newCacheCheckAPI(t, p, map[string]int{
		"pitlane-cache-acme": 200, "pitlane-toolcache-acme": 200,
	}, []cacheCheckRoute{{waitCode: 1}, {waitCode: 1}}, 0)
	spec := RunnerSpec{Name: "pitlane-a", JITConfig: "jit", TargetID: 1, Owner: "acme", Lease: Lease{Slot: 0, Owner: "acme", TargetID: 1}}
	if _, err := p.StartRunner(t.Context(), spec); err == nil {
		t.Fatal("StartRunner must fail when cache mounts stay unwritable")
	}
	if len(*created) != 2 {
		t.Fatalf("created %d containers, want probe and repair only", len(*created))
	}
	for _, c := range *created {
		if c.Role != "init" {
			t.Fatalf("runner container created despite unwritable caches: %+v", c)
		}
	}
}
