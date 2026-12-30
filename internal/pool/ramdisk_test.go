package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

func TestDindSpecRAMDisk(t *testing.T) {
	cfg := Config{DindImage: "docker:dind", RAMDiskGB: 3, MemoryMB: 1024}
	cc, hc, _ := dindSpec(cfg, 2)
	if cc.Labels[LabelRAMDisk] != "3" || cc.Labels[LabelSpec] != slotSpecVersion {
		t.Fatalf("labels %v", cc.Labels)
	}
	if !slices.Equal(cc.Entrypoint[:3], []string{"sh", "-c", ramDindScript}) ||
		!slices.Contains(cc.Entrypoint, "--data-root="+ramDir+"/docker") || !slices.Contains(cc.Cmd, "--tls=false") {
		t.Fatalf("entrypoint %q cmd %q", cc.Entrypoint, cc.Cmd)
	}
	var targets []string
	for _, m := range hc.Mounts {
		targets = append(targets, m.Source+"->"+m.Target)
	}
	if !slices.Equal(targets, []string{"pitlane-slot-2-ram->" + ramDir, "pitlane-slot-2-externals->" + externalsDir}) {
		t.Fatalf("a RAM disk slot must not mount its disk volumes: %v", targets)
	}
	if hc.Memory != (1024<<20)+(3<<30) {
		t.Fatalf("memory limit %d: the RAM disk pages are charged to the slot", hc.Memory)
	}
	// Off: the definition of earlier versions, without the RAM disk label.
	cc, hc, _ = dindSpec(Config{DindImage: "docker:dind"}, 2)
	if _, ok := cc.Labels[LabelRAMDisk]; ok || cc.Entrypoint[0] != "dind" || hc.Mounts[0].Source != slotDocker(2) || hc.Memory != 0 {
		t.Fatalf("disk slot: labels %v entrypoint %q mounts %v memory %d", cc.Labels, cc.Entrypoint, hc.Mounts, hc.Memory)
	}
}

