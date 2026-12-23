// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check

import (
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// batched is how much earlier than its time a rescheduling may come: those that
// are due within 5 seconds are made together.
const batched = 5 * time.Second

// sameVersion returns whether the allocation runs the job as it is.
func sameVersion(a *structs.Allocation, job *structs.Job) bool {
	return a.Job.Version == job.Version && a.Job.CreateIndex == job.CreateIndex
}

// endedAway returns whether the client of the allocation was disconnected and not
// back yet when the last task ended.
func endedAway(a *structs.Allocation) bool {
	away := false
	for _, s := range a.AllocStates {
		if !s.Time.After(endedAt(a)) {
			away = s.Value == "unknown"
		} else if s.Value == "unknown" {
			return true
		}
	}
	return away
}

// LiveOrGone returns all allocations of the group that the state has.
func (c *Cluster) LiveOrGone(job *structs.Job, group string) []*structs.Allocation {
	var out []*structs.Allocation
	for _, a := range c.Allocs {
		if a.JobID == job.ID && a.Namespace == job.Namespace && a.TaskGroup == group {
			out = append(out, a)
		}
	}
	return out
}

// WentWithout returns whether the allocation was stopped because its node or its room went,
// and has no replacement.
func WentWithout(a *structs.Allocation) bool {
	return a.ServerTerminalStatus() && a.NextAllocation == "" && (a.ClientStatus == structs.AllocClientStatusLost ||
		a.DesiredStatus == structs.AllocDesiredStatusEvict || a.DesiredDescription == "alloc is being migrated")
}

// PlaceHeld returns whether the group had another allocation that held a place and did not
// run when this one went: its client was disconnected, or it had failed and waited for its
// reschedule. It had no replacement yet, and was not stopped. The allocation itself counts
// when its client was away until it was lost: it had no place then.
func (c *Cluster) PlaceHeld(of *structs.Allocation) bool {
	then, ok := c.Lost[of.ID]
	if !ok {
		then = Moment{Time: time.Unix(0, of.ModifyTime), Index: of.ModifyIndex}
	}
	created := make(map[string]uint64)
	group := c.LiveOrGone(of.Job, of.TaskGroup)
	for _, a := range group {
		created[a.ID] = a.CreateIndex
	}
	return slices.ContainsFunc(group, func(a *structs.Allocation) bool {
		waits := a.ClientStatus == structs.AllocClientStatusFailed && !endedAt(a).After(then.Time)
		away := false
		for _, s := range a.AllocStates {
			if !s.Time.After(then.Time) && s.Value != structs.AllocClientStatusLost {
				away = s.Value == structs.AllocClientStatusUnknown
			}
		}
		if a.ID == of.ID {
			return away
		}
		if lost, ok := c.Lost[a.ID]; ok && lost.Index < then.Index || a.ServerTerminalStatus() && a.ModifyIndex < then.Index {
			return false
		}
		next, replaced := created[a.NextAllocation]
		return (away || waits) && (!replaced || next >= then.Index)
	})
}

// endedAt returns when the last task of the allocation ended.
func endedAt(a *structs.Allocation) time.Time {
	var at time.Time
	for _, s := range a.TaskStates {
		if s.FinishedAt.After(at) {
			at = s.FinishedAt
		}
	}
	return at
}

// succeeded returns whether the allocation of a batch job ran to its end: all its tasks
// ended with exit code 0, and its client did not kill them.
func succeeded(a *structs.Allocation) bool {
	if a.Job.Type != "batch" || a.ClientStatus != "complete" || len(a.TaskStates) == 0 {
		return false
	}
	for _, s := range a.TaskStates {
		if s.Failed || len(s.Events) == 0 {
			return false
		}
		if last := s.Events[len(s.Events)-1]; last.Type != structs.TaskTerminated || last.ExitCode != 0 {
			return false
		}
	}
	return true
}

// done returns how many allocations of the group are not live and need no
// replacement: the work of a batch job that is done, and what failed as often
// as the reschedule block of its version allows. One that gave up stays so in a
// newer version with the same tasks, whatever that one allows, but not in a job that
// was registered after a purge.
func (c *Cluster) done(job *structs.Job, tg *structs.TaskGroup) (finished, gaveUp int) {
	names := map[string]bool{} // work that was done twice counts once
	for _, a := range c.Allocs {
		if a.Namespace != job.Namespace || a.JobID != job.ID || a.TaskGroup != tg.Name {
			continue
		}
		if a.Job.CreateIndex < job.CreateIndex {
			continue
		}
		same := sameVersion(a, job)
		old := groupOf(a.Job, tg.Name)
		if !same && (old == nil || !reflect.DeepEqual(old.Tasks, tg.Tasks)) {
			continue
		}
		switch {
		case succeeded(a):
			if !same || names[a.Name] {
				continue
			}
			names[a.Name] = true
			finished++
		case a.ClientStatus == "failed" && a.DesiredStatus == "run" && a.NextAllocation == "" && !old.ReschedulePolicy.Unlimited:
			gaveUp++
		}
	}
	return finished, gaveUp
}

// heldUntil returns until when no other allocation may take the place of a lost
// one: its client may run it for the time of stop_after_client_disconnect, and
// then has the kill timeout to end it.
func (c *Cluster) heldUntil(a *structs.Allocation) time.Time {
	tg, lost := groupOf(a.Job, a.TaskGroup), c.Lost[a.ID].Time
	if a.ClientStatus != "lost" || lost.IsZero() || tg == nil || tg.StopAfterClientDisconnect == nil {
		return time.Time{}
	}
	kill := 5 * time.Second
	for _, t := range tg.Tasks {
		kill = max(kill, t.KillTimeout)
	}
	return lost.Add(*tg.StopAfterClientDisconnect + kill)
}

// Places checks the new allocations of one plan of a service or batch job: a
// group gets none when the allocations that are known to run, those that did
// their work and the places that are held for a client that may still run a lost
// one are the count already. One that takes the place of another in the same plan
// is no more than before. What a batch job finished above the count has no place when
// all the new ones replace an allocation below it, whose work is not done, or one that
// had its place until now, unless it has the place of an index that gave up.
func Places(before, after *Cluster, job *structs.Job, now time.Time) []Violation {
	if job == nil || job.Stop || perNode(job) {
		return nil
	}
	had := before.ids()
	// One evaluation comes for several that were lost within a second
	holds := map[string]bool{}
	for _, a := range after.Allocs {
		holds[a.ID] = a.NextAllocation == "" && after.heldUntil(a).After(now.Add(time.Second))
	}
	// A name has one place, however many of its allocations were lost, and none is held
	// for a name that runs or whose work is done
	count := func(c *Cluster, tg *structs.TaskGroup) (placed, running, held int) {
		runs, waits := map[string]bool{}, map[string]bool{}
		for _, a := range c.Allocs {
			if a.Namespace != job.Namespace || a.JobID != job.ID || a.TaskGroup != tg.Name {
				continue
			}
			if !had[a.ID] {
				placed++
			}
			// One that failed has its place until it is replaced
			failed := c == before && a.ClientStatus == "failed" && a.DesiredStatus == "run" && a.NextAllocation == ""
			if Live(a) && a.ClientStatus != "unknown" || failed {
				running++
				runs[a.Name] = true
			} else if sameVersion(a, job) && succeeded(a) {
				runs[a.Name] = true
			} else if holds[a.ID] && int(a.Index()) < tg.Count {
				waits[a.Name] = true
			}
		}
		for name := range waits {
			if !runs[name] {
				held++
			}
		}
		return placed, running, held
	}
	var out []Violation
	for _, tg := range job.TaskGroups {
		_, ran, waited := count(before, tg)
		placed, running, held := count(after, tg)
		finished, _ := after.done(job, tg)
		if placed == after.replacedBelow(before, job, tg)+after.replacedAbove(before, job, tg) {
			finished -= max(0, after.finishedAbove(job, tg)-after.gaveUpBelow(job, tg))
		}
		if placed > 0 && running+finished+held > tg.Count && (held == 0 || running+held > ran+waited) {
			out = append(out, Violation{Rule: RuleCount, Check: "places", Namespace: job.Namespace, Job: job.ID, Group: tg.Name,
				Detail: fmt.Sprintf("%d placed, now %d run, %d finished and %d places are held, the count is %d", placed, running, finished, held, tg.Count)})
		}
	}
	return out
}

// gaveUpBelow returns how many indexes below the count gave their place to a higher one that
// ended: an allocation of the index failed and was stopped as one too many, and no
// allocation above the count goes on in its place.
func (c *Cluster) gaveUpBelow(job *structs.Job, tg *structs.TaskGroup) int {
	names, above := map[string]bool{}, 0
	for _, a := range c.LiveOf(job.Namespace, job.ID, tg.Name) {
		if int(a.Index()) >= tg.Count && a.ClientStatus != "unknown" {
			above++
		}
	}
	for _, a := range c.Allocs {
		if a.Namespace == job.Namespace && a.JobID == job.ID && a.TaskGroup == tg.Name && sameVersion(a, job) &&
			int(a.Index()) < tg.Count && a.ClientStatus == "failed" && a.DesiredStatus == "stop" && a.NextAllocation == "" {
			names[a.Name] = true
		}
	}
	return max(0, len(names)-above)
}

// finishedAbove returns how many indexes that the count does not have any more did their
// work in a batch group.
func (c *Cluster) finishedAbove(job *structs.Job, tg *structs.TaskGroup) int {
	names := map[string]bool{}
	for _, a := range c.Allocs {
		if a.Namespace == job.Namespace && a.JobID == job.ID && a.TaskGroup == tg.Name &&
			sameVersion(a, job) && succeeded(a) && int(a.Index()) >= tg.Count {
			names[a.Name] = true
		}
	}
	return len(names)
}

// ids returns the IDs of the allocations.
func (c *Cluster) ids() map[string]bool {
	ids := make(map[string]bool, len(c.Allocs))
	for _, a := range c.Allocs {
		ids[a.ID] = true
	}
	return ids
}

// replacedAbove returns how many allocations of the group that before does not have replace
// one with an index that the count does not have any more, which had a place before: it was
// live, or had failed and was not stopped.
func (c *Cluster) replacedAbove(before *Cluster, job *structs.Job, tg *structs.TaskGroup) int {
	had, placed := before.ids(), map[string]bool{}
	for _, a := range before.Allocs {
		failed := a.ClientStatus == "failed" && a.DesiredStatus == "run" && a.NextAllocation == ""
		placed[a.ID] = (Live(a) || failed) && int(a.Index()) >= tg.Count
	}
	n := 0
	for _, a := range c.LiveOrGone(job, tg.Name) {
		if !had[a.ID] && placed[a.PreviousAllocation] {
			n++
		}
	}
	return n
}

// replacedBelow returns how many allocations of the group that before does not have take the
// place of one with an index below the count: they name it, or it went before, when no node
// had room for another. What failed and was stopped as one too many has no place to take.
func (c *Cluster) replacedBelow(before *Cluster, job *structs.Job, tg *structs.TaskGroup) int {
	had := before.ids()
	mine := make([]*structs.Allocation, 0)
	went := make(map[string]bool)
	for _, a := range c.Allocs {
		if a.Namespace != job.Namespace || a.JobID != job.ID || a.TaskGroup != tg.Name || int(a.Index()) >= tg.Count {
			continue
		}
		mine = append(mine, a)
		if had[a.ID] && WentWithout(a) {
			went[a.Name] = true
		}
	}
	n := 0
	for _, a := range mine {
		if !had[a.ID] && (a.PreviousAllocation != "" || went[a.Name]) {
			n++
		}
	}
	return n
}

// Replacements checks the time of each replacement: a lost allocation is not
// replaced while its client may run it, one that did its work is not replaced,
// and one that failed is when the reschedule block allows it. What failed while
// its client was disconnected is left out, because the documentation does not
// say from when on its delay counts.
func Replacements(c *Cluster) []Violation {
	byID := make(map[string]*structs.Allocation, len(c.Allocs))
	for _, a := range c.Allocs {
		byID[a.ID] = a
	}
	var out []Violation
	for _, a := range c.Allocs {
		old := byID[a.PreviousAllocation]
		if old == nil {
			continue
		}
		add := func(check, format string, args ...any) {
			out = append(out, Violation{Rule: RuleCount, Check: check, Namespace: a.Namespace, Job: a.JobID, Group: a.TaskGroup,
				Alloc: a.Name, Detail: fmt.Sprintf(format, args...)})
		}
		created := time.Unix(0, a.CreateTime)
		// One that was replaced before it was lost is held by nobody
		if until := c.heldUntil(old); created.Before(until) && a.CreateIndex >= c.Lost[old.ID].Index {
			add("held", "its lost predecessor is replaced %s before its client has stopped it", until.Sub(created))
		}
		if !sameVersion(old, a.Job) {
			continue
		}
		// Before its client reported the work nobody knew of it, and what was placed then is
		// stopped, or did it too: Settled looks at that
		if succeeded(old) && created.After(endedAt(old)) && !(endedAway(old) && (a.ServerTerminalStatus() || succeeded(a))) {
			add("rerun", "its predecessor did the work already")
		}
		if old.ClientStatus != "failed" || endedAway(old) {
			continue
		}
		// It was replaced while its client was away, and failed after the return
		if _, returned := old.LastReconnect(); returned && created.Before(endedAt(old)) {
			continue
		}
		policy := groupOf(old.Job, old.TaskGroup).ReschedulePolicy
		if !policy.Unlimited && policy.Attempts == 0 {
			add("reschedule", "its predecessor failed, and rescheduling is disabled")
			continue
		}
		if due := endedAt(old).Add(policy.Delay - batched); created.Before(due) {
			add("reschedule", "it is rescheduled %s after the failure, the delay is %s", created.Sub(endedAt(old)), policy.Delay)
		}
	}
	return out
}
