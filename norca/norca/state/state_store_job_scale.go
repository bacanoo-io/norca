// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// ScaleJob sets the count of one task group of the stored job. It is what
// scaling does to a job (Job.Scale: the scale API, norca job scale, the
// autoscaler), as opposed to registering a new version of it:
//
//   - the version of the job and its JobModifyIndex are kept, so the
//     allocations that run are not updated, the version stays the stable one
//     it was, its submission stays with it, and scaling does not use up the
//     tracked versions of the job;
//   - no deployment is started by the change (the scheduler starts none for
//     allocations added to a version that already runs), and a deployment
//     of the version stays what it was the rollout of. What scaling adds to
//     the group is recorded on it (DeploymentState.ScaleAdded), in the same
//     transaction: those allocations are not its work
//     (scheduler/reconcile_scale.go).
//
// The count is set on the job that is stored when the request is applied,
// whatever version that is, not on the copy the request was made from: a
// new version registered in between keeps its definition. Nothing is done,
// and nil is returned, when the job or the group is gone.
func (s *StateStore) ScaleJob(msgType structs.MessageType, index uint64, namespace, jobID, group string,
	count int, submitTime int64) (*structs.Job, error) {
	return s.ScaleJobWithEval(msgType, index, namespace, jobID, group, count, submitTime, nil, nil)
}

// ScaleJobWithEval is ScaleJob that also writes the evaluation and the scaling
// event of the scaling, in the same transaction (review finding ASC-9): a
// scaling is one Raft message, the count, its evaluation and its event are
// written together or not at all. Neither is written when the job or the
// group is gone.
func (s *StateStore) ScaleJobWithEval(msgType structs.MessageType, index uint64, namespace, jobID, group string,
	count int, submitTime int64, eval *structs.Evaluation, event *structs.ScalingEventRequest) (*structs.Job, error) {

	txn := s.db.WriteTxnMsgT(msgType, index)
	defer txn.Abort()

	raw, err := txn.First("jobs", "id", namespace, jobID)
	if err != nil {
		return nil, fmt.Errorf("job lookup failed: %v", err)
	}
	if raw == nil {
		return nil, nil
	}
	job := raw.(*structs.Job).Copy()
	tg := job.LookupTaskGroup(group)
	if tg == nil {
		return nil, nil
	}
	delta := count - tg.Count
	tg.Count = count
	job.SubmitTime = submitTime

	if err := s.upsertJobImpl(index, nil, job, true, false, txn); err != nil {
		return nil, err
	}
	if err := s.recordScaleAdded(index, job, group, delta, txn); err != nil {
		return nil, err
	}
	if eval != nil {
		eval.JobModifyIndex = index
		if err := s.nestedUpsertEval(txn, index, eval); err != nil {
			return nil, err
		}
	}
	if event != nil {
		if err := s.upsertScalingEventImpl(index, event, txn); err != nil {
			return nil, err
		}
	}
	if err := txn.Commit(); err != nil {
		return nil, err
	}
	return job, nil
}

// recordScaleAdded records a change of a group's count by scaling on the
// deployment of the job's version, while that is the deployment of the
// group: running, paused, pending or failed. A deployment that succeeded or
// was cancelled is over, and is left alone. A scale down takes away what a
// scale up added first, and then from the work of the deployment: it does not
// wait for more allocations than the group has left without the added ones.
func (s *StateStore) recordScaleAdded(index uint64, job *structs.Job, group string, delta int, txn *txn) error {
	if delta == 0 {
		return nil
	}
	iter, err := txn.Get("deployment", "job", job.Namespace, job.ID)
	if err != nil {
		return fmt.Errorf("deployment lookup failed: %v", err)
	}
	var latest *structs.Deployment
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		if d := raw.(*structs.Deployment); latest == nil || latest.CreateIndex < d.CreateIndex {
			latest = d
		}
	}
	if latest == nil || latest.JobCreateIndex != job.CreateIndex || latest.JobVersion != job.Version {
		return nil
	}
	isOver := latest.Status == structs.DeploymentStatusSuccessful || latest.Status == structs.DeploymentStatusCancelled
	dstate, ok := latest.TaskGroups[group]
	if isOver || !ok {
		return nil
	}
	added := max(dstate.ScaleAdded+delta, 0)
	total := min(dstate.DesiredTotal, job.LookupTaskGroup(group).Count-added)
	if added == dstate.ScaleAdded && total == dstate.DesiredTotal {
		return nil
	}

	d := latest.Copy()
	d.TaskGroups[group].ScaleAdded = added
	d.TaskGroups[group].DesiredTotal = total
	return s.upsertDeploymentImpl(index, d, txn)
}
