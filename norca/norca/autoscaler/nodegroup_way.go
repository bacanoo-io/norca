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
// asked: refusedKept after there was no sign of it any more, and not while a group that can take
// the same work tries a node that was asked for before that. Tries that begin later do not hold
// it up, so it waits for one turn at most.
func (g *demandGroup) isRefusalOver(ref *refusal, tries []nodeTry, now time.Time) bool {
	end := ref.ended.Add(refusedKept)
	return !now.Before(end) && !slices.ContainsFunc(tries, func(t nodeTry) bool {
		return (t.pool == g.pool || t.spill && g.spill) && t.since.Before(end)
	})
}

// readWay sets the nodes that the group has and those that are on their way, as its operator
// reports them. The status stays as it is when the operator is gone, so a node in it that is to
// join counts no longer than wayTime. After that the servers know better: when it has joined it
// is a node of the group, and otherwise it is late. A running operator has no such node: it
// reports one that is slow, and deletes it at join.deadline. Only one whose provider has a clock
// far behind has, and it is still to delete the machine and to count that it failed. So a node that is late
// holds no work, but its scale is not taken back (notNeeded).
//
// marked returns the nodes that name the group. It is called only when a node is late.
func (g *demandGroup) readWay(spec, status map[string]any, now time.Time, marked func() []*structs.Node) {
	g.joining, g.late = joiningNodes(status, g), 0
	young, late := joiningSince(status, now.Add(-wayTime(asMap(spec["join"]))))
	if late == 0 || g.joining <= young {
		return
	}
	late, g.joining = g.joining-young, young
	// One that was slow then can have joined as well.
	unjoined := late + slowNodes(status)
	arrived := min(unjoined, max(countReady(marked())-g.ready, 0))
	g.ready += arrived
	g.late = min(late, unjoined-arrived)
}

// joiningSince counts the nodes that are to join by the status of a group: those that were asked
// for since the time, and those from before. One whose time is not known is not from before.
func joiningSince(status map[string]any, start time.Time) (young, late int64) {
	count := func(at any, n int64) {
		if t, err := time.Parse(time.RFC3339, asString(at)); err == nil && !t.IsZero() && t.Before(start) {
			late += n
		} else {
			young += n
		}
	}
	nodes, _ := status["nodes"].([]any)
	for _, raw := range nodes {
		node := asMap(raw)
		isSlow, _ := node["slow"].(bool)
		if state := asString(node["state"]); asString(node["node"]) != "" || isSlow || state != "creating" && state != "running" {
			continue
		}
		count(node["created"], 1)
	}
	requests, _ := status["pendingRequests"].([]any)
	for _, raw := range requests {
		request := asMap(raw)
		listed, _ := request["listed"].([]any)
		count(request["at"], max(asInt(request["count"])-int64(len(listed)), 0))
	}
	return young, late
}
