// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"slices"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// NodeEnforcesPolicies returns a function that says whether a node can enforce the network policies
// that the task group requires. Each new node of the same kind has the same answer.
func NodeEnforcesPolicies(state State, job *structs.Job, tg *structs.TaskGroup) func(node *structs.Node) bool {
	checker := NewNetworkPolicyChecker(NewEvalContext(nil, state, nil, log.NewNullLogger()))
	checker.SetJob(job)
	checker.SetTaskGroup(tg)
	return checker.Feasible
}

// NodeKindMeets returns whether a new node of the same kind as the node could pass the
// constraints of the task group, those of its job and its tasks included. A constraint
// on what differs from node to node (its name, a unique attribute) says nothing about a
// new one: it is left out, and isKnown is false.
func NodeKindMeets(node *structs.Node, job *structs.Job, tg *structs.TaskGroup) (meets, isKnown bool) {
	all := slices.Concat(job.Constraints, taskGroupConstraints(tg).constraints)
	escaped := structs.EscapedConstraints(all)
	kind := slices.DeleteFunc(all, func(c *structs.Constraint) bool { return slices.Contains(escaped, c) })
	checker := NewConstraintChecker(NewEvalContext(nil, nil, nil, log.NewNullLogger()), kind)
	return checker.Feasible(node), len(escaped) == 0
}
