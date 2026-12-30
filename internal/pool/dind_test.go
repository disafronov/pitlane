package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestDindSpec(t *testing.T) {
	cfg := Config{DindImage: "dind:test", MemoryMB: 512, Mirror: true}
	cc, hc, nc := dindSpec(cfg, 3)
	want := []string{"--host=tcp://127.0.0.1:2375", "--host=unix:///var/run/docker.sock", "--tls=false", "--max-concurrent-downloads=8", "--registry-mirror=http://pitlane-mirror:5000"}
	if !slices.Equal(cc.Cmd, want) || !slices.Equal(cc.Entrypoint, []string{"dind", "dockerd"}) {
		t.Fatalf("command line: %v %v", cc.Entrypoint, cc.Cmd)
	}
	if cc.Labels[LabelSpec] != slotSpecVersion || cc.Labels[LabelSlot] != "3" || cc.Hostname != "pitlane-slot-3" {
		t.Fatalf("labels/hostname: %v %s", cc.Labels, cc.Hostname)
	}
	if !hc.Privileged || hc.Memory != 512<<20 || hc.Tmpfs["/run"] == "" || len(hc.Mounts) != 3 || !hc.Mounts[2].ReadOnly {
		t.Fatalf("host config: %+v", hc)
	}
	if nc.EndpointsConfig["pitlane-slot-3"] == nil {
		t.Fatalf("network: %+v", nc.EndpointsConfig)
	}
	cc, hc, _ = dindSpec(Config{DindImage: "dind:test"}, 0)
	if len(cc.Cmd) != 4 || hc.Memory != 0 {
		t.Fatalf("no mirror, no limit: %v %d", cc.Cmd, hc.Memory)
	}
}

// ensureSlot through a fake Docker API and fake exec: a missing slot is
// created, started, waited for and its work directory chowned.
func TestEnsureSlotCreatesMissingSlot(t *testing.T) {
	p := newTestPool("owner", SlotState{Index: 0, Status: statusStarting})
	ops := &fakeSlotOps{}
	p.sops = ops
	for _, v := range slotVolumes(0) {
		markPrepared(p, v) // volumes already prepared
	}
	var created struct{ Cmd []string }
	routes := map[string]http.HandlerFunc{
		"GET /networks/pitlane-slot-0":        reply(map[string]string{"Id": "n0"}),
		"GET /containers/pitlane-slot-0/json": replyStatus(http.StatusNotFound),
		"POST /containers/create": func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Error(err)
			}
			reply(map[string]string{"Id": "c0"})(w, r)
		},
		"POST /containers/pitlane-slot-0/start": replyStatus(http.StatusNoContent),
	}
	for _, v := range slotDiskVolumes(0, false) {
		routes["GET /volumes/"+v] = reply(map[string]string{"Name": v})
	}
	api := newDockerAPI(t, p, routes)
	if err := p.ensureSlot(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if got := api.called(); !slices.Contains(got, "POST /containers/create") || got[len(got)-1] != "POST /containers/pitlane-slot-0/start" {
		t.Fatalf("docker calls: %v", got)
	}
	if !slices.Contains(created.Cmd, "--max-concurrent-downloads=8") {
		t.Fatalf("dind command line: %v", created.Cmd)
	}
	if !slices.Equal(ops.scripts, []string{"docker info >/dev/null 2>&1", "chown 1001:1001 /home/runner/_work"}) {
		t.Fatalf("scripts: %q", ops.scripts)
	}
}

// startDind reports a failing work-directory chown instead of discarding its
// exit status.
func TestStartDindChecksWorkdirChown(t *testing.T) {
	const chownScript = "chown " + runnerUID + " " + workDir
	for _, tc := range []struct {
		name    string
		ops     *fakeSlotOps
		wantErr string
	}{
		{"success", &fakeSlotOps{}, ""},
		{"nonzero exit", &fakeSlotOps{codes: map[string]int{chownScript: 1}, outputs: map[string]string{chownScript: "operation not permitted"}}, "exit code 1: operation not permitted"},
		{"exec error", &fakeSlotOps{errs: map[string]error{chownScript: errors.New("exec failed")}}, "exec failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool("owner", SlotState{Index: 0, Status: statusStarting})
			p.sops = tc.ops
			newDockerAPI(t, p, map[string]http.HandlerFunc{
				"POST /containers/" + slotName(0) + "/start": replyStatus(http.StatusNoContent),
			})
			err := p.startDind(context.Background(), Config{}, 0)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("startDind: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("startDind: err %v, want %q", err, tc.wantErr)
			}
			if !slices.Contains(tc.ops.scripts, chownScript) {
				t.Fatalf("chown not attempted: %v", tc.ops.scripts)
			}
		})
	}
}