// The start script really prepares the RAM disk and hands over to dockerd's
// "dind" wrapper with dockerd's arguments, exactly once.
func TestRAMDindScript(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	for name, body := range map[string]string{
		"mkdir": `echo "mkdir $*" >>` + log,
		"chown": `echo "chown $*" >>` + log,
		"mount": `echo "mount $*" >>` + log,
		"dind":  `echo "dind $*" >>` + log,
	} {
		write(t, filepath.Join(dir, name), "#!/bin/sh\n"+body+"\n")
		if err := os.Chmod(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", ramDindScript, "sh", "dockerd", "--data-root=/pitlane-ram/docker", "--tls=false")
	cmd.Env = []string{"PATH=" + dir}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b, _ := os.ReadFile(log)
	want := "mkdir -p /pitlane-ram/docker /pitlane-ram/work /home/runner/_work\nchown 1001:1001 /pitlane-ram/work\n" +
		"mount --bind /pitlane-ram/work /home/runner/_work\ndind dockerd --data-root=/pitlane-ram/docker --tls=false\n"
	if string(b) != want {
		t.Fatalf("script ran:\n%s\nwant:\n%s", b, want)
	}
	// A failed bind mount must stop the slot: dockerd would otherwise run
	// with the workspace in the container's own filesystem.
	write(t, filepath.Join(dir, "mount"), "#!/bin/sh\nexit 1\n")
	_ = os.Remove(log)
	if err := cmd2(dir).Run(); err == nil {
		t.Fatal("a failed bind mount must fail the start")
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "dind") {
		t.Fatalf("dockerd started after a failed mount: %s", b)
	}
}

func cmd2(dir string) *exec.Cmd {
	cmd := exec.Command("sh", "-c", ramDindScript, "sh", "dockerd")
	cmd.Env = []string{"PATH=" + dir}
	return cmd
}

func TestRunnerContainerRAMDisk(t *testing.T) {
	cfg := Config{RunnerImage: "runner", MemoryMB: 2048}
	spec := RunnerSpec{Name: "r", TargetID: 1, Owner: "acme", Lease: Lease{Slot: 1}}
	_, hc := runnerContainer(cfg, spec, nil, "cache", "tools", 4)
	work := hc.Mounts[0]
	if work.Source != slotRAM(1) || work.Target != workDir || work.VolumeOptions == nil || work.VolumeOptions.Subpath != "work" {
		t.Fatalf("workspace mount %+v: runners must only see the RAM disk's work directory", work)
	}
	if !slices.ContainsFunc(hc.Mounts, func(m mount.Mount) bool {
		return m.Source == slotPnpm(1) && m.Target == workDir+"/"+pnpmStoreDir
	}) {
		t.Fatalf("the pnpm store must stay on disk: %v", hc.Mounts)
	}
	if hc.Memory != (2048<<20)+(4<<30) {
		t.Fatalf("memory %d", hc.Memory)
	}
	_, hc = runnerContainer(cfg, spec, nil, "cache", "tools", 0)
	if hc.Mounts[0].Source != slotWork(1) || hc.Mounts[0].VolumeOptions != nil || len(hc.Mounts) != 4 || hc.Memory != 2048<<20 {
		t.Fatalf("disk slot runner: %v memory %d", hc.Mounts, hc.Memory)
	}
}

func TestRAMKeepBuildGB(t *testing.T) {
	for _, c := range []struct{ keep, ram, want int }{
		{20, 0, 20}, // off: unchanged
		{20, 1, 1}, {20, 3, 1}, {20, 4, 1}, {20, 8, 2}, {20, 200, 20}, {1, 40, 1},
	} {
		if got := ramKeepBuildGB(c.keep, c.ram); got != c.want {
			t.Errorf("ramKeepBuildGB(%d, %d) = %d, want %d", c.keep, c.ram, got, c.want)
		}
	}
}

func TestSlotMemoryBytes(t *testing.T) {
	if got := (Config{}).slotMemoryBytes(4); got != 0 {
		t.Fatalf("no limit must stay unlimited, got %d", got)
	}
	if got := (Config{MemoryMB: 100}).slotMemoryBytes(0); got != 100<<20 {
		t.Fatalf("got %d", got)
	}
	if got := (Config{RAMDiskGB: 3, Slots: 4}).RAMDiskBytes(); got != 12<<30 {
		t.Fatalf("RAMDiskBytes %d", got)
	}
}

// runReleaseRAM runs releaseRAMScript(inner) with a RAM disk use% of use;
// it returns the output, the docker calls and the exit error.
func runReleaseRAM(t *testing.T, use, inner string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	write(t, filepath.Join(dir, "docker"), "#!/bin/sh\necho \"$*\" >>"+log+"\n")
	write(t, filepath.Join(dir, "df"), "#!/bin/sh\nprintf 'Filesystem 1024-blocks Used Available Capacity Mounted on\\ntmpfs 100 50 50 "+use+"%% /pitlane-ram\\n'\n")
	for _, f := range []string{"docker", "df"} {
		if err := os.Chmod(filepath.Join(dir, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", releaseRAMScript(inner))
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	out, err := cmd.Output()
	b, _ := os.ReadFile(log)
	return string(out), string(b), err
}

// releaseRAMScript with stub docker and df commands: the exit code of the
// cleanup is kept, the hard prune only runs after a successful cleanup that
// left the RAM disk at least half full.
func TestReleaseRAMScript(t *testing.T) {
	t.Run("half full: hard prune", func(t *testing.T) {
		out, calls, err := runReleaseRAM(t, "50", "true")
		if err != nil || !strings.Contains(calls, "image prune -af") || !strings.Contains(calls, "builder prune -af") {
			t.Fatalf("err %v calls %q", err, calls)
		}
		if parseRAMUse(out, "ram_before") != 50 || parseRAMUse(out, "ram_after") != 50 {
			t.Fatalf("output %q", out)
		}
	})
	t.Run("just below: no prune", func(t *testing.T) {
		if _, calls, err := runReleaseRAM(t, "49", "true"); err != nil || calls != "" {
			t.Fatalf("err %v calls %q", err, calls)
		}
	})
	t.Run("failed cleanup keeps failing, no prune", func(t *testing.T) {
		out, calls, err := runReleaseRAM(t, "99", "false")
		if err == nil || calls != "" || parseRAMUse(out, "ram_after") != -1 {
			t.Fatalf("err %v calls %q out %q: a failed cleanup must stay failed", err, calls, out)
		}
		if parseRAMUse(out, "ram_before") != 99 {
			t.Fatalf("out %q", out)
		}
	})
}

func TestParseRAMUse(t *testing.T) {
	for _, c := range []struct {
		out  string
		want int
	}{
		{"", -1}, {"ram_before=", -1}, {"ram_before=x", -1}, {"ram_before=0", 0}, {"noise\n ram_before=97 \nram_after=3", 97},
	} {
		if got := parseRAMUse(c.out, "ram_before"); got != c.want {
			t.Errorf("parseRAMUse(%q) = %d, want %d", c.out, got, c.want)
		}
	}
}

// A job that filled the RAM disk is reported; a RAM disk the cleanup could
// not free is rebuilt (dirty) instead of handed out full.
func TestCleanSlotRAMDisk(t *testing.T) {
	for _, c := range []struct {
		name      string
		out       string
		wantDirty bool
	}{
		{"filled by the job, freed by the cleanup", "ram_before=100\nram_after=10\n", false},
		{"still full after the cleanup", "ram_before=100\nram_after=95\n", true},
		{"just below full", "ram_before=94\nram_after=94\n", false},
		{"no output", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, ops := slotPool(1, SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
			p.slots[0].ramGB = 8
			script := releaseRAMScript(releaseScript(2))
			ops.outputs = map[string]string{script: c.out}
			if err := p.cleanSlot(context.Background(), 0); err != nil {
				t.Fatal(err)
			}
			if len(ops.scripts) != 1 || ops.scripts[0] != script {
				t.Fatalf("scripts %q: the build cache kept must be clamped to the RAM disk", ops.scripts)
			}
			if p.slots[0].dirty != c.wantDirty {
				t.Fatalf("dirty %v", p.slots[0].dirty)
			}
		})
	}
	t.Run("disk slot: unchanged script", func(t *testing.T) {
		p, ops := slotPool(1, SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
		if err := p.cleanSlot(context.Background(), 0); err != nil || ops.scripts[0] != releaseScript(p.cfg.KeepBuildGB) {
			t.Fatalf("err %v scripts %q", err, ops.scripts)
		}
	})
}

// overlayOps answers the storage driver read with driver.
func overlayOps(ops *fakeSlotOps, driver string) {
	ops.outputs = map[string]string{storageDriverScript: driver}
}

// Turning the RAM disk on wipes idle slots now and busy ones after their
// job; a slot whose job ends after the setting was turned back needs none.
func TestApplyRAMDisk(t *testing.T) {
	p, ops := slotPool(4,
		SlotState{Index: 0, Status: statusReady, Owner: "acme"},
		SlotState{Index: 1, Status: statusBusy, Owner: "acme"},
		SlotState{Index: 2, Status: statusStarting},
		SlotState{Index: 3, Status: statusError},
	)
	overlayOps(ops, "overlay2")
	var mu sync.Mutex
	var wiped []int
	ops.onWipe = func(i int) { // what ensureSlot records for the new container
		mu.Lock()
		wiped = append(wiped, i)
		mu.Unlock()
		p.setSlotRAM(i, p.Config().RAMDiskGB)
	}
	p.cfg.RAMDiskGB = 2
	p.applyRAMDisk(context.Background())
	waitFor(t, func() bool { return slotStatus(p, 0) == statusReady && p.slotRAMGB(0) == 2 })
	mu.Lock()
	if !slices.Equal(wiped, []int{0}) {
		t.Fatalf("wiped %v: only the idle slot is wiped now", wiped)
	}
	mu.Unlock()
	if ops.wipes != 1 {
		t.Fatalf("wipes %d: busy, starting and error slots are not wiped now", ops.wipes)
	}
	// The busy slot's job ends: it is wiped before its next job.
	p.settle(context.Background(), 1, nil)
	if p.slotRAMGB(1) != 2 || p.slots[1].Status != statusReady || ops.wipes != 2 {
		t.Fatalf("slot 1 after its job: ram %d %+v", p.slotRAMGB(1), p.slots[1].SlotState)
	}

	// Toggled on then back off while a job runs: nothing to do at its end.
	q, qops := slotPool(1, SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
	q.cfg.RAMDiskGB = 2
	q.applyRAMDisk(context.Background())
	q.cfg.RAMDiskGB = 0
	q.settle(context.Background(), 0, nil)
	if qops.wipes != 0 || q.slots[0].Status != statusReady {
		t.Fatalf("wipes %d status %s", qops.wipes, q.slots[0].Status)
	}
}

// A failed storage change never hands the slot out: it is rebuilt.
func TestApplyRAMDiskWipeFails(t *testing.T) {
	p, ops := slotPool(1, SlotState{Index: 0, Status: statusReady, Owner: "acme"})
	ops.wipeErr = errors.New("volume in use")
	p.cfg.RAMDiskGB = 2
	p.applyRAMDisk(context.Background())
	waitFor(t, func() bool { return slotStatus(p, 0) == statusError })
	if !p.slots[0].dirty {
		t.Fatal("a slot whose wipe failed must be rebuilt before reuse")
	}
}

// A RAM disk slot whose daemon fell back to a slow driver is not used.
func TestSlotStartedRAMDiskDriver(t *testing.T) {
	for _, c := range []struct {
		driver string
		ram    int
		ok     bool
	}{{"overlay2", 2, true}, {"", 2, true}, {"vfs", 2, false}, {"fuse-overlayfs", 2, false}, {"vfs", 0, true}} {
		p, ops := slotPool(1, SlotState{Index: 0, Status: statusStarting})
		overlayOps(ops, c.driver)
		p.slots[0].ramGB = c.ram
		if got := p.slotStarted(context.Background(), 0); got != c.ok {
			t.Errorf("driver %q ram %d: ok %v", c.driver, c.ram, got)
		}
		if !c.ok && (p.slots[0].Status != statusError || !strings.Contains(p.slots[0].Error, c.driver)) {
			t.Errorf("driver %q: status %s %q", c.driver, p.slots[0].Status, p.slots[0].Error)
		}
	}
}

func TestBudgetSubtractsRAMDisks(t *testing.T) {
	p := newTestPool("owner")
	p.memTotal = func() int64 { return 24 << 30 }
	p.cfg.MemoryReserveMB = 2048
	if got := p.MemoryBudget(); got != 22<<30 {
		t.Fatalf("off: %d", got)
	}
	p.cfg.Slots, p.cfg.RAMDiskGB = 5, 2
	if got := p.MemoryBudget(); got != 12<<30 {
		t.Fatalf("5 slots x 2 GB: budget %d, want 12 GB", got)
	}
	p.cfg.RAMDiskGB = 10
	if got := p.MemoryBudget(); got != 1 {
		t.Fatalf("over-committed: budget %d, want the 1-byte floor (0 means unknown)", got)
	}
}

// runningDiskSlot answers the inspection of a running slot on disk.
var runningDiskSlot = reply(map[string]any{"Id": "c", "Config": map[string]any{"Labels": map[string]string{LabelSpec: slotSpecVersion}}, "State": map[string]any{"Running": true}})

// A slot on the wrong storage with a runner in it is only marked: its
// runners keep the daemon's storage, and its release wipes it.
func TestEnsureSlotStorageChangeBusy(t *testing.T) {
	p, _ := slotPool(1, SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
	p.cfg.RAMDiskGB = 2
	routes := map[string]http.HandlerFunc{
		"GET /networks/pitlane-slot-0":        reply(map[string]string{"Id": "n"}),
		"GET /containers/pitlane-slot-0/json": runningDiskSlot,
		"GET /containers/json":                reply([]map[string]string{{"Id": "r"}}),
	}
	for _, v := range slotDiskVolumes(0, true) {
		routes["GET /volumes/"+v] = reply(map[string]string{"Name": v})
	}
	api := newDockerAPI(t, p, routes)
	if err := p.ensureSlot(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if p.slots[0].upgrade || p.slotRAMGB(0) != 0 || slices.Contains(api.called(), "DELETE /containers/pitlane-slot-0") {
		t.Fatalf("upgrade %v ram %d calls %v", p.slots[0].upgrade, p.slotRAMGB(0), api.called())
	}
}

// storageChangeAPI is a fake Docker API for an idle slot on disk that is
// wiped and created again with a RAM disk. It records the RAM disk volume
// and the slot container it is asked to create.
type storageChangeAPI struct {
	mu      sync.Mutex
	gone    bool // the slot container was removed
	volume  map[string]any
	created struct {
		Labels     map[string]string
		HostConfig struct{ Mounts []mount.Mount }
	}
}

func (a *storageChangeAPI) inspect(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	gone := a.gone
	a.mu.Unlock()
	if gone {
		replyStatus(http.StatusNotFound)(w, r)
		return
	}
	runningDiskSlot(w, r)
}

func (a *storageChangeAPI) remove(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.gone = true
	a.mu.Unlock()
	replyStatus(http.StatusNoContent)(w, r)
}

func (a *storageChangeAPI) createVolume(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	_ = json.NewDecoder(r.Body).Decode(&a.volume)
	a.mu.Unlock()
	reply(map[string]string{"Name": slotRAM(0)})(w, r)
}

func (a *storageChangeAPI) createContainer(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("name") != slotName(0) { // a volume's chown container
		reply(map[string]string{"Id": "init"})(w, r)
		return
	}
	a.mu.Lock()
	_ = json.NewDecoder(r.Body).Decode(&a.created)
	a.mu.Unlock()
	reply(map[string]string{"Id": "c2"})(w, r)
}

func (a *storageChangeAPI) routes() map[string]http.HandlerFunc {
	routes := map[string]http.HandlerFunc{
		"GET /networks/pitlane-slot-0":          reply(map[string]string{"Id": "n"}),
		"GET /containers/pitlane-slot-0/json":   a.inspect,
		"GET /containers/json":                  reply([]map[string]string{}),
		"DELETE /containers/pitlane-slot-0":     a.remove,
		"GET /volumes/pitlane-slot-0-ram":       replyStatus(http.StatusNotFound),
		"POST /volumes/create":                  a.createVolume,
		"POST /containers/create":               a.createContainer,
		"POST /containers/init/start":           replyStatus(http.StatusNoContent),
		"POST /containers/init/wait":            reply(map[string]int{"StatusCode": 0}),
		"DELETE /containers/init":               replyStatus(http.StatusNoContent),
		"POST /containers/pitlane-slot-0/start": replyStatus(http.StatusNoContent),
	}
	for _, v := range slotVolumes(0) {
		routes["DELETE /volumes/"+v] = replyStatus(http.StatusNoContent)
	}
	for _, v := range slotDiskVolumes(0, true) {
		routes["GET /volumes/"+v] = reply(map[string]string{"Name": v})
	}
	return routes
}

// An idle slot on the wrong storage is wiped (all its volumes go, it loses
// its owner) and created again with a RAM disk.
func TestEnsureSlotStorageChangeIdle(t *testing.T) {
	p, _ := slotPool(1, SlotState{Index: 0, Status: statusStarting, Owner: "acme"})
	p.cfg.RAMDiskGB = 2
	p.cfg.StateFile = filepath.Join(t.TempDir(), "slots.json")
	fake := &storageChangeAPI{}
	api := newDockerAPI(t, p, fake.routes())
	if err := p.ensureSlot(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(api.called(), ",")
	for _, v := range slotVolumes(0) {
		if !strings.Contains(calls, "DELETE /volumes/"+v) {
			t.Fatalf("volume %s kept across a storage change: %s", v, calls)
		}
	}
	for _, v := range []string{slotDocker(0), slotWork(0)} {
		if strings.Contains(calls, "GET /volumes/"+v) {
			t.Fatalf("disk volume %s created again for a RAM disk slot: %s", v, calls)
		}
	}
	if p.slots[0].Owner != "" || p.slotRAMGB(0) != 2 {
		t.Fatalf("owner %q ram %d: a wiped slot has no owner", p.slots[0].Owner, p.slotRAMGB(0))
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if c := fake.created; c.Labels[LabelRAMDisk] != "2" || len(c.HostConfig.Mounts) != 2 || c.HostConfig.Mounts[0].Source != slotRAM(0) {
		t.Fatalf("created %+v", c)
	}
	opts, _ := fake.volume["DriverOpts"].(map[string]any)
	if fake.volume["Name"] != slotRAM(0) || opts["type"] != "tmpfs" || opts["o"] != "size=2g,mode=0755" {
		t.Fatalf("RAM disk volume %v", fake.volume)
	}
}

// A RAM disk volume of another size is replaced, one of the same size kept.
func TestEnsureRAMVolumeResize(t *testing.T) {
	p, _ := slotPool(1, SlotState{Index: 0, Status: statusStarting})
	var mu sync.Mutex
	var calls []string
	rec := func(h http.HandlerFunc, name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls = append(calls, name)
			mu.Unlock()
			h(w, r)
		}
	}
	newDockerAPI(t, p, map[string]http.HandlerFunc{
		"GET /volumes/pitlane-slot-0-ram":    reply(map[string]any{"Name": slotRAM(0), "Labels": map[string]string{LabelRAMDisk: "4"}}),
		"GET /containers/json":               reply([]map[string]string{}),
		"DELETE /volumes/pitlane-slot-0-ram": rec(replyStatus(http.StatusNoContent), "delete"),
		"POST /volumes/create":               rec(reply(map[string]string{"Name": slotRAM(0)}), "create"),
	})
	if err := p.ensureRAMVolume(context.Background(), 0, 2); err != nil || !slices.Equal(calls, []string{"delete", "create"}) {
		t.Fatalf("err %v calls %v", err, calls)
	}
	calls = nil
	if err := p.ensureRAMVolume(context.Background(), 0, 4); err != nil || len(calls) != 0 {
		t.Fatalf("same size must be kept: err %v calls %v", err, calls)
	}
}

// checkRAMDisk refuses a daemon without volume subpaths.
func TestCheckRAMDiskAPI(t *testing.T) {
	for _, c := range []struct {
		version string
		ok      bool
	}{{"1.44", false}, {"1.45", true}, {"1.57", true}} {
		srv := httptest.NewServer(http.NotFoundHandler())
		cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithVersion(c.version))
		if err != nil {
			t.Fatal(err)
		}
		p := newTestPool("owner")
		p.cli = cli
		if err := p.checkRAMDisk(context.Background()); (err == nil) != c.ok {
			t.Errorf("API %s: err %v", c.version, err)
		}
		_ = cli.Close()
		srv.Close()
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func slotStatus(p *Pool, i int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.slots[i].Status
}

// A slot that was starting when the setting changed, then ran a job on the
// old storage, is wiped when that job is released.
func TestSettleWipesSlotOnOldStorage(t *testing.T) {
	p, ops := slotPool(1, SlotState{Index: 0, Status: statusBusy, Owner: "acme"})
	overlayOps(ops, "overlay2")
	ops.onWipe = func(i int) { p.setSlotRAM(i, p.Config().RAMDiskGB) }
	p.cfg.RAMDiskGB = 2 // ramGB still 0: the slot runs on disk
	p.settle(context.Background(), 0, nil)
	if ops.wipes != 1 || p.slotRAMGB(0) != 2 || p.slots[0].Status != statusReady {
		t.Fatalf("wipes %d ram %d status %s", ops.wipes, p.slotRAMGB(0), p.slots[0].Status)
	}
	p.settle(context.Background(), 0, nil)
	if ops.wipes != 1 {
		t.Fatal("a slot already on the right storage must not be wiped again")
	}
}
