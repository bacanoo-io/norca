// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A node is on its way from the request for its machine until it joins, and for wayTime at
// most: by then its operator has seen it join, or has given it up. That holds for the turn of a
// group that has stopped (nodegroup_turn.go) and for the nodes of any other one.
//
// While it is on its way it has its chance. The try of a stopped group is not broken off for a
// group of which is only known that its provider refused it, and that is to be asked again
// (isRefusalOver). A group whose nodes join gets the work at once.

// wayGrace is what a node takes beside join.deadline, from the time of its machine: until
// the provider has made and lists it, and until the operator has seen that it failed.
const wayGrace = 5 * time.Minute

// wayTime returns how long a node is on its way at most: it joins or fails in join.deadline. One
// that is slow to join (join.slow_after) has no longer.
func wayTime(join map[string]any) time.Duration {
	return durationOr(join["deadline"], defaultJoinDeadline) + wayGrace
}

// nodeTry is a node that a stopped group tries, and that is on its way.
type nodeTry struct {
	pool  string
	spill bool
	since time.Time
}

// tryOf returns since when a node is on its way that a stopped group tries. The replacement of
// a node that is down (RepairHeld) is no try: it is kept, or followed by the next one, for as
// long as the nodes are down. The reason of the condition is another one then.
func tryOf(spec, status map[string]any, now time.Time) (time.Time, bool) {
	if st, reason, _ := groupCondition(status, condJoinFailing); st != "True" || reason != reasonWaitingForJoin {
		return time.Time{}, false
	}
	since := joinSince(status)
	return since, now.Before(since.Add(wayTime(asMap(spec["join"]))))
}

// joinSince returns the time of the last failure of a stopped group, or of the request for the
// node that is to join.
func joinSince(status map[string]any) time.Time {
	since, _ := time.Parse(time.RFC3339, asString(asMap(status["join"])["since"]))
	return since
}

// readTries returns the tries of the groups that get nodes for work.
func (r *runner) readTries(store *state.StateStore, policies []*structs.ScalingPolicy, now time.Time) []nodeTry {
	var tries []nodeTry
	for _, p := range policies {
		if !r.isBuiltinPolicy(p) || p.Target[targetKeyDryRun] == "true" {
			continue
		}
		obj, err := store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", p.Target[structs.ScalingTargetNodeGroup])
		if err != nil || obj == nil {
			continue
		}
		if since, ok := tryOf(obj.Spec, obj.Status, now); ok {
			spill, _ := obj.Spec["spill"].(bool)
			tries = append(tries, nodeTry{pool: asString(obj.Spec["pool"]), spill: spill, since: since})
		}
	}
	return tries
}

// isRefusalOver reports whether a group that its provider refused counts as sound again and is
// asked: refusedKept after the last sign of it, and not while a group that can take the same
// work tries a node that was asked for before that. Tries that begin later do not hold it up,
// so it waits for one turn at most.
func (g *demandGroup) isRefusalOver(ref *refusal, tries []nodeTry, now time.Time) bool {
	end := ref.last.Add(refusedKept)
	return !now.Before(end) && !slices.ContainsFunc(tries, func(t nodeTry) bool {
		return (t.pool == g.pool || t.spill && g.spill) && t.since.Before(end)
	})
}
