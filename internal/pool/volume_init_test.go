package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// volumeInitRoutes answers one ensureVolume init container lifecycle for the
// test volume "v".
func volumeInitRoutes(wait http.HandlerFunc) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /volumes/v":              reply(map[string]string{"Name": "v"}),
		"POST /containers/create":     reply(map[string]string{"Id": "init"}),
		"POST /containers/init/start": replyStatus(http.StatusNoContent),
		"POST /containers/init/wait":  wait,
		"DELETE /containers/init":     replyStatus(http.StatusNoContent),
	}
}

// ensureVolume only marks a volume prepared after a successful chown, a clean
// wait response and cleanup of its init container.
func TestEnsureVolumeWaitResult(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wait     http.HandlerFunc
		wantErr  string
		prepared bool
	}{
		{"success", reply(map[string]any{"StatusCode": 0}), "", true},
		{"chown failure", reply(map[string]any{"StatusCode": 7}), "chown failed (exit code 7)", false},
		{"wait request error", replyStatus(http.StatusInternalServerError), "fake error", false},
		{"wait response error", reply(map[string]any{"StatusCode": 0, "Error": map[string]string{"Message": "daemon error"}}), "daemon error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool("owner")
			var created struct {
				HostConfig struct {
					AutoRemove bool `json:"AutoRemove"`
				} `json:"HostConfig"`
			}
			routes := volumeInitRoutes(tc.wait)
			routes["POST /containers/create"] = func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
					t.Errorf("decode create: %v", err)
				}
				reply(map[string]string{"Id": "init"})(w, r)
			}
			api := newDockerAPI(t, p, routes)
			err := p.ensureVolume(context.Background(), "v")
			if tc.prepared {
				if err != nil || !prepared(p, "v") {
					t.Fatalf("err %v chowned %v, want prepared", err, p.chowned["v"])
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "prepare volume v") {
					t.Fatalf("err %v, want prepare volume v and %q", err, tc.wantErr)
				}
				if prepared(p, "v") {
					t.Fatal("failed initialization must not be memoized as prepared")
				}
			}
			if created.HostConfig.AutoRemove {
				t.Fatal("the init container must not AutoRemove before its wait result is read")
			}
			if !slices.Contains(api.called(), "DELETE /containers/init") {
				t.Fatalf("init container not cleaned up: %v", api.called())
			}
		})
	}
}

func TestEnsureVolumeCleansUpStartFailure(t *testing.T) {
	p := newTestPool("owner")
	routes := volumeInitRoutes(reply(map[string]any{"StatusCode": 0}))
	routes["POST /containers/init/start"] = replyStatus(http.StatusInternalServerError)
	api := newDockerAPI(t, p, routes)
	err := p.ensureVolume(context.Background(), "v")
	if err == nil || !strings.Contains(err.Error(), "prepare volume v") {
		t.Fatalf("err %v", err)
	}
	if prepared(p, "v") {
		t.Fatal("a volume whose init container did not start must not be marked prepared")
	}
	if !slices.Contains(api.called(), "DELETE /containers/init") {
		t.Fatalf("init container not cleaned up after a failed start: %v", api.called())
	}
}

func TestEnsureVolumeRetriesAfterFailure(t *testing.T) {
	p := newTestPool("owner")
	var mu sync.Mutex
	waits := 0
	wait := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		waits++
		n := waits
		mu.Unlock()
		if n == 1 {
			reply(map[string]any{"StatusCode": 1})(w, r)
			return
		}
		reply(map[string]any{"StatusCode": 0})(w, r)
	}
	api := newDockerAPI(t, p, volumeInitRoutes(wait))

	if err := p.ensureVolume(context.Background(), "v"); err == nil || !strings.Contains(err.Error(), "exit code 1") {
		t.Fatalf("first ensureVolume: %v", err)
	}
	if prepared(p, "v") {
		t.Fatal("a failed volume must stay unprepared")
	}
	if err := p.ensureVolume(context.Background(), "v"); err != nil {
		t.Fatalf("retry ensureVolume: %v", err)
	}
	if !prepared(p, "v") {
		t.Fatal("a retried volume must be marked prepared after success")
	}
	calls := strings.Join(api.called(), ",")
	if strings.Count(calls, "POST /containers/create") != 2 || strings.Count(calls, "DELETE /containers/init") != 2 {
		t.Fatalf("a retry must run a fresh init and clean it up: %s", calls)
	}
	p.mu.Lock()
	inFlight := len(p.volInit)
	p.mu.Unlock()
	if inFlight != 0 {
		t.Fatalf("left %d in-flight volume initializations", inFlight)
	}
}

