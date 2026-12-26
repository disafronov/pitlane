package pool

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/versions"
	"github.com/docker/docker/api/types/volume"
)

// RAM disk
//
// On a slow disk, jobs that write thousands of small files (pnpm install,
// image builds) spend most of their time waiting for I/O. With RAMDiskGB set,
// each slot keeps its Docker data (/var/lib/docker: images, build cache,
// layers written by RUN steps) and its workspace on one tmpfs volume of that
// size instead of disk volumes:
//
//   - the slot daemon mounts the volume at ramDir, runs dockerd with
//     --data-root=ramDir/docker and bind-mounts ramDir/work at workDir, so
//     job containers still find the workspace at the same path;
//   - runners mount ramDir/work (a volume subpath) at workDir;
//   - the pnpm store stays on disk, in its own volume mounted over
//     workDir/.pnpm-store: it is still hardlinked with the owner's canonical
//     store (one copy in the page cache for every slot), and pnpm copies
//     packages from it into node_modules in RAM.
//
// A tmpfs only lives while a container mounts it: everything in it (images,
// build cache, workspace) is lost when the slot daemon stops with no runner
// left. Its pages are charged to the container that writes them and cannot
// be reclaimed, so container memory limits grow by the RAM disk size and
// the memory admission budget shrinks by every slot's RAM disk.

const (
	// ramDir is where the slot daemon mounts its RAM disk.
	ramDir = "/pitlane-ram"
	// LabelRAMDisk records on a slot container its RAM disk size in GB
	// (absent: on disk), and on a RAM disk volume its size.
	LabelRAMDisk = "dev.pitlane.ramdisk"
	// minRAMDiskAPI is the first Docker API with volume subpaths: an older
	// daemon would ignore the subpath and give runners the whole RAM disk.
	minRAMDiskAPI = "1.45"
	// ramFullPct is the RAM disk use (percent) from which a job is reported
	// to have filled it, and a cleaned slot to be rebuilt.
	ramFullPct = 95
	// ramPrunePct is the RAM disk use (percent) left after a job from which
	// the slot drops every image and its whole build cache.
	ramPrunePct = 50
)

// ramDindScript starts the slot daemon on its RAM disk. It runs on every
// container start, including restarts by Docker: the RAM disk is empty then.
// "$@" is dockerd and its arguments.
const ramDindScript = `set -e
mkdir -p ` + ramDir + `/docker ` + ramDir + `/work ` + workDir + `
chown ` + runnerUID + ` ` + ramDir + `/work
mount --bind ` + ramDir + `/work ` + workDir + `
exec dind "$@"`

func slotRAM(i int) string  { return fmt.Sprintf("pitlane-slot-%d-ram", i) }
func slotPnpm(i int) string { return fmt.Sprintf("pitlane-slot-%d-pnpm", i) }

// ramLabel is the LabelRAMDisk value of a RAM disk of gb ("" when off).
func ramLabel(gb int) string {
	if gb <= 0 {
		return ""
	}
	return strconv.Itoa(gb)
}

// slotDiskVolumes lists the disk volumes slot i uses with or without a RAM
// disk (the RAM disk volume itself is created by ensureRAMVolume).
func slotDiskVolumes(i int, ram bool) []string {
	if ram {
		return []string{slotExternals(i), slotPnpm(i)}
	}
	return []string{slotDocker(i), slotWork(i), slotExternals(i)}
}

// setSlotRAM records the RAM disk size of slot i's container.
func (p *Pool) setSlotRAM(i, gb int) {
	p.mu.Lock()
	if s, ok := p.slots[i]; ok {
		s.ramGB = gb
	}
	p.mu.Unlock()
}

// slotRAMGB returns the RAM disk size of slot i's container (0: on disk).
func (p *Pool) slotRAMGB(i int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.slots[i]; ok {
		return s.ramGB
	}
	return 0
}

// errRAMDiskAPI means the Docker daemon is too old for the RAM disk.
var errRAMDiskAPI = errors.New("the RAM disk needs Docker Engine 26 or newer (API " + minRAMDiskAPI + "): turn it off in Settings or upgrade Docker")

// checkRAMDisk refuses the RAM disk on a Docker daemon without volume
// subpaths.
func (p *Pool) checkRAMDisk(ctx context.Context) error {
	p.cli.NegotiateAPIVersion(ctx)
	if versions.LessThan(p.cli.ClientVersion(), minRAMDiskAPI) {
		return errRAMDiskAPI
	}
	return nil
}

// ensureRAMVolume creates slot i's RAM disk volume of gb GB. A volume of
// another size is replaced: only possible while no container uses it, which
// holds since the slot container was removed by the storage change.
func (p *Pool) ensureRAMVolume(ctx context.Context, i, gb int) error {
	name := slotRAM(i)
	if v, err := p.cli.VolumeInspect(ctx, name); err == nil {
		if v.Labels[LabelRAMDisk] == ramLabel(gb) {
			return nil
		}
		p.removeVolumeUsers(ctx, name)
		if err := p.cli.VolumeRemove(ctx, name, true); err != nil {
			return fmt.Errorf("remove RAM disk volume %s: %w", name, err)
		}
	}
	_, err := p.cli.VolumeCreate(ctx, volume.CreateOptions{
		Name:       name,
		Driver:     "local",
		DriverOpts: map[string]string{"type": "tmpfs", "device": "tmpfs", "o": fmt.Sprintf("size=%dg,mode=0755", gb)},
		Labels:     map[string]string{LabelManaged: "true", LabelRAMDisk: ramLabel(gb)},
	})
	if err != nil {
		return fmt.Errorf("create RAM disk volume %s: %w", name, err)
	}
	return nil
}

