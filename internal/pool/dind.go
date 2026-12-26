package pool

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
)

// Slot daemon (Docker-in-Docker) settings.
const (
	dindReadyTimeout = 90 * time.Second       // how long a daemon may take to answer after its start
	dindPollInterval = 500 * time.Millisecond // between two readiness checks
	mirrorURL        = "http://" + mirrorName + ":5000"
	// Docker pulls 3 layers at once by default; images with many layers
	// (databases, large base images) pull faster with more.
	maxConcurrentDownloads = 8
)

// ensureSlot makes slot i's daemon run with the current definition: its
// network and volumes exist, its container is created (or recreated when
// outdated), started and answering. A slot whose storage (disk or RAM disk,
// and its size) no longer matches the settings is wiped and recreated.
//
// The whole path holds the read side of volMu: the daemon mounts the slot's
// tool cache volume, and a concurrent disk reclaim taking volMu for writing
// could otherwise remove the volume after its chown but before its mount,
// making Docker recreate it with default ownership. Callers must not hold
// volMu already.
func (p *Pool) ensureSlot(ctx context.Context, i int) error {
	p.volMu.RLock()
	defer p.volMu.RUnlock()
	return p.ensureSlotLocked(ctx, i)
}

// ensureSlotLocked is ensureSlot with volMu.RLock held by the caller. It
// prepares the slot's tool cache volume before inspecting or creating its
// container (including restored slots, whose toolVol comes from persisted
// state). Do not reacquire volMu.RLock here: a waiting writer would deadlock
// a recursive read lock.
func (p *Pool) ensureSlotLocked(ctx context.Context, i int) error {
	cfg := p.Config()
	if toolVol := p.slotToolVol(i); toolVol != "" {
		if err := p.ensureVolume(ctx, toolVol); err != nil {
			return err
		}
	}
	if err := p.ensureSlotResources(ctx, cfg, i); err != nil {
		return err
	}
	name := slotName(i)
	info, err := p.cli.ContainerInspect(ctx, name)
	switch {
	case cerrdefs.IsNotFound(err):
		if err := p.ensureRAMDisk(ctx, cfg, i); err != nil {
			return err
		}
		if err := p.createDind(ctx, cfg, i); err != nil {
			return err
		}
	case err != nil:
		return fmt.Errorf("inspect dind: %w", err)
	case dindLabels(info)[LabelRAMDisk] != ramLabel(cfg.RAMDiskGB):
		return p.upgradeDind(ctx, i, dindLabels(info), true)
	case dindLabels(info)[LabelSpec] != slotSpecVersion:
		return p.upgradeDind(ctx, i, dindLabels(info), false)
	case !dindHasToolVol(info, p.slotToolVol(i)):
		// The actual mount/label of the existing daemon no longer matches
		// the slot's desired tool cache (changed cache scope, restored or
		// adopted owner): recreate it without touching its slot volumes.
		return p.upgradeDind(ctx, i, dindLabels(info), false)
	case info.State != nil && info.State.Running:
		p.setSlotRAM(i, cfg.RAMDiskGB)
		if cfg.Mirror {
			p.connectMirror(ctx, i)
		}
		return p.waitDind(ctx, name)
	default:
		if err := p.ensureRAMDisk(ctx, cfg, i); err != nil {
			return err
		}
	}
	p.setSlotRAM(i, cfg.RAMDiskGB)
	return p.startDind(ctx, cfg, i)
}

// dindLabels returns the container labels of an inspected slot daemon.
func dindLabels(info container.InspectResponse) map[string]string {
	if info.Config == nil {
		return nil
	}
	return info.Config.Labels
}

// mountedToolVol returns the volume name mounted at the runner's tool cache
// path and whether the inspect result carried mount information. A nil
// Mounts slice means the API response omitted mounts (older fakes/tests):
// callers then fall back to the daemon label.
func mountedToolVol(mounts []container.MountPoint) (vol string, known bool) {
	if mounts == nil {
		return "", false
	}
	for _, m := range mounts {
		if m.Destination == runnerToolDir {
			return m.Name, true
		}
	}
	return "", true
}

// dindHasToolVol reports whether the inspected daemon has the wanted tool
// cache volume mounted and labeled. Both the actual mount and LabelToolVol
// must agree when mount information is available.
func dindHasToolVol(info container.InspectResponse, want string) bool {
	if dindLabels(info)[LabelToolVol] != want {
		return false
	}
	if vol, known := mountedToolVol(info.Mounts); known {
		return vol == want
	}
	return true
}

