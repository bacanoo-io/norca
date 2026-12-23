// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A required colocate rule (scheduler/alloc_affinity.go) filters out every
// node where no allocation the rule selects runs. An evaluation blocked by it
// waits for an allocation of another job, which is neither a change of a node
// nor of a quota, the two things that unblock evaluations: without more it
// stayed blocked until something unrelated changed a node (review finding
// SCH-4). A plan that places allocations in a namespace therefore unblocks
// the evaluations whose colocate rules select allocations of that namespace;
// one that still finds no node blocks again.
//
// A required separate rule waits for the opposite, the end of an allocation that it
// selects. With a scope wider than a node that one can run on a node whose class the
// job excludes, so the room it leaves there wakes nobody. What ends unblocks the
// evaluations with a separate rule that selects it.

// allocAffinityTarget is what a rule selects: the text of its selector, in a namespace.
type allocAffinityTarget struct{ namespace, selector string }

// allocAffinityTargets returns the targets of the required rules of the kind,
// colocate or separate, that filtered out nodes for the evaluation, as its failed
// placements record them: "colocate {ns/sel} by scope", or "colocate {sel} by scope"
// for a rule on the namespace of its job.
func allocAffinityTargets(eval *structs.Evaluation, kind string) []allocAffinityTarget {
	prefix := kind + " "
	var out []allocAffinityTarget
	for _, metric := range eval.FailedTGAllocs {
		if metric == nil {
			continue
		}
		for reason := range metric.ConstraintFiltered {
			rule, ok := strings.CutPrefix(reason, prefix)
			if !ok || !strings.HasPrefix(rule, "{") {
				continue
			}
			namespace, selector := structs.ParseAllocAffinityText(rule)
			target := allocAffinityTarget{cmp.Or(namespace, eval.Namespace), selector}
			if !slices.Contains(out, target) {
				out = append(out, target)
			}
		}
	}
	return out
}

// UnblockAllocAffinity unblocks the evaluations that wait for a required
// colocate rule on one of the namespaces a plan placed allocations in, at the
// index of the plan.
func (b *BlockedEvals) UnblockAllocAffinity(namespaces map[string]struct{}, index uint64) {
	placed := make([]blockedWait, 0, len(namespaces))
	for ns := range namespaces {
		placed = append(placed, colocateWait(ns))
	}
	b.UnblockWaiting(placed, index)
}

// unblockAllocAffinityForPlanResults unblocks the evaluations waiting for a
// required colocate rule on the namespaces the plan placed allocations in.
func (n *nomadFSM) unblockAllocAffinityForPlanResults(req *structs.ApplyPlanResultsRequest, index uint64) {
	if !n.blockedEvals.Enabled() {
		return
	}
	namespaces := make(map[string]struct{})
	for _, list := range [][]*structs.Allocation{req.AllocsUpdated, req.Alloc} {
		for _, alloc := range list {
			if alloc != nil && !alloc.TerminalStatus() {
				namespaces[alloc.Namespace] = struct{}{}
			}
		}
	}
	n.blockedEvals.UnblockAllocAffinity(namespaces, index)
}

// UnblockSeparated unblocks the evaluations that wait for a required separate rule which
// selects one of the allocations, which ended at the index. It is selected by the job
// that it carries; without one it wakes all that wait in its namespace.
func (b *BlockedEvals) UnblockSeparated(ended []*structs.Allocation, index uint64) {
	if len(ended) == 0 {
		return
	}
	b.l.Lock()
	defer b.l.Unlock()
	if !b.enabled {
		return
	}

	// Allocations of one group of a version of a job are alike.
	type group struct {
		namespace, job, name string
		modifyIndex          uint64
	}
	done := make(map[group]bool)
	unblocked := make(map[*structs.Evaluation]string)
	for _, alloc := range ended {
		wait := separateWait(alloc.Namespace)
		b.waitIndexes[wait] = index
		if len(b.waiting[wait]) == 0 {
			continue
		}
		var tg *structs.TaskGroup
		if alloc.Job != nil {
			tg = alloc.Job.LookupTaskGroup(alloc.TaskGroup)
		}
		if tg == nil {
			b.wake(wait, unblocked)
			continue
		}
		key := group{alloc.Namespace, alloc.JobID, alloc.TaskGroup, alloc.Job.JobModifyIndex}
		if done[key] {
			continue
		}
		done[key] = true
		// Only the selectors that begin as one of the pairs can match: many jobs can
		// wait for others while many allocations end.
		pairs := structs.AllocAffinityPairs(alloc.Job.Meta, tg.Meta)
		for _, pair := range pairs {
			first := separateRuleWait(alloc.Namespace, structs.AllocAffinityFirst(pair))
			for selector := range b.separateRules[first] {
				if structs.AllocAffinitySelectorMatches(selector, pairs) {
					b.wake(separateRuleWait(alloc.Namespace, selector), unblocked)
				}
			}
		}
	}
	if len(unblocked) > 0 {
		b.evalBroker.EnqueueAll(unblocked)
	}
}

