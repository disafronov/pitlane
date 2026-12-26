package pool

import "time"

// strictWait bounds how long strict jobs wait for a clean slot (one being
// rebuilt after a strict job) instead of wiping a warm slot. That rebuild is
// the same host-side wipe Prepare would run on the warm slot, and it started
// earlier, so waiting for it never delays the job beyond what wiping would
// cost; the bound only covers a cleanup that takes unusually long or fails.
const strictWait = 20 * time.Second

// Wipe reasons, the label values of pitlane_slot_wipes_total.
const (
	WipeOwnerChange  = "owner_change"
	WipeStrict       = "strict"
	WipeUnknownOwner = "unknown_owner"
)

// WipeReasons lists every wipe reason.
var WipeReasons = []string{WipeOwnerChange, WipeStrict, WipeUnknownOwner}

// choice is the slot Acquire hands out.
type choice struct {
	s    *slot
	wipe bool
	// keeps is how many other warm slots the previous owner keeps (wiped
	// slots only).
	keeps int
}

// needsWipe reports whether s must be rebuilt before a job of owner. The
// shared scope lets owners share caches, but a slot left by a strict job, or
// whose last owner is unknown (it may have been a strict job), is always
// wiped, and so is any non-empty slot for a strict job.
func (p *Pool) needsWipe(s *slot, owner string, strict bool) bool {
	return (p.cfg.CacheScope == scopeOwner || strict || worthless(s.Owner)) && s.Owner != "" && (s.Owner != owner || strict)
}

// worthless reports whether the cache of a slot last used by owner can serve
// no one: it is wiped before any job whatever happens, so taking it loses
// nothing.
func worthless(owner string) bool { return owner == StrictOwner || owner == UnknownOwner }

// warmFor reports whether s holds a cache its owner keeps using.
func warmFor(s *slot, owner string) bool {
	if s.Owner != owner || s.dirty || s.retire || s.wiping {
		return false
	}
	switch s.Status {
	case statusReady, statusBusy, statusCleaning, statusStarting:
		return true
	}
	return false
}

// othersWarmLocked counts the other warm slots of s's owner. Callers hold
// p.mu.
func (p *Pool) othersWarmLocked(s *slot) int {
	n := 0
	for _, o := range p.slots {
		if o != s && warmFor(o, s.Owner) {
			n++
		}
	}
	return n
}

// strictCleaningLocked reports whether a slot is being rebuilt after a strict
// job: it comes back clean shortly. Once its volumes are gone it no longer
// has an owner (its daemon restarts, its externals are copied), so a slot in
// cleanup without an owner counts too: it comes back empty either way (the
// other case is an idle empty slot pruned for disk space). Callers hold p.mu.
func (p *Pool) strictCleaningLocked() bool {
	for _, s := range p.slots {
		if (s.Owner == StrictOwner || s.Owner == "") && s.Status == statusCleaning && !s.dirty && !s.retire {
			return true
		}
	}
	return false
}

// affinity ranks a slot that needs no wipe, lower first: same target, same
// owner, empty, then (shared scope) another owner's. A strict job only gets
// empty slots here, its reserved ones first.
func affinity(s *slot, owner string, targetID int64, strict, reserved bool) int {
	switch {
	case strict && reserved:
		return 0
	case strict:
		return 1 // overflow to an empty slot outside the reserved ones
	case s.Owner == owner && s.TargetID == targetID:
		return 0
	case s.Owner == owner:
		return 1
	case s.Owner == "":
		return 2
	}
	return 3
}

// warmer reports whether a slot that needs no wipe should be preferred to
// the current best one of the same affinity. Among the slots of its own
// target, a heavy job (predicted at least HeavyJobBytes) takes the most
// recently used one, whose cache is the warmest, and a light one the least
// recently used, leaving the warm ones to heavy jobs; a job without
// prediction, like any other tie, takes the lowest index.
func warmer(s, best *slot, aff int, predicted int64) bool {
	if aff == 0 && predicted > 0 && s.LastUsed != best.LastUsed {
		if predicted >= HeavyJobBytes {
			return s.LastUsed > best.LastUsed
		}
		return s.LastUsed < best.LastUsed
	}
	return s.Index < best.Index
}

// sacrifice ranks a slot to wipe, lower first: a cache no one can use, then
// the slot of an owner that keeps another warm slot (an owner's last warm
// slot goes last), then the least recently used.
func sacrifice(s *slot, keeps int) (tier int, lastUsed int64) {
	switch {
	case worthless(s.Owner):
		tier = 0
	case keeps > 0:
		tier = 1
	default:
		tier = 2
	}
	return tier, s.LastUsed
}

