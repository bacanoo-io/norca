// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	memdb "github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// deletionEventFromChange returns the event of a deleted evaluation, allocation or
// deployment. The garbage collection deletes thousands of them with one entry of the log,
// and the event buffer keeps the events of many entries: the payload of an evaluation and
// of an allocation has only what tells which one is gone, not all that it was. There are
// few deployments, and they are small.
func deletionEventFromChange(change memdb.Change) (structs.Event, bool) {
	switch before := change.Before.(type) {
	case *structs.Evaluation:
		return structs.Event{
			Topic:      structs.TopicEvaluation,
			Type:       structs.TypeEvalDeleted,
			Key:        before.ID,
			FilterKeys: []string{before.JobID, before.DeploymentID},
			Namespace:  before.Namespace,
			Payload: &structs.EvaluationDeletedEvent{Evaluation: structs.DeletedEvaluation{
				ID: before.ID, Namespace: before.Namespace, JobID: before.JobID,
				DeploymentID: before.DeploymentID, TriggeredBy: before.TriggeredBy, Status: before.Status,
				CreateIndex: before.CreateIndex, ModifyIndex: before.ModifyIndex,
			}},
		}, true
	case *structs.Allocation:
		return structs.Event{
			Topic:      structs.TopicAllocation,
			Type:       structs.TypeAllocationDeleted,
			Key:        before.ID,
			FilterKeys: []string{before.JobID, before.DeploymentID},
			Namespace:  before.Namespace,
			Payload: &structs.AllocationDeletedEvent{Allocation: structs.DeletedAllocation{
				ID: before.ID, Namespace: before.Namespace, Name: before.Name, JobID: before.JobID,
				TaskGroup: before.TaskGroup, EvalID: before.EvalID, DeploymentID: before.DeploymentID,
				NodeID: before.NodeID, DesiredStatus: before.DesiredStatus, ClientStatus: before.ClientStatus,
				CreateIndex: before.CreateIndex, ModifyIndex: before.ModifyIndex,
			}},
		}, true
	case *structs.Deployment:
		return structs.Event{
			Topic:      structs.TopicDeployment,
			Type:       structs.TypeDeploymentDeleted,
			Key:        before.ID,
			FilterKeys: []string{before.JobID},
			Namespace:  before.Namespace,
			Payload:    &structs.DeploymentEvent{Deployment: before},
		}, true
	}
	return structs.Event{}, false
}
