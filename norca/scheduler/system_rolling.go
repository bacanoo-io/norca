// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// updateLimits tells how many allocations of each group a rolling update of a system or
// sysbatch job may replace now. A group without a limit is not in it.
//
// At most max_parallel allocations of a group are replaced within stagger, whatever
// evaluates the job. The allocations themselves tell how many were: there is no other
// record of the update, so it goes on after a change of the leader, and a new version of the
// job in the middle of it finds the places in use.
type updateLimits map[string]*updateLimit

type updateLimit struct {
	strategy *structs.UpdateStrategy
	now      time.Time

	// until is when each of the places in use gets free.
	until []time.Time
}

func newUpdateLimits(job *structs.Job, allocs []*structs.Allocation, now time.Time) updateLimits {
	limits := make(updateLimits)
	if job.Stopped() {
		return limits
	}
	for _, tg := range job.TaskGroups {
		if strategy := systemUpdateStrategy(job, tg); strategy.Rolling() {
			limits[tg.Name] = &updateLimit{strategy: strategy, now: now}
		}
	}
	if len(limits) == 0 {
		return limits
	}

	var byID map[string]*structs.Allocation
	previous := func(alloc *structs.Allocation) *structs.Allocation {
		if byID == nil {
			byID = make(map[string]*structs.Allocation, len(allocs))
			for _, a := range allocs {
				byID[a.ID] = a
			}
		}
		return byID[alloc.PreviousAllocation]
	}
	for _, alloc := range allocs {
		if limit := limits[alloc.TaskGroup]; limit != nil {
			limit.count(alloc, previous)
		}
	}
	return limits
}

// systemUpdateStrategy returns the update block that holds for a group of a system or
// sysbatch job: its own one, which has the values of the job in it for what it does not set
// (api.TaskGroup.Canonicalize), or that of the job.
func systemUpdateStrategy(job *structs.Job, tg *structs.TaskGroup) *structs.UpdateStrategy {
	if tg.Update != nil {
		return tg.Update
	}
	return &job.Update
}

// count adds the place that an allocation uses, if any:
//   - one that replaced an allocation of another version, since it was created. When the
//     other one is collected already, it is taken for one of another version.
//   - one that was stopped for an update and has no replacement, because the constraints of
//     the new version leave its node out, since it was stopped.
func (l *updateLimit) count(alloc *structs.Allocation, previous func(*structs.Allocation) *structs.Allocation) {
	if alloc.PreviousAllocation != "" && l.recent(alloc.CreateTime) {
		if old := previous(alloc); old == nil || old.Job.JobModifyIndex != alloc.Job.JobModifyIndex {
			l.until = append(l.until, time.Unix(0, alloc.CreateTime).Add(l.strategy.Stagger))
		}
	}
	if alloc.DesiredStatus == structs.AllocDesiredStatusStop && alloc.DesiredDescription == allocUpdating &&
		alloc.NextAllocation == "" && l.recent(alloc.ModifyTime) {
		l.until = append(l.until, time.Unix(0, alloc.ModifyTime).Add(l.strategy.Stagger))
	}
}

// recent returns whether a time is less than stagger away. It may lie ahead: the clock of the
// leader sets it, and a clock can be set back. What is further away does not count, so that no
// clock holds up an update for longer than twice the stagger.
func (l *updateLimit) recent(at int64) bool {
	return l.now.Sub(time.Unix(0, at)).Abs() < l.strategy.Stagger
}

// take uses a place for an update of the group, and returns false when none is left.
func (l updateLimits) take(group string) bool {
	limit := l[group]
	if limit == nil {
		return true
	}
	if len(limit.until) >= limit.strategy.MaxParallel {
		return false
	}
	limit.until = append(limit.until, limit.now.Add(limit.strategy.Stagger))
	return true
}

// giveBack returns the last place that was taken, of an update that was not made.
func (l updateLimits) giveBack(group string) {
	if limit := l[group]; limit != nil {
		limit.until = limit.until[:len(limit.until)-1]
	}
}

// wait returns after which time the first of the groups gets a place whose updates are held
// back, 0 when there are none.
func (l updateLimits) wait(held []allocTuple) (first time.Duration) {
	asked := make(map[string]struct{}, len(l))
	for _, tuple := range held {
		group := tuple.TaskGroup.Name
		if _, ok := asked[group]; ok {
			continue
		}
		asked[group] = struct{}{}
		limit := l[group]
		until := slices.SortedFunc(slices.Values(limit.until), time.Time.Compare)
		if wait := until[len(until)-limit.strategy.MaxParallel].Sub(limit.now); first == 0 || wait < first {
			first = wait
		}
	}
	return first
}

// continueUpdate makes sure that an evaluation goes on with the updates that max_parallel
// holds back, when the next place gets free. It is called when the plan is stored, so that
// this evaluation finds the place free. One that waits already for the job is enough when it
// comes in time.
func (s *SystemScheduler) continueUpdate() error {
	if s.updateWait <= 0 || s.nextEval != nil {
		return nil
	}
	evals, err := s.state.EvalsByJob(nil, s.eval.Namespace, s.eval.JobID)
	if err != nil {
		return fmt.Errorf("failed to get the evaluations of job %q: %w", s.eval.JobID, err)
	}
	due := time.Now().Add(s.updateWait)
	for _, eval := range evals {
		if eval.TriggeredBy != structs.EvalTriggerRollingUpdate || eval.Status != structs.EvalStatusPending || eval.ID == s.eval.ID ||
			s.eval.AnnotatePlan { // a dry run, which tells when the next round comes
			continue
		}
		// It was made a little later than the allocations of its round
		late := min(eval.Wait/4, 5*time.Second)
		if !time.Unix(0, eval.CreateTime).Add(eval.Wait).After(due.Add(late)) {
			s.nextEval = eval
			return nil
		}
	}

	next := s.eval.NextRollingEval(s.updateWait)
	if err := s.planner.CreateEval(next); err != nil {
		s.logger.Error("failed to make next eval for rolling update", "error", err)
		return err
	}
	s.nextEval = next
	s.logger.Debug("rolling update limit reached, next eval created", "next_eval_id", next.ID)
	return nil
}
