// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

const (
	// RebalanceScopeDatacenter narrows the replacements of a group to the
	// datacenter of the drained node.
	RebalanceScopeDatacenter = "datacenter"

	// RebalanceScopeRegion lets the replacements go anywhere in the region.
	RebalanceScopeRegion = "region"
)

// RebalancerAccessorID is the identity the rebalancer acts as.
const RebalancerAccessorID = "rebalancer"

// NodeMetaRebalanceProtect is the node meta key that keeps the rebalancer
// from draining a node ("true").
const NodeMetaRebalanceProtect = "norca.rebalance.protect"

// The keys of the meta of a drain the rebalancer starts.
const (
	DrainMetaRebalance              = "norca.rebalance"
	DrainMetaRebalanceReason        = "norca.rebalance.reason"
	DrainMetaRebalanceFragmentation = "norca.rebalance.fragmentation"
	DrainMetaRebalanceScope         = "norca.rebalance.scope"
	DrainMetaRebalanceCancelReason  = "norca.rebalance.cancel_reason"
)

// AllowsRebalance returns whether the group opted in to the rebalancer.
func (tg *TaskGroup) AllowsRebalance() bool {
	return tg != nil && tg.Migrate != nil && tg.Migrate.Rebalance
}

// RebalanceNarrowed returns whether the group narrows the scope of the
// rebalancer to the datacenter.
func (tg *TaskGroup) RebalanceNarrowed() bool {
	return tg != nil && tg.Migrate != nil && tg.Migrate.RebalanceScope == RebalanceScopeDatacenter
}

// AllowsRebalance returns whether j is a service job and its group allows
// rebalancing. It is false for a nil job or a missing group.
func (j *Job) AllowsRebalance(group string) bool {
	if j == nil || j.Type != JobTypeService {
		return false
	}

	return j.LookupTaskGroup(group).AllowsRebalance()
}

// RebalanceNarrowed returns whether the group of j narrows the scope. It is
// false for a nil job or a missing group.
func (j *Job) RebalanceNarrowed(group string) bool {
	if j == nil {
		return false
	}

	return j.LookupTaskGroup(group).RebalanceNarrowed()
}

// AllowsRebalance returns whether the version of the job the allocation runs
// allows rebalancing.
func (a *Allocation) AllowsRebalance() bool {
	return a.Job.AllowsRebalance(a.TaskGroup)
}

// RebalanceNarrowed returns whether the version the allocation runs or the
// current version of the job narrows the scope. current may be nil.
func (a *Allocation) RebalanceNarrowed(current *Job) bool {
	return a.Job.RebalanceNarrowed(a.TaskGroup) || current.RebalanceNarrowed(a.TaskGroup)
}

// RebalanceHintApplies is the one definition of the placement hint rule: the
// hint applies when the scope of the rebalancer is the datacenter, or when
// the job narrows it.
func RebalanceHintApplies(scope string, narrowed bool) bool {
	return scope == RebalanceScopeDatacenter || narrowed
}

// MigrateHint returns the datacenter and the node of the placement hint, ""
// for a nil pointer.
func (d *DesiredTransition) MigrateHint() (datacenter, node string) {
	if d == nil {
		return "", ""
	}

	if d.MigrateDatacenter != nil {
		datacenter = *d.MigrateDatacenter
	}

	if d.MigrateNode != nil {
		node = *d.MigrateNode
	}

	return datacenter, node
}