// ensureSlotResources creates the slot's network and the disk volumes its
// storage uses.
func (p *Pool) ensureSlotResources(ctx context.Context, cfg Config, i int) error {
	if err := p.ensureNetwork(ctx, slotNetwork(i), false); err != nil {
		return err
	}
	for _, v := range slotDiskVolumes(i, cfg.RAMDiskGB > 0) {
		if err := p.ensureVolume(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// ensureRAMDisk creates the RAM disk volume of a slot container about to
// be created or started, when the settings ask for one.
func (p *Pool) ensureRAMDisk(ctx context.Context, cfg Config, i int) error {
	if cfg.RAMDiskGB <= 0 {
		return nil
	}
	if err := p.checkRAMDisk(ctx); err != nil {
		return err
	}
	return p.ensureRAMVolume(ctx, i, cfg.RAMDiskGB)
}

// createDind creates the slot container (not started).
func (p *Pool) createDind(ctx context.Context, cfg Config, i int) error {
	cc, hc, nc := dindSpec(cfg, i, p.slotToolVol(i))
	if _, err := p.cli.ContainerCreate(ctx, cc, hc, nc, nil, slotName(i)); err != nil {
		return fmt.Errorf("create dind: %w", err)
	}
	return nil
}

// dindSpec is the definition of slot i's container. Changing it requires
// bumping slotSpecVersion, so that existing slots are recreated. The RAM
// disk has its own label (LabelRAMDisk): turning it on or off, or resizing
// it, wipes the slot instead (see upgradeDind).
func dindSpec(cfg Config, i int, toolVol string) (*container.Config, *container.HostConfig, *network.NetworkingConfig) {
	name := slotName(i)
	cmd := []string{"--host=" + dindAddr, "--host=unix:///var/run/docker.sock", "--tls=false",
		"--max-concurrent-downloads=" + strconv.Itoa(maxConcurrentDownloads)}
	if cfg.Mirror {
		cmd = append(cmd, "--registry-mirror="+mirrorURL)
	}
	labels := map[string]string{LabelManaged: "true", LabelRole: "dind", LabelSlot: strconv.Itoa(i), LabelSpec: slotSpecVersion}
	if toolVol != "" {
		labels[LabelToolVol] = toolVol
	}
	cc := &container.Config{
		Image: cfg.DindImage,
		// Skip dockerd-entrypoint.sh: it would add its own TCP listener on
		// 0.0.0.0. The "dind" wrapper only prepares cgroups and mounts.
		Entrypoint: []string{"dind", "dockerd"},
		Cmd:        cmd,
		Env:        []string{"DOCKER_TLS_CERTDIR="},
		Labels:     labels,
		Hostname:   name,
	}
	hc := &container.HostConfig{
		Privileged:    true,
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		// /run (= /var/run) on tmpfs: emptied on every start. After an
		// unclean stop (host out of memory, power loss) a docker.pid left
		// in the container's filesystem made dockerd refuse to start
		// ("process with PID 1 is still running") and the slot restarted
		// in a loop.
		Tmpfs: map[string]string{"/run": "rw,nosuid,nodev,mode=755"},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: slotDocker(i), Target: "/var/lib/docker"},
			{Type: mount.TypeVolume, Source: slotWork(i), Target: workDir},
			{Type: mount.TypeVolume, Source: slotExternals(i), Target: externalsDir, ReadOnly: true},
		},
	}
	if cfg.RAMDiskGB > 0 {
		labels[LabelRAMDisk] = ramLabel(cfg.RAMDiskGB)
		cc.Entrypoint = []string{"sh", "-c", ramDindScript, "sh", "dockerd", "--data-root=" + ramDir + "/docker"}
		hc.Mounts = []mount.Mount{
			{Type: mount.TypeVolume, Source: slotRAM(i), Target: ramDir},
			{Type: mount.TypeVolume, Source: slotExternals(i), Target: externalsDir, ReadOnly: true},
		}
	}
	if toolVol != "" {
		// The runner bind-mounts /opt/hostedtoolcache into job containers at
		// /__t; the slot daemon resolves that source path, so it must be the
		// runner's tool cache volume here too.
		hc.Mounts = append(hc.Mounts, mount.Mount{Type: mount.TypeVolume, Source: toolVol, Target: runnerToolDir})
	}
	hc.Memory = cfg.slotMemoryBytes(cfg.RAMDiskGB)
	nc := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{slotNetwork(i): {Aliases: []string{name}}}}
	return cc, hc, nc
}