// chooseLocked picks the free slot for a job, by expected cache loss:
//
//  1. a slot that needs no wipe: same target, then same owner, then empty
//     (for strict jobs: empty only), then (shared scope) another owner's;
//  2. otherwise a slot to wipe: one whose cache no one can use (unknown
//     owner, left by a strict job), then one whose owner keeps at least one
//     other warm slot, then any; least recently used first, then lowest
//     index.
//
// With slots reserved for strict jobs (StrictSlots), non-strict jobs never
// get them, and strict jobs get them first, then overflow to a slot with no
// cache to lose (empty, unknown owner, left by a strict job), then to a warm
// slot whose owner keeps another warm one. They never wipe an owner's last
// warm slot outside the reserved ones and wait instead (WaitStrictSlot):
// a reserved slot frees up when its strict job ends.
//
// Strict jobs also wait (WaitStrictSlot) rather than wipe a warm slot while
// a slot is being rebuilt after a strict job, for at most strictWait. A slot
// whose storage is blocked by disk pressure is skipped; when no other slot
// can serve the job, it waits for disk space (WaitDisk). It returns the reason
// when no slot can be handed out. Callers hold p.mu.
func (p *Pool) chooseLocked(r Request, blocked func(*slot) bool) (choice, string) {
	reserved := p.reservedLocked()
	var c candidates
	for _, s := range p.slots {
		if s.Status != statusReady || s.retire || s.dirty {
			continue
		}
		p.considerLocked(&c, s, r, reserved[s.Index], len(reserved) > 0, blocked)
	}
	if c.clean != nil {
		return choice{s: c.clean}, ""
	}
	if c.dirty != nil {
		if r.Strict && !worthless(c.dirty.Owner) && p.strictWaitLocked() {
			return choice{}, WaitStrictSlot
		}
		return choice{s: c.dirty, wipe: true, keeps: c.keeps}, ""
	}
	switch {
	case c.storageBlocked:
		return choice{}, WaitDisk
	case c.skipped:
		return choice{}, WaitStrictSlot
	default:
		return choice{}, WaitSlot
	}
}

// candidates are the best free slots chooseLocked has seen so far.
type candidates struct {
	clean *slot // best slot needing no wipe
	aff   int   // its affinity

	dirty *slot // best slot to wipe
	tier  int   // its sacrifice tier
	used  int64 // its LastUsed
	keeps int   // other warm slots its owner keeps

	skipped        bool // a free slot a strict job may not wipe
	storageBlocked bool // a free slot skipped because its storage cannot take the job
}

// considerLocked ranks free slot s for r. reserved tells whether s is
// reserved for strict jobs, anyReserved whether any slot is. blocked reports
// whether s's backing storage cannot accept a new job. Callers hold p.mu.
func (p *Pool) considerLocked(c *candidates, s *slot, r Request, reserved, anyReserved bool, blocked func(*slot) bool) {
	if reserved && !r.Strict {
		return
	}
	if !p.needsWipe(s, r.Owner, r.Strict) {
		if blocked != nil && blocked(s) {
			c.storageBlocked = true
			return
		}
		a := affinity(s, r.Owner, r.TargetID, r.Strict, reserved)
		if c.clean == nil || a < c.aff || (a == c.aff && warmer(s, c.clean, a, r.Predicted)) {
			c.clean, c.aff = s, a
		}
		return
	}
	keeps := p.othersWarmLocked(s)
	if r.Strict && anyReserved && !reserved && !worthless(s.Owner) && keeps == 0 {
		c.skipped = true // the owner's last warm cache: wait for a reserved slot
		return
	}
	if blocked != nil && blocked(s) {
		c.storageBlocked = true
		return
	}
	tier, used := sacrifice(s, keeps)
	if r.Strict && reserved {
		tier = -1 // a strict job wipes its reserved slot first
	}
	if c.dirty == nil || tier < c.tier || (tier == c.tier && (used < c.used || (used == c.used && s.Index < c.dirty.Index))) {
		c.dirty, c.tier, c.used, c.keeps = s, tier, used, keeps
	}
}

// strictWaitLocked reports whether a strict job should wait for a slot being
// rebuilt after a strict job rather than wipe a warm one, for at most
// strictWait since it started waiting. Callers hold p.mu.
func (p *Pool) strictWaitLocked() bool {
	if !p.strictCleaningLocked() {
		return false
	}
	now := p.clock()
	if p.strictWaitSince.IsZero() {
		p.strictWaitSince = now
	}
	return now.Sub(p.strictWaitSince) < strictWait
}

// wipeReason is the metric label of a wipe before a job.
func wipeReason(prevOwner string, strict bool) string {
	switch {
	case strict:
		return WipeStrict
	case prevOwner == UnknownOwner:
		return WipeUnknownOwner
	}
	return WipeOwnerChange
}

// SlotWipes returns how many slots were wiped before a job since start, by
// reason (every reason present).
func (p *Pool) SlotWipes() map[string]int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int64, len(WipeReasons))
	for _, r := range WipeReasons {
		out[r] = p.wipes[r]
	}
	return out
}
