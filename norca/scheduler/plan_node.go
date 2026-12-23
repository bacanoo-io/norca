// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// CheckChangedNode returns whether the node may still have the new allocations of the plan,
// and why not otherwise. The scheduler checked the node of its snapshot. The plan applier
// calls this for a node that changed since, with the node as it is now. These are the
// checks of the scheduler that look at the node alone; its resources, its devices and its
// volumes the plan applier checks for each plan.
func CheckChangedNode(state State, plan *structs.Plan, node *structs.Node) (bool, string) {
	ctx := NewEvalContext(nil, state, plan, log.NewNullLogger())
	type group struct {
		job  *structs.Job
		name string
	}
	checked := make(map[group]bool)
	for _, alloc := range plan.NodeAllocation[node.ID] {
		if alloc.CreateIndex != 0 || alloc.TerminalStatus() {
			continue // it is on the node already
		}
		job := alloc.Job
		if job == nil {
			job = plan.Job
		}
		if job == nil {
			continue
		}
		tg := job.LookupTaskGroup(alloc.TaskGroup)
		if tg == nil {
			continue
		}

		if !node.IsInPool(job.NodePool) || !node.IsInAnyDC(job.Datacenters) {
			return false, "the node is in another node pool or datacenter now"
		}
		// A host volume can have the number of the allocation in its name
		volumes := NewHostVolumeChecker(ctx)
		volumes.SetVolumes(alloc.Name, tg.Volumes)
		if !volumes.Feasible(node) {
			return false, FilterConstraintHostVolumes
		}

		// Allocations of one group of a version of a job are alike
		if key := (group{job, tg.Name}); checked[key] {
			continue
		} else {
			checked[key] = true
		}
		constraints := taskGroupConstraints(tg)
		if !NewConstraintChecker(ctx, job.Constraints).Feasible(node) ||
			!NewConstraintChecker(ctx, constraints.constraints).Feasible(node) {
			return false, "the node does not satisfy a constraint any more"
		}
		if !NewDriverChecker(ctx, constraints.drivers).Feasible(node) {
			return false, FilterConstraintDrivers
		}
		if len(tg.Networks) > 0 {
			network := NewNetworkChecker(ctx)
			network.SetNetwork(tg.Networks[0])
			if !network.Feasible(node) {
				return false, "the node has not the network of the group any more"
			}
		}
	}
	return true, ""
}