// Concurrent callers for one volume share a single init container.
func TestEnsureVolumeConcurrentSameVolume(t *testing.T) {
	p := newTestPool("owner")
	var mu sync.Mutex
	counts := map[string]int{}
	count := func(key string) {
		mu.Lock()
		counts[key]++
		mu.Unlock()
	}
	created := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	routes := map[string]http.HandlerFunc{
		"GET /volumes/v": func(w http.ResponseWriter, r *http.Request) {
			count("inspect")
			reply(map[string]string{"Name": "v"})(w, r)
		},
		"POST /containers/create": func(w http.ResponseWriter, r *http.Request) {
			count("create")
			once.Do(func() { close(created) })
			<-release
			reply(map[string]string{"Id": "init"})(w, r)
		},
		"POST /containers/init/start": func(w http.ResponseWriter, r *http.Request) {
			count("start")
			replyStatus(http.StatusNoContent)(w, r)
		},
		"POST /containers/init/wait": func(w http.ResponseWriter, r *http.Request) {
			count("wait")
			reply(map[string]any{"StatusCode": 0})(w, r)
		},
		"DELETE /containers/init": func(w http.ResponseWriter, r *http.Request) {
			count("delete")
			replyStatus(http.StatusNoContent)(w, r)
		},
	}
	newDockerAPI(t, p, routes)

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- p.ensureVolume(context.Background(), "v")
		}()
	}
	close(start)
	<-created
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ensureVolume: %v", err)
		}
	}
	if !prepared(p, "v") {
		t.Fatal("volume must be marked prepared")
	}
	mu.Lock()
	got := map[string]int{}
	for k, v := range counts {
		got[k] = v
	}
	mu.Unlock()
	if got["create"] != 1 || got["start"] != 1 || got["wait"] != 1 || got["delete"] != 1 {
		t.Fatalf("same-volume callers must share one init: %v", got)
	}
}

// Initialization is serialized per volume, not across volumes.
func TestEnsureVolumeDifferentVolumesRunInParallel(t *testing.T) {
	p := newTestPool("owner")
	aCreated := make(chan struct{})
	aRelease := make(chan struct{})
	var aOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(aRelease) }) }
	defer release()

	routes := map[string]http.HandlerFunc{
		"GET /volumes/a": reply(map[string]string{"Name": "a"}),
		"GET /volumes/b": reply(map[string]string{"Name": "b"}),
		"POST /containers/create": func(w http.ResponseWriter, r *http.Request) {
			var created struct {
				HostConfig struct {
					Mounts []struct {
						Source string `json:"Source"`
					} `json:"Mounts"`
				} `json:"HostConfig"`
			}
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Errorf("decode create: %v", err)
				return
			}
			if len(created.HostConfig.Mounts) != 1 {
				t.Errorf("create mounts %+v", created.HostConfig.Mounts)
				return
			}
			source := created.HostConfig.Mounts[0].Source
			if source == "a" {
				aOnce.Do(func() { close(aCreated) })
				<-aRelease
				reply(map[string]string{"Id": "init-a"})(w, r)
				return
			}
			reply(map[string]string{"Id": "init-b"})(w, r)
		},
	}
	for _, id := range []string{"init-a", "init-b"} {
		routes["POST /containers/"+id+"/start"] = replyStatus(http.StatusNoContent)
		routes["POST /containers/"+id+"/wait"] = reply(map[string]any{"StatusCode": 0})
		routes["DELETE /containers/"+id] = replyStatus(http.StatusNoContent)
	}
	newDockerAPI(t, p, routes)

	aDone := make(chan error, 1)
	go func() { aDone <- p.ensureVolume(context.Background(), "a") }()
	<-aCreated

	bDone := make(chan error, 1)
	go func() { bDone <- p.ensureVolume(context.Background(), "b") }()
	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("volume b: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("volume b waited for volume a: initialization must be per volume")
	}
	release()
	if err := <-aDone; err != nil {
		t.Fatalf("volume a: %v", err)
	}
	if !prepared(p, "a") || !prepared(p, "b") {
		t.Fatalf("volumes not prepared: a=%v b=%v", p.chowned["a"], p.chowned["b"])
	}
}

