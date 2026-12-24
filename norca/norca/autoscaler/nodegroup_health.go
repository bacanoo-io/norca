// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"time"
)

// The health of a node group, as the blocked work trigger sees it. Work that
// cannot be placed is given to node groups that can take it; a group whose
// machines cannot be made, or do not come to serve, would keep the work
// waiting for nodes that never join while a healthy group of another
// datacenter could have taken it. That is what happens to a datacenter that
// is lost: its group has the fewest nodes left and looks like the best place
// to grow.

const (
	// The conditions the operator of the node groups sets in the status.
	condProviderAvailable = "ProviderAvailable"
	condProvisioned       = "Provisioned"
	condJoinFailing       = "JoinFailing"
	condRepairHeld        = "RepairHeld"
	reasonTooManyDown     = "TooManyDown"

	// reasonRetryDue is the reason of JoinFailing when the time to the next try
	// (join.retry_after) is over and the group is not short of its scale.
	reasonRetryDue = "RetryDue"

	// reasonNoBootstrap is the reason of a Provisioned condition that is
	// False because the operator has nothing to start a node with.
	reasonNoBootstrap = "NoBootstrap"

	// unreadyAfter is how long fewer than half of the nodes of a group must
	// have been ready before the group counts as degraded: shorter than the
	// time a machine takes to join, longer than a node restart.
	unreadyAfter = 2 * time.Minute
)

// noReadyNode says why work buys no node in a group: only a ready node shows what the
// machines are, and that they come to serve. The group gets its minimum meanwhile.
const noReadyNode = "none of its nodes is ready: it gets its minimum, and nodes for work once one is"

// allDown says it when no node is on its way: the operator of the group replaces those that
// stay down (repair.after), and work brings none beside them.
const allDown = "none of its nodes is ready, and work gets nodes once one is: those that stay down are replaced by the repair of the group"

// nodesAreSlow says why work that got nodes gets no others while nodes take long to join: the
// scale would grow with each look by nodes that do not come. The operator deletes those that
// never join and asks for them again. A replacement of a node that is down can stay for
// longer, so while the repair is held that ends when a node for the work has joined.
const nodesAreSlow = "nodes were added for it, and not all nodes of the group have joined yet: they take long"

// slowNodes returns how many nodes of the group take long to join (join.slow_after).
func slowNodes(status map[string]any) int64 {
	var n int64
	nodes, _ := status["nodes"].([]any)
	for _, raw := range nodes {
		if isSlow, _ := asMap(raw)["slow"].(bool); isSlow {
			n++
		}
	}
	return n
}

// groupCondition returns the status, reason and message of a condition of a
// node group; the status is "" when the condition is not set.
func groupCondition(status map[string]any, typ string) (condStatus, reason, message string) {
	list, _ := status["conditions"].([]any)
	for _, raw := range list {
		c := asMap(raw)
		if asString(c["type"]) == typ {
			return asString(c["status"]), asString(c["reason"]), asString(c["message"])
		}
	}
	return "", "", ""
}

// unableReason says why no machine can be made for a node group, from the
// conditions of its operator; "" when nothing says so. Such a group is never
// given blocked work: raising its scale would change nothing. A group whose nodes did not
// join gets work again when its operator may try the next one: it asks for one node, whatever
// the scale is, and for the rest when that one has joined.
func unableReason(status map[string]any) string {
	if st, reason, msg := groupCondition(status, condProviderAvailable); st == "False" {
		return describeCondition("its provider is not available", reason, msg)
	}
	if st, reason, msg := groupCondition(status, condJoinFailing); st == "True" && reason != reasonRetryDue {
		return describeCondition("its nodes fail to join", reason, msg)
	}
	if st, reason, msg := groupCondition(status, condProvisioned); st == "False" && reason == reasonNoBootstrap {
		return describeCondition("its nodes cannot be bootstrapped", reason, msg)
	}
	return ""
}

// repairReason is what the operator says of the repair while too many nodes of the group are
// down, "" otherwise.
func repairReason(status map[string]any) string {
	if st, _, msg := groupCondition(status, condRepairHeld); st == "True" {
		return msg
	}
	return ""
}

// isReplacing reports whether the operator replaces the nodes of the group that are down one
// after the other.
func isReplacing(status map[string]any) bool {
	st, reason, _ := groupCondition(status, condRepairHeld)
	return st == "True" && reason == reasonTooManyDown
}

// whyNoNode says why work brings no node in a group without a ready one.
func (g *demandGroup) whyNoNode() string {
	switch {
	case g.repair != "":
		return allDown + "; " + g.repair
	case g.spec == 0 || g.pending > 0:
		return noReadyNode
	}
	return allDown
}

func describeCondition(what, reason, message string) string {
	switch {
	case message != "":
		return fmt.Sprintf("%s (%s)", what, message)
	case reason != "":
		return fmt.Sprintf("%s (%s)", what, reason)
	}
	return what
}

// degradedReason says whether the nodes of a group are missing: of the nodes
// the group should have (its scale less those still joining), fewer than
// half have been ready for unreadyAfter. A datacenter that is cut off looks
// like this before any condition tells. Such a group is given blocked work
// only when no healthy group can take it, and none while no node of it is ready.
//
// since is when the group was first seen so, by group name; it is kept
// between the looks of the demand loop.
func degradedReason(g *demandGroup, since map[string]time.Time, now time.Time) string {
	expected := g.spec - g.joining
	if expected <= 0 || g.ready*2 >= expected {
		delete(since, g.name)
		return ""
	}
	first, ok := since[g.name]
	if !ok {
		since[g.name] = now
		return ""
	}
	if now.Sub(first) < unreadyAfter {
		return ""
	}
	return fmt.Sprintf("%d of its %d nodes are ready, for %s", g.ready, expected, now.Sub(first).Round(time.Second))
}
