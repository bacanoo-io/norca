// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// replaceInTheWay stops allocations of older versions whose new one has no place only
// because others of older versions are there: none of them would ever go for the others. It
// takes the answers for all nodes and the updates that max_parallel holds back, and returns
// both as they are then.
//
// It asks one question: does the new allocation fit when all that the update replaces are
// gone? One whose own new version has no room stays, so it is not gone for the others.
// Neither is one that no update replaces now, on a node that is not eligible or whose client
// is away.
//
// What is in the way can be on the same node, as a port or the CPU of another group. The
// answer lies on other nodes for a separate rule with a wider scope than the node, for the
// quota of the namespace, and for the claims of a CSI volume.
//
// Each stop uses a place of max_parallel, also when the new allocation has to wait for more
// of them. The last one that is needed makes room, so the new version starts there.
func (s *SystemScheduler) replaceInTheWay(selected []selection, held []allocTuple, limits updateLimits) ([]selection, []allocTuple) {
	var refused []*selection
	for i := range selected {
		if selected[i].maybeOlder {
			refused = append(refused, &selected[i])
		}
	}
	if len(refused) == 0 {
		return selected, held
	}
	without := s.withoutOlder(refused, held)

	for _, sel := range refused {
		if !without.isGone(sel.Alloc) {
			continue
		}
		if !limits.take(sel.TaskGroup.Name) {
			sel.held = true
			held = append(held, sel.allocTuple)
			continue
		}
		s.stopForUpdate(sel.allocTuple)
		s.selectAgain(sel)
		if sel.option != nil {
			without.place(sel.option, s.plan)
		} else if sel.waits {
			if without.fits(sel.allocTuple, sel.node) {
				sel.stopped = true
				continue
			}
			// What was placed in the meantime is in the way now
			s.plan.WithdrawStoppedAlloc(sel.Alloc, allocUpdating)
			without.stays(sel.Alloc)
			limits.giveBack(sel.TaskGroup.Name)
		}
	}
	// Those that were stopped later may have made room
	for _, sel := range refused {
		if sel.stopped {
			s.selectAgain(sel)
		}
	}
	return slices.DeleteFunc(selected, func(sel selection) bool { return sel.held }), held
}

// selectAgain asks the stack once more for an allocation that had no place.
func (s *SystemScheduler) selectAgain(sel *selection) {
	s.stack.SetNodes([]*structs.Node{sel.node})
	answer := s.selectOn(sel.node, sel.allocTuple)
	sel.option, sel.metrics, sel.refusedForNow, sel.waits = answer.option, answer.metrics, answer.refusedForNow, answer.waits
}

// withoutOlder is the cluster as it is when the allocations are gone that the update
// replaces: a plan and a stack that only answer a question.
type withoutOlder struct {
	plan  *structs.Plan
	ctx   *EvalContext
	stack *SystemStack

	refusedClasses classesRefusedForNow

	// gone are the IDs of the allocations that are to go.
	gone map[string]struct{}

	// asked are the groups that the stack was asked for since the last change of the plan.
	asked map[string]struct{}

	// changed says that something was placed, or stays, since all that are gone were found
	// to have a place for their new version.
	changed bool
}

// withoutOlder finds which allocations can go: the new version of each has a place when all
// of them are gone. One that stays may be in the way of others, so it asks until the answer
// is the same for all.
func (s *SystemScheduler) withoutOlder(refused []*selection, held []allocTuple) *withoutOlder {
	plan := s.plan.Fork()
	ctx := NewEvalContext(nil, s.state, plan, s.logger)
	w := &withoutOlder{plan: plan, ctx: ctx, stack: NewSystemStack(s.sysbatch, ctx),
		refusedClasses: make(classesRefusedForNow), gone: make(map[string]struct{}), asked: make(map[string]struct{})}
	s.setJob(w.stack, s.job)

	type update struct {
		allocTuple
		node *structs.Node
	}
	nodes := make(map[string]*structs.Node, len(s.nodes))
	for _, node := range s.nodes {
		nodes[node.ID] = node
	}
	updates := make([]update, 0, len(refused)+len(held))
	add := func(tuple allocTuple) {
		if !tuple.Alloc.TerminalStatus() {
			updates = append(updates, update{tuple, nodes[tuple.Alloc.NodeID]})
			plan.AppendStoppedAlloc(tuple.Alloc, allocUpdating, "", "")
			w.gone[tuple.Alloc.ID] = struct{}{}
		}
	}
	for _, sel := range refused {
		add(sel.allocTuple)
	}
	for _, tuple := range held {
		add(tuple)
	}

	// The refused ones come first: when none of them can go, the others do not matter
	w.changed = true
	for asked := len(refused); w.changed && asked > 0; {
		w.changed = false
		first, left := asked, updates[:0]
		for i, u := range updates {
			if asked == 0 {
				break
			}
			if w.answers(u.allocTuple, u.node) {
				left = append(left, u)
				continue
			}
			w.stays(u.Alloc)
			if i < first {
				asked--
			}
		}
		updates = left
	}
	w.changed = false
	return w
}

func (w *withoutOlder) isGone(alloc *structs.Allocation) bool {
	_, ok := w.gone[alloc.ID]
	return ok
}

// fits returns whether the new allocation of one that is gone has a place on its node.
func (w *withoutOlder) fits(tuple allocTuple, node *structs.Node) bool {
	return !w.changed || w.answers(tuple, node)
}

// answers asks the stack for fits. An allocation whose node the constraints leave out needs
// no place.
func (w *withoutOlder) answers(tuple allocTuple, node *structs.Node) bool {
	w.stack.SetNodes([]*structs.Node{node})
	group := tuple.TaskGroup.Name
	_, asked := w.asked[group]
	w.asked[group] = struct{}{}
	if w.stack.Select(tuple.TaskGroup, &SelectOptions{AllocName: tuple.Name, SamePlan: asked}) != nil {
		return true
	}
	metrics := w.ctx.Metrics()
	return metrics.NodesFiltered > 0 && !w.refusedClasses.forNow(metrics, group, node)
}

// stays takes back that the allocation goes.
func (w *withoutOlder) stays(alloc *structs.Allocation) {
	delete(w.gone, alloc.ID)
	w.plan.WithdrawStoppedAlloc(alloc, allocUpdating)
	w.planChanged()
}

// place adds the last allocation that the plan has on the node, with what it preempts.
func (w *withoutOlder) place(option *RankedNode, plan *structs.Plan) {
	onNode := plan.NodeAllocation[option.Node.ID]
	alloc := onNode[len(onNode)-1]
	for _, stop := range option.PreemptedAllocs {
		w.plan.AppendPreemptedAlloc(stop, alloc.ID)
	}
	w.plan.AppendAlloc(alloc, nil)
	w.planChanged()
}

func (w *withoutOlder) planChanged() {
	w.changed = true
	clear(w.asked)
}
