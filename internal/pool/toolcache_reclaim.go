package pool

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
)

// toolCacheMountUser is one container that references a managed tool cache
// volume. Slot is the slot index when the container is a managed slot daemon
// (Daemon true), and -1 otherwise (runners, job containers, unknown daemons).
type toolCacheMountUser struct {
	Volume string
	Slot   int
	Daemon bool
}

// toolCacheMountOps is implemented by diskOps implementations that can report
// the actual tool cache mounts of the host's containers. It is optional so
// fakes without tool cache state keep working.
type toolCacheMountOps interface {
	toolCacheMountUsers(ctx context.Context) ([]toolCacheMountUser, error)
}

// managedToolCacheVolume reports whether name is a shared or per-owner tool
// cache volume (the strict throwaway volumes have their own cleanup path).
func managedToolCacheVolume(name string) bool {
	if name == "pitlane-toolcache" {
		return true
	}
	return strings.HasPrefix(name, "pitlane-toolcache-") && len(name) > len("pitlane-toolcache-")
}

// toolCacheMountUsers lists every container that mounts a managed tool cache
// volume, with the slot index of managed slot daemons. Actual mounts are
// used, not the slots' desired state, so cached scope changes or stale daemon
// labels cannot hide a volume that is still pinned.
func (d dockerDiskOps) toolCacheMountUsers(ctx context.Context) ([]toolCacheMountUser, error) {
	list, err := d.p.cli.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var out []toolCacheMountUser
	for _, c := range list {
		daemon := c.Labels[LabelManaged] == "true" && c.Labels[LabelRole] == "dind"
		slot := -1
		if daemon {
			if n, err := strconv.Atoi(c.Labels[LabelSlot]); err == nil && n >= 0 {
				slot = n
			}
		}
		user := func(vol string) toolCacheMountUser {
			if daemon && slot >= 0 {
				return toolCacheMountUser{Volume: vol, Slot: slot, Daemon: true}
			}
			return toolCacheMountUser{Volume: vol, Slot: -1}
		}
		if c.Mounts != nil {
			for _, m := range c.Mounts {
				if m.Name == "" || !managedToolCacheVolume(m.Name) {
					continue
				}
				out = append(out, user(m.Name))
			}
			continue
		}
		// Older API responses/fakes may omit mounts: fall back to the daemon
		// label so the pin is still visible.
		if daemon {
			if vol := c.Labels[LabelToolVol]; managedToolCacheVolume(vol) {
				out = append(out, user(vol))
			}
		}
	}
	return out, nil
}

// removeIdleToolCacheVolumes removes per-owner tool cache volumes pinned only
// by idle ready slot daemons, largest first. The daemon mount is detached by
// recreating that slot only (no global restart), and the volume is removed
// with a non-forced call so Docker refuses if anything unexpected uses it.
// A volume is left alone when an active or reserved lease, a runner/job
// container, or another daemon needs it.
func (r *reclaim) removeIdleToolCacheVolumes(ctx context.Context, vols []volInfo) {
	if r.free >= r.minFree {
		return
	}
	mops, ok := r.ops.(toolCacheMountOps)
	if !ok {
		return
	}
	users, err := mops.toolCacheMountUsers(ctx)
	if err != nil {
		r.p.log.Error("list tool cache mounts", "error", err)
		return
	}
	byVol := map[string][]toolCacheMountUser{}
	for _, u := range users {
		if managedToolCacheVolume(u.Volume) {
			byVol[u.Volume] = append(byVol[u.Volume], u)
		}
	}
	sizes := map[string]int64{}
	for _, v := range vols {
		sizes[v.Name] = v.Size
	}
	cands := make([]string, 0, len(byVol))
	for name := range byVol {
		cands = append(cands, name)
	}
	sort.Slice(cands, func(i, j int) bool {
		if sizes[cands[i]] != sizes[cands[j]] {
			return sizes[cands[i]] > sizes[cands[j]]
		}
		return cands[i] < cands[j]
	})
	for _, name := range cands {
		if r.free >= r.minFree {
			return
		}
		slots, ok := r.p.claimIdleToolMount(name, byVol[name])
		if !ok {
			continue
		}
		failed := false
		for _, slot := range slots {
			if err := r.p.ops().syncToolVol(ctx, slot, ""); err != nil {
				r.p.log.Warn("detach idle tool cache", "slot", slot, "volume", name, "error", err)
				r.p.setStatus(slot, statusError, "detach tool cache: "+err.Error())
				failed = true
				continue
			}
			r.p.setSlotToolVol(slot, "")
			r.p.unclaim(ctx, slot)
		}
		if failed {
			// Some daemon may still mount the volume; keep it and let the
			// failed slot retry instead of forcing a removal.
			continue
		}
		before := r.free
		r.p.volMu.Lock()
		removed := r.removeVolume(ctx, name)
		r.p.volMu.Unlock()
		if removed && !r.measure("idle tool cache "+name, before) {
			return
		}
	}
}

// idleSlotLocked reports whether slot i is free to be detached for cache
// reclaim: ready, clean, not retiring and holding no active or reserved lease.
// Callers hold p.mu.
func (p *Pool) idleSlotLocked(i int, s *slot) bool {
	if _, leased := p.reserved[i]; leased {
		return false
	}
	return s.Status == statusReady && !s.retire && !s.dirty && !s.wiping && s.Runner == ""
}

// slotNeedsToolVolLocked reports whether slot s (not idle, or with a lease)
// needs the tool cache volume vol according to its actual desired mount or
// mounted state. Callers hold p.mu.
func (p *Pool) slotNeedsToolVolLocked(s *slot, vol string) bool {
	return s.toolVol == vol || slotToolVolFor(p.cfg, s.Owner, s.Runner) == vol
}

// claimIdleToolMount atomically verifies that every container user of vol is
// an idle ready slot daemon, that no other active/reserved lease needs vol,
// and claims those slots (status cleaning) for the detach. It returns false
// without changing anything when the volume is still needed.
func (p *Pool) claimIdleToolMount(vol string, users []toolCacheMountUser) ([]int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[int]bool{}
	var slots []int
	matched := false
	for _, u := range users {
		if u.Volume != vol {
			continue
		}
		matched = true
		if !u.Daemon || u.Slot < 0 {
			return nil, false
		}
		if seen[u.Slot] {
			continue
		}
		s, ok := p.slots[u.Slot]
		if !ok || !p.idleSlotLocked(u.Slot, s) {
			return nil, false
		}
		seen[u.Slot] = true
		slots = append(slots, u.Slot)
	}
	if !matched || len(slots) == 0 {
		return nil, false
	}
	for i, s := range p.slots {
		if s.wiping {
			// An owner-change Prepare holds an active/reserved lease whose
			// target owner is not recorded on the slot until the wipe
			// succeeds. Preserve idle tool caches until the wipe completes
			// rather than risk evicting the volume that pending lease needs.
			return nil, false
		}
		if seen[i] || p.idleSlotLocked(i, s) {
			continue
		}
		if p.slotNeedsToolVolLocked(s, vol) {
			return nil, false
		}
	}
	sort.Ints(slots)
	for _, i := range slots {
		p.slots[i].Status = statusCleaning
	}
	return slots, true
}
