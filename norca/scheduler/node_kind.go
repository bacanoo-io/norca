// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"
	"strings"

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
// constraints of the task group, those of its job and its tasks included. What a client
// measures is about the same on a new one. What node scaling gives to one machine (its name,
// say) no other one gets. A constraint on what is unique to a node says nothing about a new
// one: it is left out, and isKnown is false.
func NodeKindMeets(node *structs.Node, job *structs.Job, tg *structs.TaskGroup) (meets, isKnown bool) {
	constraints, isPossible, isKnown := constraintsOfNewNode(job, tg)
	return isPossible && newKindChecker(constraints).Feasible(node), isKnown
}

// NodeKind has nodes of one computed class that are alike in all that a new node of their kind
// has too. They differ only in what is not part of the class.
type NodeKind struct {
	Nodes []*structs.Node

	// answers has whether a node meets the constraints on what is not part of the class,
	// by their text. A group can have thousands of nodes, and many jobs ask for the same.
	answers map[string]bool
}

// Meets returns whether a new node of the kind could pass the constraints of the task group, as
// one of the nodes does. One node answers for all of them, except for a constraint on what is
// not part of the class. The nodes must not change between two calls.
func (k *NodeKind) Meets(job *structs.Job, tg *structs.TaskGroup) bool {
	constraints, isPossible, _ := constraintsOfNewNode(job, tg)
	if !isPossible || len(k.Nodes) == 0 {
		return false
	}
	differing := structs.EscapedConstraints(constraints)
	common := slices.DeleteFunc(constraints, func(c *structs.Constraint) bool { return slices.Contains(differing, c) })
	if !newKindChecker(common).Feasible(k.Nodes[0]) {
		return false
	}
	if len(differing) == 0 {
		return true
	}
	var key []byte
	for _, c := range differing {
		key = fmt.Appendf(key, "%q %q %q\n", c.LTarget, c.Operand, c.RTarget)
	}
	answer, known := k.answers[string(key)]
	if !known {
		answer = k.hasNodeFor(differing)
		if k.answers == nil {
			k.answers = map[string]bool{}
		}
		k.answers[string(key)] = answer
	}
	return answer
}

func (k *NodeKind) hasNodeFor(constraints []*structs.Constraint) bool {
	checker := newKindChecker(nil)
	return slices.ContainsFunc(k.Nodes, func(node *structs.Node) bool {
		// Without the record of each node that is refused
		return !slices.ContainsFunc(constraints, func(c *structs.Constraint) bool { return !checker.meetsConstraint(c, node) })
	})
}

func newKindChecker(constraints []*structs.Constraint) *ConstraintChecker {
	return NewConstraintChecker(NewEvalContext(nil, nil, nil, log.NewNullLogger()), constraints)
}

// constraintsOfNewNode returns the constraints of the task group that a node of a kind answers
// for a new one. isPossible is false if there is one that no new node passes, and isKnown is
// false if one was left out as nothing tells whether a new node passes it.
func constraintsOfNewNode(job *structs.Job, tg *structs.TaskGroup) (constraints []*structs.Constraint, isPossible, isKnown bool) {
	isPossible, isKnown = true, true
	for _, c := range slices.Concat(job.Constraints, taskGroupConstraints(tg).constraints) {
		switch max(structs.TargetScope(c.LTarget), structs.TargetScope(c.RTarget)) {
		case structs.NodeValueUnique, structs.NodeValueName:
			isKnown = false
			continue
		case structs.NodeValueOfMachine:
			if !asksForOwnValue(c) {
				break
			}
			switch c.Operand {
			case "=", "==", "is":
				isPossible = false
				continue
			case "!=", "not":
				continue
			}
		}
		constraints = append(constraints, c)
	}
	return constraints, isPossible, isKnown
}

// NamesNode returns whether the constraint asks for one of the nodes that it names, by a
// value that no new node has. A key of the unique namespace alone does not say so: many nodes
// can have the same value there, and a new one too.
func NamesNode(c *structs.Constraint) bool {
	switch c.Operand {
	case "=", "==", "is", structs.ConstraintSetContains, structs.ConstraintSetContainsAll, structs.ConstraintSetContainsAny:
		return asksForOwnValue(c)
	}
	return false
}

// NamesOneNode returns whether the constraint asks for a single node, by its name. Node scaling
// numbers its machines, so a list of names can have the one of a machine that is still to come.
func NamesOneNode(c *structs.Constraint) bool {
	switch c.Operand {
	case structs.ConstraintSetContains, structs.ConstraintSetContainsAll, structs.ConstraintSetContainsAny:
		return NamesNode(c) && !strings.Contains(c.LTarget+c.RTarget, ",")
	}
	return NamesNode(c)
}

// asksForOwnValue returns whether the constraint compares a name of a node, or a value that
// node scaling gave to one machine, with a literal, and not with another value of the same node.
func asksForOwnValue(c *structs.Constraint) bool {
	isOwn := func(target, other string) bool {
		if strings.Contains(other, "${") {
			return false
		}
		scope := structs.TargetScope(target)
		return scope == structs.NodeValueOfMachine || scope == structs.NodeValueName
	}
	return isOwn(c.LTarget, c.RTarget) || isOwn(c.RTarget, c.LTarget)
}
