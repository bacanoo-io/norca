// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// settleTracker remembers since when a target has not been settled (see
// targetState.isSettled), for the settle timeout of the scale downs. It lives
// in the leader's memory. Where a target has no entry, the wait starts when the
// state says it did (unsettledSince), so a new leader goes on with it. As with the waits of the
// node groups it acts on that after ownLook only.
type settleTracker struct {
	l     sync.Mutex
	since map[targetKey]unsettled
}

type unsettled struct {
	since time.Time
	seen  time.Time // the first evaluation of this leader that saw it
}

func newSettleTracker() *settleTracker {
	return &settleTracker{since: map[targetKey]unsettled{}}
}

// observe records what an evaluation saw of a target and returns for how long
// the target has not been settled, and for how long this leader has seen that itself; zero for
// a settled one. first says since when that is for a target without an entry.
func (s *settleTracker) observe(key targetKey, isSettled bool, now time.Time, first func() time.Time) (lasted, seen time.Duration) {
	s.l.Lock()
	defer s.l.Unlock()

	if isSettled {
		delete(s.since, key)
		return 0, 0
	}
	entry, ok := s.since[key]
	if !ok {
		entry = unsettled{since: earliest(first(), now), seen: now}
		s.since[key] = entry
	}
	return now.Sub(entry.since), now.Sub(entry.seen)
}

// forget drops a target whose policy is gone, or that an evaluation did not
// look at (outside the schedule of the policy, a stopped job): it may have been
// settled in the meantime, so the state is asked again.
func (s *settleTracker) forget(key targetKey) {
	s.l.Lock()
	defer s.l.Unlock()
	delete(s.since, key)
}

// unsettledSince returns since when the target, which is not settled, has not been, as far as
// the state says. Where that is not known, it is a time after the right one, now at the
// latest: a wait may last longer, but does not end early.
func (t *targetState) unsettledSince(store *state.StateStore, now time.Time) (time.Time, error) {
	since := now
	if t.instances == nil {
		// An object has no history of its status. It was as it is since it was last written.
		if t.modified.UnixNano() > 0 {
			since = t.modified
		}
		return since, nil
	}
	if t.status.Count < t.desired {
		versions, err := store.JobVersionsByID(nil, t.job.Namespace, t.job.ID)
		if err != nil {
			return now, err
		}
		if asked := t.askedSince(versions); !asked.IsZero() {
			since = later(asked, lastRunning(t.instances, t.desired))
			placed, err := t.lastUnexplained(store)
			if err != nil {
				return now, err
			}
			since = later(since, placed)
		}
	}
	if t.isMigrating {
		migrating, err := t.migratingSince(store)
		if err != nil {
			return now, err
		}
		if !migrating.IsZero() && migrating.Before(since) {
			since = migrating
		}
	}
	return since, nil
}

// askedSince returns since when the job has asked for as many instances as now, or for more, the
// zero time when that is not known.
func (t *targetState) askedSince(versions []*structs.Job) time.Time {
	slices.SortFunc(versions, func(a, b *structs.Job) int { return cmp.Compare(b.Version, a.Version) })
	var since time.Time
	for _, job := range versions {
		tg := job.LookupTaskGroup(t.group.Name)
		if job.CreateIndex != t.job.CreateIndex || job.Stop || tg == nil || int64(tg.Count) < t.desired || job.SubmitTime <= 0 {
			break
		}
		since = time.Unix(0, job.SubmitTime)
	}
	return since
}

// lastRunning returns when count instances ran for the last time, the zero time when they never
// did. An instance that does not run any more ran until its last change, which is by the clock
// of the servers. The one of its client could be behind. For those that are not in the state any
// more see lastUnexplained.
func lastRunning(instances []*structs.Allocation, count int64) time.Time {
	type change struct {
		at    time.Time
		isEnd bool
	}
	var changes []change
	running := int64(0)
	for _, alloc := range instances {
		modified := time.Unix(0, alloc.ModifyTime)
		start, _, ok := runningInterval(alloc, time.Time{}, modified)
		if !ok {
			continue
		}
		if start.After(modified) {
			start = modified
		}
		changes = append(changes, change{at: start})
		if alloc.ClientStatus == structs.AllocClientStatusRunning && !alloc.TerminalStatus() {
			running++
		} else {
			changes = append(changes, change{at: modified, isEnd: true})
		}
	}
	// Back in time: an end is one more instance before it, a start one less.
	slices.SortStableFunc(changes, func(a, b change) int { return b.at.Compare(a.at) })
	for _, c := range changes {
		if !c.isEnd {
			running--
		} else if running++; running >= count {
			return c.at
		}
	}
	return time.Time{}
}

// lastUnexplained returns the last time that an instance was placed that does not run yet and
// takes the place of none in the state, or that no place was found for one. The one before it can
// have been removed ("system gc", or a short eval_gc_threshold), and ran until about then.
func (t *targetState) lastUnexplained(store *state.StateStore) (time.Time, error) {
	known := make(map[string]bool, len(t.instances))
	for _, alloc := range t.instances {
		known[alloc.ID] = true
	}
	var last time.Time
	live := int64(0)
	for _, alloc := range t.instances {
		if alloc.TerminalStatus() {
			continue
		}
		live++
		if alloc.ClientStatus != structs.AllocClientStatusRunning && !known[alloc.PreviousAllocation] {
			last = later(last, time.Unix(0, alloc.CreateTime))
		}
	}
	if live >= t.desired {
		return last, nil
	}
	evals, err := store.EvalsByJob(nil, t.job.Namespace, t.job.ID)
	if err != nil {
		return time.Time{}, err
	}
	for _, eval := range evals {
		if _, isMissing := eval.FailedTGAllocs[t.group.Name]; isMissing && eval.Status == structs.EvalStatusBlocked {
			last = later(last, time.Unix(0, eval.CreateTime))
		}
	}
	return last, nil
}

// migratingSince returns since when instances are about to leave their nodes, the zero time when
// no node of them is drained. The mark of an instance has no time. A drain marks some, and the
// next ones when those run elsewhere, so it is not before the last change of an instance.
func (t *targetState) migratingSince(store *state.StateStore) (time.Time, error) {
	var started, changed time.Time
	for _, alloc := range t.instances {
		changed = later(changed, time.Unix(0, alloc.ModifyTime))
		if alloc.TerminalStatus() || !alloc.DesiredTransition.ShouldMigrate() {
			continue
		}
		node, err := store.NodeByID(nil, alloc.NodeID)
		if err != nil {
			return time.Time{}, err
		}
		if node == nil || node.DrainStrategy == nil || node.DrainStrategy.StartedAt.IsZero() {
			continue
		}
		if at := node.DrainStrategy.StartedAt; started.IsZero() || at.Before(started) {
			started = at
		}
	}
	if started.IsZero() {
		return started, nil
	}
	return later(started, changed), nil
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
