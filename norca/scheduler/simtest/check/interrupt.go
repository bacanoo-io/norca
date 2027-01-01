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

// sameWork returns whether what the allocation does is the work of the job as it is: no
// version since that of the allocation has other tasks.
func (c *Cluster) sameWork(a *structs.Allocation, job *structs.Job) bool {
	if a.Job.CreateIndex != job.CreateIndex {
		return false
	}
	since := uint64(0)
	for _, version := range c.NewWork[JobKey{job.Namespace, job.ID}][a.TaskGroup] {
		if version <= job.Version {
			since = version
		}
	}
	return a.Job.Version >= since
}

// holds returns whether the group says that interrupted work is not done again.
func holds(tg *structs.TaskGroup) bool {
	return tg.ReschedulePolicy != nil && tg.ReschedulePolicy.Interrupted == "fail"
}

// Interrupted returns the names of the group whose work was interrupted, when the group says
// that such work is not done again: the last allocation of the name that has this work was
// stopped by the servers or its client before its end, after it had started, and nobody asked
// for the work since. One that failed by itself is not interrupted, however it is replaced.
// With known, only these allocations count, as they were before a plan. What this plan stops
// for a new version of the job is interrupted too: it was to stay where it runs.
func (c *Cluster) Interrupted(job *structs.Job, tg *structs.TaskGroup, known map[string]*structs.Allocation) map[string]*structs.Allocation {
	last := c.lastOfWork(job, tg, known)
	for name, a := range last {
		stopped := a.DesiredStatus != "run" || a.ClientStatus == "complete"
		if !stopped || failed(a) || !started(a) {
			delete(last, name)
		}
	}
	return last
}

// FailedForGood returns the names of the group whose work failed as often as the job as it is
// allows, when the group says that interrupted work is not done again. known is as for
// Interrupted.
func (c *Cluster) FailedForGood(job *structs.Job, tg *structs.TaskGroup, known map[string]*structs.Allocation) map[string]*structs.Allocation {
	last := c.lastOfWork(job, tg, known)
	for name, a := range last {
		attempts := 0
		if a.RescheduleTracker != nil {
			for _, event := range a.RescheduleTracker.Events {
				if endedAt(a).UnixNano()-event.RescheduleTime < tg.ReschedulePolicy.Interval.Nanoseconds() {
					attempts++
				}
			}
		}
		if !failed(a) || tg.ReschedulePolicy.Unlimited || attempts < tg.ReschedulePolicy.Attempts {
			delete(last, name)
		}
	}
	return last
}

// failed returns whether the allocation failed by itself. A task that fails after its client
// killed the main task does not make it so.
func failed(a *structs.Allocation) bool {
	if a.ClientStatus != "failed" || killed(a) {
		return false
	}
	for _, s := range a.TaskStates {
		if s.Failed {
			return true
		}
	}
	return a.DesiredStatus == "run"
}

// killed returns whether the client killed the main task of the allocation, of which the groups
// here have one, or kept it from running again, because the servers stopped the allocation. It
// notes before the signal when another task is the reason.
func killed(a *structs.Allocation) bool {
	return slices.ContainsFunc(mains(a), func(s *structs.TaskState) bool {
		at := func(kind string) int {
			return slices.IndexFunc(s.Events, func(e *structs.TaskEvent) bool { return e.Type == kind })
		}
		signal, reason := at(structs.TaskKilling), at(structs.TaskSiblingFailed)
		if s.Failed || signal < 0 || reason >= 0 && reason < signal {
			return false
		}
		return at(structs.TaskKilled) >= 0 || s.Events[len(s.Events)-1].Type == structs.TaskRestarting
	})
}

// mains returns the states of the main tasks of the allocation.
func mains(a *structs.Allocation) (states []*structs.TaskState) {
	for _, t := range groupOf(a.Job, a.TaskGroup).Tasks {
		if s := a.TaskStates[t.Name]; t.Lifecycle == nil && s != nil {
			states = append(states, s)
		}
	}
	return states
}

