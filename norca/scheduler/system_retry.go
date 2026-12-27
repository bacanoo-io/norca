// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation of a system job that failed, after its client has restarted the tasks as
// often as the restart block allows, is placed again on its node, after a wait that grows
// with each try (structs.SystemJobReschedulePolicy). The client tells the failure, and the
// evaluation of it makes the one that waits.

// isRetryOf returns whether a new allocation in the place of alloc is a further try of the
// same work: it failed, and nobody stopped it, nor has the job changed since.
func (s *SystemScheduler) isRetryOf(alloc *structs.Allocation) bool {
	return s.job.Type == structs.JobTypeSystem && alloc.Job != nil && alloc.ClientStatus == structs.AllocClientStatusFailed &&
		alloc.DesiredStatus == structs.AllocDesiredStatusRun && alloc.Job.JobModifyIndex == s.job.JobModifyIndex
}

// splitRetries takes the placements out of place whose time has not come yet.
func (s *SystemScheduler) splitRetries(place []allocTuple, now time.Time) (due, later []allocTuple) {
	for _, tuple := range place {
		if s.isRetryOf(tuple.Alloc) && !s.retriesAtOnce(tuple.Alloc.NodeID) {
			if at, ok := tuple.Alloc.NextRescheduleTime(); ok && at.After(now) {
				later = append(later, tuple)
				continue
			}
		}
		due = append(due, tuple)
	}
	return due, later
}

// retriesAtOnce returns whether the evaluation does not wait on a node: an operator asked for
// it (job run, job eval), or the node has changed, which may have been the cause.
func (s *SystemScheduler) retriesAtOnce(nodeID string) bool {
	return s.eval.TriggeredBy == structs.EvalTriggerJobRegister ||
		s.eval.TriggeredBy == structs.EvalTriggerNodeUpdate && s.eval.NodeID == nodeID
}

// waitForRetries makes sure that an evaluation runs when the time of each allocation has
// come. The allocation names it. The broker may have cancelled the one it has.
func (s *SystemScheduler) waitForRetries(later []allocTuple) error {
	var times []*delayedRescheduleInfo
	for _, tuple := range later {
		alloc := tuple.Alloc
		if alloc.FollowupEvalID != "" && alloc.FollowupEvalID != s.eval.ID {
			eval, err := s.state.EvalByID(nil, alloc.FollowupEvalID)
			if err != nil {
				return fmt.Errorf("failed to get the follow-up evaluation of allocation %q: %w", alloc.ID, err)
			}
			if eval != nil && !eval.TerminalStatus() {
				continue
			}
		}
		at, _ := alloc.NextRescheduleTime()
		times = append(times, &delayedRescheduleInfo{allocID: alloc.ID, alloc: alloc, rescheduleTime: at})
	}

	evals, evalOf := waitingEvals(s.job, s.eval.Priority, structs.EvalTriggerRetryFailedAlloc, reschedulingFollowupEvalDesc, times)
	s.followUpEvals = append(s.followUpEvals, evals...)
	for _, info := range times {
		alloc := info.alloc.CopySkipJob()
		alloc.FollowupEvalID = evalOf[info.allocID].ID
		s.plan.AppendAlloc(alloc, nil)
	}
	return nil
}
