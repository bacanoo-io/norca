// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// migrateTransition returns the desired transition the drain of node writes
// for alloc: always Migrate, and for a drain of the rebalancer whose hint
// rule applies (structs.RebalanceHintApplies) the datacenter of the node, so
// the replacement stays in it. current is the current version of the job,
// nil for a purged job. It never sets MigrateNode.
func migrateTransition(node *structs.Node, alloc *structs.Allocation, current *structs.Job) *structs.DesiredTransition {
	transition := &structs.DesiredTransition{Migrate: pointer.Of(true)}

	scope := node.RebalanceDrainScope()
	if scope != "" && structs.RebalanceHintApplies(scope, alloc.RebalanceNarrowed(current)) {
		transition.MigrateDatacenter = pointer.Of(node.Datacenter)
	}

	return transition
}

// hintLookups holds the nodes and the current jobs one call of drainAllocs
// looked up, so each is read once. A nil node is a node that is gone or
// whose lookup failed; a nil job is a purged job.
type hintLookups struct {
	nodes map[string]*structs.Node
	jobs  map[structs.NamespacedID]*structs.Job
}

// allocTransition returns the transition drainAllocs writes for alloc. The
// hint never blocks or delays a drain: a nil store, a failed lookup or a
// gone node give the bare Migrate.
func (n *NodeDrainer) allocTransition(store *state.StateStore, lookups *hintLookups, alloc *structs.Allocation) *structs.DesiredTransition {
	bare := &structs.DesiredTransition{Migrate: pointer.Of(true)}
	if store == nil {
		return bare
	}

	node, ok := lookups.nodes[alloc.NodeID]
	if !ok {
		var err error
		node, err = store.NodeByID(nil, alloc.NodeID)
		switch {
		case err != nil:
			n.logger.Debug("failed to look up the node of a migrating alloc, migrating without a placement hint",
				"node_id", alloc.NodeID, "error", err)
			node = nil
		case node == nil:
			n.logger.Debug("the node of a migrating alloc is gone, migrating without a placement hint",
				"node_id", alloc.NodeID)
		}
		lookups.nodes[alloc.NodeID] = node
	}
	if node == nil {
		return bare
	}

	// Only a drain of the rebalancer reads the current job.
	if node.RebalanceDrainScope() == "" {
		return bare
	}

	jobID := alloc.JobNamespacedID()
	current, ok := lookups.jobs[jobID]
	if !ok {
		var err error
		current, err = store.JobByID(nil, alloc.Namespace, alloc.JobID)
		if err != nil {
			n.logger.Debug("failed to look up the job of a migrating alloc, migrating without a placement hint",
				"alloc_id", alloc.ID, "job_id", alloc.JobID, "namespace", alloc.Namespace, "error", err)
			return bare
		}
		lookups.jobs[jobID] = current
	}

	return migrateTransition(node, alloc, current)
}
