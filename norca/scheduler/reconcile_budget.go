// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import "github.com/bacanoo-io/norca/norca/norca/structs"

// The disruption budget and the steps of a deployment (Norca). A deployment is limited
// by max_parallel, not by the disruption budget. But max_parallel knows nothing of the
// allocations that a drain, an eviction or a move takes down at the same time, and the
// two together would go below the budget. So while one of these is under way for the
// group, a step stops only as many healthy allocations as the budget can spare.
//
// It never stops a deployment for good:
//
//   - the allocations of an older version that are not healthy go first, and the budget
//     does not count them;
//   - what is under way ends. A marked allocation is stopped by the plan that is made,
//     and its replacement gets a health at the latest at its healthy_deadline. That
//     starts an evaluation: by the deployment watcher, or for a replacement outside the
//     deployment by the update of the client (Node.UpdateAlloc);
//   - a replacement that finds no node is not waited for. Its place takes one of
//     max_parallel, as any other empty place.

// updatesInBudget returns those of destructive, the allocations that wait for an update,
// that the disruption budget of the group allows to stop now, in the order to take them.
// These are all when the group has no budget or none of its allocations moves. all are
// the allocations of the group, untainted those of them that stay, and migrate those
// that the plan moves.
func (a *allocReconciler) updatesInBudget(group *structs.TaskGroup, all, untainted, migrate, destructive allocSet) []*structs.Allocation {
	updates := destructive.nameOrder()
	if group.Disruption == nil || group.Update.IsEmpty() {
		return updates
	}
	present := untainted.difference(a.unknown(untainted))
	if len(migrate) == 0 && !present.hasMoving(all) {
		return updates
	}

	spare := -group.Disruption.RequiredHealthy(group.Count)
	for _, alloc := range present {
		if alloc.HealthyForDisruption() {
			spare++
		}
	}
	var allowed, healthy []*structs.Allocation
	for _, alloc := range updates {
		if present[alloc.ID] != nil && alloc.HealthyForDisruption() {
			healthy = append(healthy, alloc)
		} else {
			allowed = append(allowed, alloc)
		}
	}
	return append(allowed, healthy[:min(len(healthy), max(0, spare))]...)
}

// hasMoving returns whether one of the allocations replaces one that was marked to
// migrate, and is not known to be healthy or unhealthy yet. all are the allocations of
// the group, also those that were stopped.
func (a allocSet) hasMoving(all allocSet) bool {
	for _, alloc := range a {
		if alloc.TerminalStatus() || alloc.DeploymentStatus.HasHealth() {
			continue
		}
		if previous := all[alloc.PreviousAllocation]; previous != nil && previous.DesiredTransition.ShouldMigrate() {
			return true
		}
	}
	return false
}