// ramUseScript prints the RAM disk use in percent, inside the slot daemon.
const ramUseScript = `df -P ` + ramDir + ` | awk 'NR==2{print $5+0}'`

// releaseRAMScript completes releaseScript for a slot on a RAM disk: it
// reports the RAM disk use before the cleanup and after it, and drops every
// image and the whole build cache when the RAM disk stays half full. Both
// steps are best effort and never change the script's exit code.
func releaseRAMScript(script string) string {
	return `echo "ram_before=$(` + ramUseScript + `)"
` + script + ` && {
use=$(` + ramUseScript + `)
if [ "${use:-0}" -ge ` + strconv.Itoa(ramPrunePct) + ` ]; then docker image prune -af >/dev/null 2>&1; docker builder prune -af >/dev/null 2>&1; fi
echo "ram_after=$(` + ramUseScript + `)"
}`
}

// ramKeepBuildGB is the build cache kept per slot: at most a quarter of a
// RAM disk (at least 1 GB), which the build cache would fill otherwise.
func ramKeepBuildGB(keepBuildGB, ramGB int) int {
	if ramGB <= 0 {
		return keepBuildGB
	}
	return max(1, min(keepBuildGB, ramGB/4))
}

// parseRAMUse reads key=percent from the output of releaseRAMScript (-1
// when missing).
func parseRAMUse(out, key string) int {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		}
	}
	return -1
}

// checkRAMUse reports a RAM disk the job filled and marks the slot dirty
// (rebuilt with an empty RAM disk before any reuse) when the cleanup could
// not free it.
func (p *Pool) checkRAMUse(i, ramGB int, out string) {
	before, after := parseRAMUse(out, "ram_before"), parseRAMUse(out, "ram_after")
	if before >= ramFullPct {
		p.log.Warn("the job filled the slot's RAM disk: it may have failed with \"no space left on device\"; raise the RAM disk size or turn it off in Settings",
			"slot", i, "ram_disk_gb", ramGB, "used_pct", before)
	}
	if after >= ramFullPct {
		p.log.Error("the slot's RAM disk is still full after the cleanup, rebuilding the slot", "slot", i, "used_pct", after)
		p.mu.Lock()
		if s, ok := p.slots[i]; ok {
			s.dirty = true
		}
		p.mu.Unlock()
	}
}

// applyRAMDisk moves every live slot to the storage the settings ask for:
// idle slots are wiped now; busy ones when their job is released (settle
// compares their storage with the settings), the others (starting, in error)
// when they next start (ensureSlot).
func (p *Pool) applyRAMDisk(ctx context.Context) {
	gb := p.Config().RAMDiskGB
	p.mu.Lock()
	var idle []int
	for i, s := range p.slots {
		if s.ramGB != gb && s.Status == statusReady {
			idle = append(idle, i)
		}
	}
	p.mu.Unlock()
	for _, i := range idle {
		if p.claimIdle(i) { // else leased meanwhile: its release applies it
			go p.rewipeIdle(ctx, i)
		}
	}
}

// rewipeIdle wipes a slot claimed by claimIdle to change its storage, again
// if the setting changed during the wipe (a few times at most).
func (p *Pool) rewipeIdle(ctx context.Context, i int) {
	for range 3 {
		p.log.Info("wiping idle slot to change its storage", "slot", i, "ram_disk_gb", p.Config().RAMDiskGB)
		if err := p.ops().wipe(ctx, i, p.slotToolVol(i)); err != nil {
			p.log.Error("storage change failed, the slot will be rebuilt", "slot", i, "error", err)
			p.wipeFailed(i, err)
			return
		}
		if !p.slotStarted(ctx, i) {
			return
		}
		if p.slotRAMGB(i) == p.Config().RAMDiskGB {
			break
		}
	}
	p.unclaim(ctx, i)
}

// slotStarted records the storage driver of a slot whose daemon just
// started. A slot on a RAM disk whose daemon does not use overlay is put in
// error: vfs would copy every layer into RAM. It returns false then.
func (p *Pool) slotStarted(ctx context.Context, i int) bool {
	p.recordStorageDriver(ctx, i)
	p.mu.Lock()
	s, ok := p.slots[i]
	bad := ok && s.ramGB > 0 && SlowStorageDriver(s.StorageDriver)
	driver := ""
	if ok {
		driver = s.StorageDriver
	}
	p.mu.Unlock()
	if bad {
		msg := "the slot daemon uses the " + driver + " storage driver on its RAM disk, not overlay2: turn the RAM disk off in Settings"
		p.log.Error(msg, "slot", i)
		p.setStatus(i, statusError, msg)
		return false
	}
	return true
}
