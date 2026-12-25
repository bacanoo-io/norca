// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"time"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A plan that places an allocation for another one is made on a snapshot, and the report
// that the other one did its work can be stored before the plan or after it. Neither knows
// of the other when it is made. So each looks at the state when it is stored itself: the
// later one sees both, and makes the evaluation that stops the allocation that would do the
// work again. It is not made when the leader fails in between; the next evaluation of the
// job stops the allocation then.

// evalWorkDoneBeforePlan makes an evaluation when the applied plan of a batch job placed an
// allocation for one that did its work before the plan was applied. It makes one too when the
// plan stopped an allocation and placed none for it, since the work might have been
// interrupted, but it was not: the client had never started it, or it failed by itself.
func (s *Server) evalWorkDoneBeforePlan(planned *structs.Job, result *structs.PlanResult) {
	if planned == nil || planned.Type != structs.JobTypeBatch {
		return
	}
	job, err := s.State().JobByID(nil, planned.Namespace, planned.ID)
	if err != nil || job == nil {
		return
	}
	for _, placed := range result.NodeAllocation {
		for _, alloc := range placed {
			if alloc.PreviousAllocation == "" {
				continue
			}
			if previous, err := s.State().AllocByID(nil, alloc.PreviousAllocation); err == nil && previous != nil && previous.DidWork(job) {
				s.evalWorkDone(job)
				return
			}
		}
	}
	for _, stopped := range result.NodeUpdate {
		for _, stop := range stopped {
			if alloc, err := s.State().AllocByID(nil, stop.ID); err == nil && alloc != nil && alloc.StoppedStillDue(job) {
				s.evalWorkDone(job)
				return
			}
		}
	}
}

// notDone returns the updates about the end of an allocation whose work the state does not
// know as done, or as still due, yet.
func (s *Server) notDone(updates []*structs.Allocation) []*structs.Allocation {
	var open []*structs.Allocation
	for _, update := range updates {
		if update.ClientStatus != structs.AllocClientStatusComplete && update.ClientStatus != structs.AllocClientStatusFailed {
			continue
		}
		if alloc, job := s.allocAndJob(update.ID); job != nil && job.Type == structs.JobTypeBatch &&
			!alloc.DidWork(job) && !alloc.StoppedStillDue(job) {
			open = append(open, update)
		}
	}
	return open
}

// evalWorkDoneAfterPlan makes an evaluation for each job that has none in evaluated, and of
// which one of the stored updates did its work while a plan stopped it, or while a plan took
// it for disconnected and placed another allocation for it, or told that the work is
// still due while a plan stopped it.
func (s *Server) evalWorkDoneAfterPlan(updates []*structs.Allocation, evaluated map[structs.NamespacedID]struct{}) {
	for _, update := range updates {
		alloc, job := s.allocAndJob(update.ID)
		if job == nil {
			continue
		}
		replaced := alloc.ServerTerminalStatus() || alloc.NextAllocation != ""
		if !(replaced && alloc.DidWork(job)) && !alloc.StoppedStillDue(job) {
			continue
		}
		if _, ok := evaluated[job.NamespacedID()]; !ok {
			evaluated[job.NamespacedID()] = struct{}{}
			s.evalWorkDone(job)
		}
	}
}

// allocAndJob returns the stored allocation and its job; the job is nil when one is missing.
func (s *Server) allocAndJob(id string) (*structs.Allocation, *structs.Job) {
	alloc, err := s.State().AllocByID(nil, id)
	if err != nil || alloc == nil {
		return nil, nil
	}
	job, err := s.State().JobByID(nil, alloc.Namespace, alloc.JobID)
	if err != nil {
		return nil, nil
	}
	return alloc, job
}

// evalWorkDone makes an evaluation of the job.
func (s *Server) evalWorkDone(job *structs.Job) {
	now := time.Now().UTC().UnixNano()
	eval := &structs.Evaluation{
		ID:          uuid.Generate(),
		Namespace:   job.Namespace,
		TriggeredBy: structs.EvalTriggerAllocStop,
		JobID:       job.ID,
		Type:        job.Type,
		Priority:    job.Priority,
		Status:      structs.EvalStatusPending,
		CreateTime:  now,
		ModifyTime:  now,
	}
	req := &structs.EvalUpdateRequest{
		Evals:        []*structs.Evaluation{eval},
		WriteRequest: structs.WriteRequest{Region: s.config.Region},
	}
	if _, _, err := s.raftApply(structs.EvalUpdateRequestType, req); err != nil {
		s.logger.Error("failed to create the evaluation for finished work", "job_id", job.ID, "namespace", job.Namespace, "error", err)
	}
}