// lastOfWork returns for each name of a group that does not do interrupted work again the
// allocation that had its place last, when it has the work of the job, this is not done, none
// runs, and nobody asked for it since.
func (c *Cluster) lastOfWork(job *structs.Job, tg *structs.TaskGroup, known map[string]*structs.Allocation) map[string]*structs.Allocation {
	if job.Type != "batch" || job.Stop || !holds(tg) {
		return nil
	}
	last, settled := map[string]*structs.Allocation{}, map[string]bool{}
	for _, a := range c.LiveOrGone(job, tg.Name) {
		if known != nil && known[a.ID] == nil || !c.sameWork(a, job) {
			continue
		}
		settled[a.Name] = settled[a.Name] || succeeded(a) || Live(a) && a.ClientStatus != "unknown"
		if best := last[a.Name]; best == nil || hadPlaceLater(a, best) {
			last[a.Name] = a
		}
	}
	for name, a := range last {
		asked := a.DesiredTransition.ForceReschedule != nil && *a.DesiredTransition.ForceReschedule
		if settled[name] || asked {
			delete(last, name)
		}
	}
	return last
}

// hadPlaceLater returns whether a had the place of the name after b: it is newer, unless one
// of them failed and still waits for what comes next. The other one was not needed then, also
// when the first one names it: it was placed while the client of the first one was away.
func hadPlaceLater(a, b *structs.Allocation) bool {
	waits := func(x, other *structs.Allocation) bool {
		kept := x.NextAllocation == other.ID && other.DesiredStatus != "run" && endedAt(x).After(time.Unix(0, other.CreateTime))
		return x.DesiredStatus == "run" && x.ClientStatus == "failed" && (x.NextAllocation == "" || kept)
	}
	if a.Job.Version == b.Job.Version && waits(a, b) != waits(b, a) {
		return waits(a, b)
	}
	return b.CreateIndex < a.CreateIndex
}