// upgradeDind replaces a slot container created by an older Pitlane, or
// with another storage (wipe). While a job runs in it, the slot is only
// marked: Release replaces it once the job is done. Otherwise it is replaced
// now. A plain upgrade keeps its volumes (and cache); a storage change wipes
// the slot, so that no data of a previous owner survives in the volumes of
// the storage left behind. labels are the current container's. Callers hold
// volMu.RLock (ensureSlotLocked).
func (p *Pool) upgradeDind(ctx context.Context, i int, labels map[string]string, wipe bool) error {
	name := slotName(i)
	if p.slotHasRunner(ctx, i) {
		gb, _ := strconv.Atoi(labels[LabelRAMDisk])
		p.mu.Lock()
		if s, ok := p.slots[i]; ok {
			s.ramGB = gb // the running job's runner must match its daemon; settle wipes it
			if !wipe {
				s.upgrade = true
			}
		}
		p.mu.Unlock()
		return p.waitDind(ctx, name)
	}
	if wipe {
		p.log.Info("wiping slot to change its storage", "slot", i, "ram_disk_gb", p.Config().RAMDiskGB)
		if err := p.resetSlot(ctx, i); err != nil {
			return err
		}
		return p.ensureSlotLocked(ctx, i)
	}
	p.log.Info("recreating slot with the current definition", "slot", i)
	if err := p.cli.ContainerRemove(ctx, name, container.RemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("remove outdated dind: %w", err)
	}
	return p.ensureSlotLocked(ctx, i)
}

// startDind starts a stopped (or just created) slot container and waits for
// its daemon.
func (p *Pool) startDind(ctx context.Context, cfg Config, i int) error {
	name := slotName(i)
	if cfg.Mirror {
		p.connectMirror(ctx, i)
	}
	if err := p.cli.ContainerStart(ctx, name, container.StartOptions{}); err != nil {
		return fmt.Errorf("start dind: %w", err)
	}
	if err := p.waitDind(ctx, name); err != nil {
		return err
	}
	// The work directory is shared with runner containers (uid 1001).
	out, code, err := p.ops().exec(ctx, name, "chown "+runnerUID+" "+workDir)
	if err != nil {
		return fmt.Errorf("chown %s in %s: %w", workDir, name, err)
	}
	if code != 0 {
		if msg := strings.TrimSpace(out); msg != "" {
			return fmt.Errorf("chown %s in %s: exit code %d: %s", workDir, name, code, msg)
		}
		return fmt.Errorf("chown %s in %s: exit code %d", workDir, name, code)
	}
	return nil
}

// connectMirror attaches the mirror to the slot's own network so slots never
// share a network with each other.
func (p *Pool) connectMirror(ctx context.Context, i int) {
	_ = p.cli.NetworkDisconnect(ctx, mirrorNetwork, slotName(i), true) // layout of older versions
	err := p.cli.NetworkConnect(ctx, slotNetwork(i), mirrorName, &network.EndpointSettings{Aliases: []string{mirrorName}})
	if err != nil && !alreadyConnected(err) {
		p.log.Warn("connect mirror to slot network", "slot", i, "error", err)
	}
}

// waitDind waits until the daemon in container name answers.
func (p *Pool) waitDind(ctx context.Context, name string) error {
	deadline := time.Now().Add(dindReadyTimeout)
	for time.Now().Before(deadline) {
		if _, code, err := p.ops().exec(ctx, name, "docker info >/dev/null 2>&1"); err == nil && code == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dindPollInterval):
		}
	}
	return errors.New("docker daemon in " + name + " did not become ready")
}

// slotHasRunner reports whether a runner container is running in a slot.
func (p *Pool) slotHasRunner(ctx context.Context, i int) bool {
	list, err := p.cli.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(
		filters.Arg("label", LabelRole+"=runner"), filters.Arg("label", LabelSlot+"="+strconv.Itoa(i)))})
	return err != nil || len(list) > 0 // when unsure, do not kill anything
}
