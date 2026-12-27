// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"slices"
	"strings"
)

// workingUnit is a unit with copies of its nodes, on which the simulated drains
// put their moves. One is made for all candidates of a unit: with a copy for each
// candidate the time and the memory of a pass grew with the square of the nodes.
type workingUnit struct {
	*Unit

	// targets are the copies, sorted by node ID.
	targets []*Node

	// largest and before are the LargestFree and the Fragmentation of the unit.
	largest Resources
	before  Frag

	// changed are the nodes with moves on them, with what they used before.
	changed []nodeBefore

	// compared counts the targets looked at without scheduler checks, for
	// Budget.
	compared int
}

// nodeBefore is a copy with what it used before.
type nodeBefore struct {
	node *Node
	used Resources
}

func newWorkingUnit(u *Unit) *workingUnit {
	copies := make([]Node, len(u.Nodes))
	w := &workingUnit{
		Unit: u, targets: make([]*Node, len(copies)),
		largest: LargestFree(u.Nodes), before: Fragmentation(u.Nodes),
	}
	for i, n := range u.Nodes {
		copies[i] = *n
		w.targets[i] = &copies[i]
	}
	slices.SortFunc(w.targets, func(a, b *Node) int { return strings.Compare(a.ID, b.ID) })
	return w
}

// target returns the copy of the node, nil when it is not in the unit.
func (w *workingUnit) target(nodeID string) *Node {
	i, ok := slices.BinarySearchFunc(w.targets, nodeID, func(n *Node, id string) int { return strings.Compare(n.ID, id) })
	if !ok {
		return nil
	}
	return w.targets[i]
}

// use sets what a copy uses, until reset.
func (w *workingUnit) use(n *Node, used Resources) {
	w.changed = append(w.changed, nodeBefore{n, n.Used})
	n.Used = used
}

// reset takes the moves off the copies again.
func (w *workingUnit) reset() {
	for _, c := range slices.Backward(w.changed) {
		c.node.Used = c.used
	}
	w.changed = w.changed[:0]
}