// started returns whether a task of the allocation may have run: only its client can tell
// that none did, at the end. A poststop task does none of the work.
func started(a *structs.Allocation) bool {
	if a.ClientStatus != "complete" && a.ClientStatus != "failed" {
		return true
	}
	after := map[string]bool{}
	for _, t := range groupOf(a.Job, a.TaskGroup).Tasks {
		after[t.Name] = t.Lifecycle != nil && t.Lifecycle.Hook == "poststop"
	}
	for name, s := range a.TaskStates {
		if !s.StartedAt.IsZero() && !after[name] {
			return true
		}
	}
	return false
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

// failedAt returns when the first task of the allocation failed, which its client reports at once:
// other tasks can end later.
func failedAt(a *structs.Allocation) time.Time {
	var at time.Time
	for _, s := range a.TaskStates {
		if s.Failed && (at.IsZero() || s.FinishedAt.Before(at)) {
			at = s.FinishedAt
		}
	}
	if at.IsZero() {
		return endedAt(a)
	}
	return at
}

// succeeded returns whether the allocation of a batch job ran to its end: no task failed, and
// the main tasks ended with exit code 0 before their client killed them, or kill_exit_done says
// that they had done their work then. A signal for a task that has ended changes nothing.
func succeeded(a *structs.Allocation) bool {
	main := mains(a)
	if a.Job.Type != "batch" || a.ClientStatus != "complete" || len(main) == 0 {
		return false
	}
	for _, s := range a.TaskStates {
		if s.Failed {
			return false
		}
	}
	// The groups here have one main task
	killedToo := slices.ContainsFunc(groupOf(a.Job, a.TaskGroup).Tasks, func(t *structs.Task) bool {
		return t.Lifecycle == nil && t.KillExitDone
	})
	for _, s := range main {
		var last *structs.TaskEvent
		for _, e := range s.Events {
			if e.Type != structs.TaskKilling && (e.Type != structs.TaskKilled || !killedToo) {
				last = e
			}
		}
		if last == nil || last.Type != structs.TaskTerminated || last.ExitCode != 0 {
			return false
		}
	}
	return true
}

// gaveUp returns the names of the allocations of the group that are not live and need no
// replacement, because they failed as often as the reschedule block of their version
// allows. One that gave up stays so in a newer version with the same tasks, whatever that one
// allows, but not in a job that was registered after a purge.
func (c *Cluster) gaveUp(job *structs.Job, tg *structs.TaskGroup) map[string]bool {
	names := map[string]bool{}
	for _, a := range c.LiveOrGone(job, tg.Name) {
		if a.Job.CreateIndex < job.CreateIndex {
			continue
		}
		old := groupOf(a.Job, tg.Name)
		if !sameVersion(a, job) && (old == nil || !sameTasks(old.Tasks, tg.Tasks)) {
			continue
		}
		if a.ClientStatus == "failed" && a.DesiredStatus == "run" && a.NextAllocation == "" && !old.ReschedulePolicy.Unlimited {
			names[a.Name] = true
		}
	}
	return names
}

// sameTasks returns whether the tasks do the same work: another kill_timeout changes in place.
func sameTasks(old, now []*structs.Task) bool {
	return slices.EqualFunc(old, now, func(a, b *structs.Task) bool {
		was := *a
		was.KillTimeout = b.KillTimeout
		return reflect.DeepEqual(&was, b)
	})
}

// heldUntil returns until when no other allocation may take the place of a lost
// one: its client may run it for the time of stop_after_client_disconnect, and
// then has the kill timeout to end it, and 15 seconds for what it killed. One that was
// stopped has its place until its client reports the end, since a client that is cut off
// does not get the stop.
func (c *Cluster) heldUntil(a *structs.Allocation) time.Time {
	until, tg := c.heldByServers(a), groupOf(a.Job, a.TaskGroup)
	if a.ClientStatus == "complete" || a.ClientStatus == "failed" || tg == nil || tg.MaxClientDisconnect != nil {
		return until // with a max_client_disconnect two may run
	}
	if end := c.ClientEnd[a.ID]; end.After(until) {
		return end // the client may count another time than the servers
	}
	return until
}

// heldByServers is heldUntil for a client that has the job as the servers have it.
func (c *Cluster) heldByServers(a *structs.Allocation) time.Time {
	tg, lost := groupOf(a.Job, a.TaskGroup), c.Lost[a.ID].Time
	if tg != nil && tg.StopAfterClientDisconnect != nil && *tg.StopAfterClientDisconnect > 0 &&
		a.DesiredStatus != "run" && (a.ClientStatus == "running" || a.ClientStatus == "pending") {
		return time.Unix(1<<40, 0) // the client was told to stop it, and did not report the end
	}
	if a.ClientStatus != "lost" || lost.IsZero() || tg == nil || tg.StopAfterClientDisconnect == nil {
		return time.Time{}
	}
	kill := 5 * time.Second
	for _, t := range tg.Tasks {
		kill = max(kill, t.KillTimeout)
	}
	return lost.Add(*tg.StopAfterClientDisconnect + kill + 15*time.Second)
}

// Places checks the new allocations of one plan of a service or batch job. A group of a service
// job gets none when the allocations that are known to run and the places that are held for a
// client that may still run a lost one are the count already. One that takes the place of
// another in the same plan is no more than before. In a batch job each index is a piece of
// work of its own: a new allocation has one below the count that is not done, that no other
// one runs, and that is not held. Canaries are passed over: they are beside the count.
func Places(before, after *Cluster, job *structs.Job, now time.Time) []Violation {
	if job == nil || job.Stop || perNode(job) {
		return nil
	}
	if job.Type == "batch" {
		return batchPlaces(before, after, job, now)
	}
	had := before.ids()
	// The scheduler takes a time that is over within its window as over
	holds := map[string]bool{}
	for _, a := range after.Allocs {
		holds[a.ID] = a.NextAllocation == "" && after.heldUntil(a).After(now.Add(after.Window))
	}
	// A name has one place, however many of its allocations were lost, and none is held
	// for a name that runs
	count := func(c *Cluster, tg *structs.TaskGroup) (placed, running, held int) {
		runs, waits := map[string]bool{}, map[string]bool{}
		for _, a := range c.Allocs {
			if a.Namespace != job.Namespace || a.JobID != job.ID || a.TaskGroup != tg.Name ||
				a.DeploymentStatus != nil && a.DeploymentStatus.Canary {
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
		if placed > 0 && running+held > tg.Count && (held == 0 || running+held > ran+waited) {
			out = append(out, Violation{Rule: RuleCount, Check: "places", Namespace: job.Namespace, Job: job.ID, Group: tg.Name,
				Detail: fmt.Sprintf("%d placed, now %d run and %d places are held, the count is %d", placed, running, held, tg.Count)})
		}
	}
	return out
}

// batchPlaces is Places for a batch job.
func batchPlaces(before, after *Cluster, job *structs.Job, now time.Time) []Violation {
	had := make(map[string]*structs.Allocation, len(before.Allocs))
	for _, a := range before.Allocs {
		had[a.ID] = a
	}
	var out []Violation
	for _, tg := range job.TaskGroups {
		interrupted, broken := after.Interrupted(job, tg, had), after.FailedForGood(job, tg, had)
		running, done, held, ran := map[string]int{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, a := range before.LiveOf(job.Namespace, job.ID, tg.Name) {
			ran[a.Name] = ran[a.Name] || a.ClientStatus != "unknown"
		}
		group := after.LiveOrGone(job, tg.Name)
		for _, a := range group {
			if Live(a) && a.ClientStatus != "unknown" {
				running[a.Name]++
			}
			done[a.Name] = done[a.Name] || after.sameWork(a, job) && succeeded(a)
			held[a.Name] = held[a.Name] || a.NextAllocation == "" && after.heldUntil(a).After(now.Add(after.Window))
		}
		for _, a := range group {
			if had[a.ID] != nil {
				continue
			}
			why := ""
			switch {
			case int(a.Index()) >= tg.Count:
				why = fmt.Sprintf("the count is %d", tg.Count)
			case done[a.Name]:
				why = "its work is done"
			case interrupted[a.Name] != nil:
				why = "its work was interrupted and is not done again"
			case broken[a.Name] != nil:
				why = "its work failed for good and is not done again"
			case running[a.Name] > 1:
				why = "another one runs"
			case held[a.Name] && !ran[a.Name]:
				why = "a client may still run a lost one"
			default:
				continue
			}
			out = append(out, Violation{Rule: RuleCount, Check: "places", Namespace: job.Namespace, Job: job.ID, Group: tg.Name,
				Alloc: a.Name, Detail: "it is placed, but " + why})
		}
	}
	return out
}

// ids returns the IDs of the allocations.
func (c *Cluster) ids() map[string]bool {
	ids := make(map[string]bool, len(c.Allocs))
	for _, a := range c.Allocs {
		ids[a.ID] = true
	}
	return ids
}

// Preempted checks that one plan preempts nothing of a group that may not be preempted.
func Preempted(before, after *Cluster) []Violation {
	was := make(map[string]*structs.Allocation, len(before.Allocs))
	for _, a := range before.Allocs {
		was[a.ID] = a
	}
	var out []Violation
	for _, a := range after.Allocs {
		old := was[a.ID]
		if old == nil || old.DesiredStatus != "run" || a.DesiredStatus != "evict" {
			continue
		}
		if may := groupOf(old.Job, old.TaskGroup).Preemptible; may != nil && !*may {
			out = append(out, Violation{Rule: RuleCount, Check: "preempted", Namespace: a.Namespace, Job: a.JobID, Group: a.TaskGroup,
				Alloc: a.Name, Detail: "it is preempted, but its group is not preemptible"})
		}
	}
	return out
}

// Repeated returns how many allocations of batch jobs do work that was done: they ran to exit
// code 0 by themselves after another one of the same name and work had ended with exit code 0,
// whatever the job says about such an end after the kill signal, or they still run.
func Repeated(c *Cluster) int {
	type work struct {
		job   JobKey
		name  string
		index uint64
		since int
	}
	type run struct {
		end      time.Time
		byItself bool
	}
	ended := map[work][]run{}
	for _, a := range c.Allocs {
		if a.Job.Type != "batch" || !Live(a) && (a.ClientStatus != "complete" || !started(a)) {
			continue
		}
		ok, r := true, run{end: endedAt(a), byItself: true}
		if Live(a) {
			r.end = time.Unix(1<<40, 0)
		}
		for _, s := range mains(a) {
			ok = ok && (Live(a) || slices.ContainsFunc(s.Events, func(e *structs.TaskEvent) bool { return e.Type == structs.TaskTerminated && e.ExitCode == 0 }))
			r.byItself = r.byItself && !slices.ContainsFunc(s.Events, func(e *structs.TaskEvent) bool { return e.Type == structs.TaskKilled })
		}
		if !ok {
			continue
		}
		key := work{job: JobKey{a.Namespace, a.JobID}, name: a.Name, index: a.Job.CreateIndex}
		for i, version := range c.NewWork[key.job][a.TaskGroup] {
			if version <= a.Job.Version {
				key.since = i + 1
			}
		}
		ended[key] = append(ended[key], r)
	}
	n := 0
	for _, runs := range ended {
		first := slices.MinFunc(runs, func(a, b run) int { return a.end.Compare(b.end) })
		for _, r := range runs {
			if r.byItself && r.end.After(first.end) {
				n++
			}
		}
	}
	return n
}

// Replacements checks the time of each replacement: a lost allocation is not
// replaced while its client may run it, one that did its work is not replaced,
// and one that failed is when the reschedule block allows it. What failed while
// its client was disconnected is left out, because the documentation does not
// say from when on its delay counts, and so is one that an operator wants rescheduled.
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
		// One that was replaced before it was lost is held by nobody, and the scheduler takes
		// a time that is over within its window as over
		if until := c.heldUntil(old); until.Sub(created) > c.Window && a.CreateIndex >= c.Lost[old.ID].Index {
			add("held", "its lost predecessor is replaced %s before its client has stopped it", until.Sub(created))
		}
		// Of a job that was purged nobody knows any more which versions had other work
		if !c.sameWork(old, a.Job) || !slices.ContainsFunc(c.Jobs, func(j *structs.Job) bool {
			return j.Namespace == a.Namespace && j.ID == a.JobID && j.CreateIndex == a.Job.CreateIndex
		}) {
			continue
		}
		// Before its client reported the work nobody knew of it, and what was placed then is
		// stopped, or did it too: Settled looks at that
		if succeeded(old) && created.After(endedAt(old)) && !(endedAway(old) && (a.ServerTerminalStatus() || succeeded(a))) {
			add("rerun", "its predecessor did the work already")
		}
		if !sameVersion(old, a.Job) {
			continue
		}
		// What an operator asked for does not wait, and what takes the place of one that was
		// stopped neither, whatever failed after that
		if old.ClientStatus != "failed" || killed(old) || endedAway(old) || old.DesiredTransition.ShouldForceReschedule() {
			continue
		}
		// It was replaced before it failed: it was stopped, or its client was away
		if created.Before(failedAt(old)) {
			continue
		}
		policy := groupOf(old.Job, old.TaskGroup).ReschedulePolicy
		if !policy.Unlimited && policy.Attempts == 0 {
			add("reschedule", "its predecessor failed, and rescheduling is disabled")
			continue
		}
		if due := failedAt(old).Add(policy.Delay - batched); created.Before(due) {
			add("reschedule", "it is rescheduled %s after the failure, the delay is %s", created.Sub(failedAt(old)), policy.Delay)
		}
	}
	return out
}
