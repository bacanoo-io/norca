// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// comingBook is for which blocked work a node is on its way, or was asked for, by the looks of
// the blocked work trigger. The deployment watcher reads it: the progress deadline of a
// deployment does not end while its work waits for such a node.
//
// It lives in the leader's memory. A new leader does not have the gauges and the blocked work at
// once, so for ownLook it says of all work that a node may be coming.
type comingBook struct {
	began time.Time
	// kept is how long a node counts as coming after the last look that said so: when it has
	// joined, the scheduler is still to place the work on it.
	kept time.Duration

	l    sync.Mutex
	last map[targetKey]time.Time
}

func newComingBook(now time.Time, interval time.Duration) *comingBook {
	return &comingBook{began: now, kept: 3 * interval, last: map[targetKey]time.Time{}}
}

// note says that a look found nodes coming for the work.
func (b *comingBook) note(work map[targetKey]bool, now time.Time) {
	b.l.Lock()
	defer b.l.Unlock()
	for key := range work {
		b.last[key] = now
	}
	maps.DeleteFunc(b.last, func(_ targetKey, at time.Time) bool { return now.Sub(at) >= b.kept })
}

func (b *comingBook) isComing(key targetKey, now time.Time) bool {
	if now.Sub(b.began) < ownLook {
		return true
	}
	b.l.Lock()
	defer b.l.Unlock()
	at, ok := b.last[key]
	return ok && now.Sub(at) < b.kept
}

// hasComing reports whether nodes of the group are on their way, or were asked for in this look.
// The provider makes none now for a group that is refused or has stopped, so there only those
// that have a machine count.
func (g *demandGroup) hasComing() bool {
	return g.joining+g.slow > 0 || g.refused == "" && !g.isStopped && (g.pending > 0 || g.raised)
}

// noteComing notes for which work nodes are coming, once the scales of the look are written.
func (d *demandRun) noteComing() {
	work := map[targetKey]bool{}
	for key, groups := range d.comingFor {
		if slices.ContainsFunc(groups, (*demandGroup).hasComing) {
			work[key] = true
		}
	}
	d.r.coming.note(work, d.now)
}

func (u Unplaced) key() targetKey {
	ns := u.Namespace
	if ns == "" {
		ns = structs.DefaultNamespace
	}
	return targetKey{namespace: ns, job: u.Job, group: u.Group}
}

// NodeIsComing reports whether node scaling has a node on its way for blocked allocations of a
// task group. Only the leader knows.
func (a *Autoscaler) NodeIsComing(namespace, job, group string) bool {
	a.l.Lock()
	isEnabled, began := a.config.Enabled, a.began
	a.l.Unlock()
	r, now := a.runner.Load(), a.now()
	switch {
	case !isEnabled:
		return false
	case r != nil:
		return r.coming.isComing(targetKey{namespace: namespace, job: job, group: group}, now)
	}
	// It is about to run, or can't.
	return began.IsZero() || now.Sub(began) < ownLook
}