// metaChangedInPlace returns the allocations that the plan updates in place to a job
// with other meta, as they are before the plan. For a rule that selected one by the meta
// it had, this is its end. It has to be called before the plan is written.
func (n *nomadFSM) metaChangedInPlace(req *structs.ApplyPlanResultsRequest) []*structs.Allocation {
	return n.changedInPlace(req, func(existing *structs.Allocation, job *structs.Job) bool {
		return !sameSelectedMeta(existing.Job, job, existing.TaskGroup)
	})
}

// changedInPlace returns the allocations that the plan updates in place to another version
// of their job, as they are before the plan, if changed is true for them.
func (n *nomadFSM) changedInPlace(req *structs.ApplyPlanResultsRequest, changed func(*structs.Allocation, *structs.Job) bool) []*structs.Allocation {
	if !n.blockedEvals.Enabled() {
		return nil
	}
	var out []*structs.Allocation
	for _, allocs := range [][]*structs.Allocation{req.AllocsUpdated, req.Alloc} {
		for _, alloc := range allocs {
			if alloc == nil || alloc.TerminalStatus() {
				continue // unblockSeparateForPlanResults has those that end
			}
			existing, err := n.state.AllocByID(nil, alloc.ID)
			if err != nil {
				n.logger.Error("looking up an updated allocation failed", "alloc_id", alloc.ID, "error", err)
				continue
			}
			if existing == nil || existing.TerminalStatus() {
				continue
			}
			job := alloc.Job
			if job == nil {
				job = req.Job
			}
			if changed(existing, job) {
				out = append(out, existing)
			}
		}
	}
	return out
}

// sameSelectedMeta reports whether the group has the same meta in both jobs, and the jobs
// have too. What is not known is not the same.
func sameSelectedMeta(a, b *structs.Job, group string) bool {
	if a == nil || b == nil {
		return false
	}
	groupA, groupB := a.LookupTaskGroup(group), b.LookupTaskGroup(group)
	return groupA != nil && groupB != nil && maps.Equal(a.Meta, b.Meta) && maps.Equal(groupA.Meta, groupB.Meta)
}

// unblockSeparateForPlanResults unblocks the evaluations waiting for a required
// separate rule on the allocations that the plan stops, preempts or marks lost, and on
// those that changed their meta in place. No client reports the end of a lost one.
func (n *nomadFSM) unblockSeparateForPlanResults(req *structs.ApplyPlanResultsRequest, metaChanged []*structs.Allocation, index uint64) {
	if !n.blockedEvals.Enabled() {
		return
	}
	stopped := n.allocsByID(allocsEndedByPlan(req))
	n.unblockUnclaimedVolumes(stopped, index)
	n.blockedEvals.UnblockSeparated(append(metaChanged, stopped...), index)
}

// allocsByID returns the allocations that ended, as the state has them now.
func (n *nomadFSM) allocsByID(ids []string) []*structs.Allocation {
	allocs := make([]*structs.Allocation, 0, len(ids))
	for _, id := range ids {
		alloc, err := n.state.AllocByID(nil, id)
		if err != nil {
			n.logger.Error("looking up a stopped allocation failed", "alloc_id", id, "error", err)
			continue
		}
		if alloc != nil {
			allocs = append(allocs, alloc)
		}
	}
	return allocs
}