// A volume recreated under the same name, even in the same Docker CreatedAt
// second, gets a new identity token and must be prepared again instead of
// trusting the prepared memo by name.
func TestEnsureVolumeRecreatedIsPreparedAgain(t *testing.T) {
	p := newTestPool("owner")
	var mu sync.Mutex
	token := "token-1"
	var inits int
	api := newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /volumes/v": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			t := token
			mu.Unlock()
			reply(map[string]any{"Name": "v", "CreatedAt": "same-second", "Labels": map[string]string{LabelVolume: t}})(w, r)
		},
		"POST /containers/create": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			inits++
			mu.Unlock()
			reply(map[string]string{"Id": "init"})(w, r)
		},
		"POST /containers/init/start": replyStatus(http.StatusNoContent),
		"POST /containers/init/wait":  reply(map[string]any{"StatusCode": 0}),
		"DELETE /containers/init":     replyStatus(http.StatusNoContent),
	})
	if err := p.ensureVolume(context.Background(), "v"); err != nil || !prepared(p, "v") {
		t.Fatalf("first ensureVolume: %v", err)
	}
	if err := p.ensureVolume(context.Background(), "v"); err != nil {
		t.Fatalf("second ensureVolume: %v", err)
	}
	mu.Lock()
	if inits != 1 {
		t.Fatalf("an unchanged volume ran init %d times, want once: %v", inits, api.called())
	}
	token = "token-2"
	mu.Unlock()
	if err := p.ensureVolume(context.Background(), "v"); err != nil || !prepared(p, "v") {
		t.Fatalf("recreated volume: %v", err)
	}
	mu.Lock()
	got := inits
	mu.Unlock()
	if got != 2 {
		t.Fatalf("a recreated volume ran init %d times, want twice: %v", got, api.called())
	}
}

// A stale prepared memo for a volume removed outside Pitlane creates the
// labeled volume again instead of letting Docker auto-create it root-owned.
func TestEnsureVolumeMissingWithStaleMemo(t *testing.T) {
	p := newTestPool("owner")
	p.chowned["v"] = "old-created"
	var volumeCreates, inits int
	api := newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /volumes/v": replyStatus(http.StatusNotFound),
		"POST /volumes/create": func(w http.ResponseWriter, r *http.Request) {
			volumeCreates++
			reply(map[string]any{"Name": "v", "CreatedAt": "new-created"})(w, r)
		},
		"POST /containers/create": func(w http.ResponseWriter, r *http.Request) {
			inits++
			reply(map[string]string{"Id": "init"})(w, r)
		},
		"POST /containers/init/start": replyStatus(http.StatusNoContent),
		"POST /containers/init/wait":  reply(map[string]any{"StatusCode": 0}),
		"DELETE /containers/init":     replyStatus(http.StatusNoContent),
	})
	if err := p.ensureVolume(context.Background(), "v"); err != nil || !prepared(p, "v") {
		t.Fatalf("ensureVolume: %v", err)
	}
	if volumeCreates != 1 || inits != 1 {
		t.Fatalf("volume creates %d init containers %d, want 1 each: %v", volumeCreates, inits, api.called())
	}
}

// A volume replaced externally while its init container is running cannot be
// locked out atomically; the init result belongs to the old incarnation and
// the next ensureVolume sees the new identity and prepares it again.
func TestEnsureVolumeReplacedDuringInit(t *testing.T) {
	p := newTestPool("owner")
	var mu sync.Mutex
	token := "v1"
	inits := 0
	api := newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /volumes/v": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			t := token
			mu.Unlock()
			reply(map[string]any{"Name": "v", "Labels": map[string]string{LabelVolume: t}})(w, r)
		},
		"POST /containers/create": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			inits++
			mu.Unlock()
			reply(map[string]string{"Id": "init"})(w, r)
		},
		"POST /containers/init/start": replyStatus(http.StatusNoContent),
		"POST /containers/init/wait": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n := inits
			if n == 1 {
				token = "v2"
			}
			mu.Unlock()
			reply(map[string]any{"StatusCode": 0})(w, r)
		},
		"DELETE /containers/init": replyStatus(http.StatusNoContent),
	})
	if err := p.ensureVolume(context.Background(), "v"); err != nil || !prepared(p, "v") {
		t.Fatalf("first ensureVolume: %v", err)
	}
	p.mu.Lock()
	stored := p.chowned["v"]
	p.mu.Unlock()
	if stored != "v1" {
		t.Fatalf("prepared identity %q, want v1", stored)
	}
	if err := p.ensureVolume(context.Background(), "v"); err != nil {
		t.Fatalf("second ensureVolume: %v", err)
	}
	p.mu.Lock()
	stored = p.chowned["v"]
	p.mu.Unlock()
	if stored != "v2" {
		t.Fatalf("recreated identity not prepared: %q (%v)", stored, api.called())
	}
	mu.Lock()
	got := inits
	mu.Unlock()
	if got != 2 {
		t.Fatalf("init containers %d, want 2: %v", got, api.called())
	}
}
