// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Nodes that a group asked for and that nobody makes: its operator has not looked at
// the scale yet, or the provider refuses the machines (a quota, no capacity in the
// zone). status.joining does not count them, as there is no machine. They are on their
// way all the same: the scale asks for them, and they come when the provider has
// machines again. So they count as pending, or each look would ask for the same nodes
// once more and the scale would climb to its maximum.
//
// The same holds for nodes that have a machine and are not on their way any more, as their time
// to join is over and no operator is there to say so (readWay). But they are not taken back.
//
// A group that has been refused for refusedAfter gets blocked work only when no other
// group can take it. What it still asks for and nothing needs any more, because another
// group took the work or its job is gone, is taken back, so that the provider does not
// make it once it can. Only what the autoscaler asked for itself is taken back, never
// the scale that a person set.
//
// A group that has stopped because its nodes do not join (JoinFailing) is refused as well,
// at once and for as long as the condition says so, also when it has all its nodes. Its
// operator tries one node from time to time, as long as the scale asks for more than there
// are, and asks for the rest when one joins. So the scale must ask for what something needs
// now and no more: work that no other group can take, the minimum and the headroom. Several
// stopped groups take turns for such work (nodegroup_turn.go).

const (
	// refusedAfter is how long nodes must be missing before the group counts as
	// refused: an error of the provider can be gone at the next try.
	refusedAfter = 2 * time.Minute

	// refusedKept is how long the group counts as refused after there is no sign of it.
	// Without its ask there is no sign, and with two refused groups the work would
	// go back and forth between them. It is longer while another group tries a node
	// (isRefusalOver).
	refusedKept = 10 * time.Minute

	checkRefused = "refused"

	// refusalKey is the field of the status with what is known of the refusal.
	refusalKey = "refusal"
)

// reasonNotListed is a reason of a Provisioned condition that is False though the machines
// were not refused: they are there. With reasonNoBootstrap none can be asked for
// (unableReason), and with condJoinFailing the operator itself asks for none.
const reasonNotListed = "NotListed"

// refusal is what is known of the nodes of a group that nobody makes. It is kept in the status
// of the group (status.refusal) and nowhere else, so a new leader knows it as well. The
// autoscaler writes it, with its own clock: one record says it for all the signs of
// unmadeReason, also when the operator is gone. It is written once a leader has found nodes
// missing for refusedAfter itself. Then it is a fact for the leaders after it, and each of them
// goes by it from its first look on. It is written again when it changes, so the message of the
// provider, which can be another one at each request, is not in it.
//
// The clocks of two leaders can differ. A time that has not come yet counts as now, so a clock
// that is ahead or behind can only make the time after its end longer or shorter.
type refusal struct {
	since    time.Time // the first look that found nodes missing, for who reads it
	ended    time.Time // the first one after that with no sign of it; zero while there is one
	ready    int64     // the ready nodes while there was a sign
	reason   string
	template string // of the nodes that were refused (templateOf)
}

// parseRefusal reads status.refusal, nil without one.
func parseRefusal(status map[string]any) *refusal {
	doc := asMap(status[refusalKey])
	since, err := time.Parse(time.RFC3339, asString(doc["since"]))
	if err != nil {
		return nil
	}
	ended, _ := time.Parse(time.RFC3339, asString(doc["ended"]))
	return &refusal{since: since, ended: ended, ready: asInt(doc["ready"]), reason: asString(doc["reason"]), template: asString(doc["template"])}
}

// doc builds status.refusal, nil without a refusal.
func (ref *refusal) doc() map[string]any {
	if ref == nil {
		return nil
	}
	doc := map[string]any{
		"since":    ref.since.UTC().Format(time.RFC3339),
		"ready":    float64(ref.ready),
		"reason":   ref.reason,
		"template": ref.template,
	}
	if !ref.ended.IsZero() {
		doc["ended"] = ref.ended.UTC().Format(time.RFC3339)
	}
	return doc
}

// missingReason says why nodes of the scale may have no machine; "" when nothing says
// so and status.joining is all there is on the way. kept is the same without the message.
func missingReason(obj *structs.CustomObject) (reason, kept string) {
	if v, ok := obj.Status["observedGeneration"]; ok && uint64(asInt(v)) < obj.Generation {
		reason = "its operator has not handled its scale"
		return reason, reason
	}
	const what = "its provider makes no nodes"
	switch st, reason, msg := groupCondition(obj.Status, condProvisioned); {
	case st != "False":
		return "", ""
	case reason == reasonNotListed, reason == reasonNoBootstrap, reason == condJoinFailing:
		return "", ""
	default:
		return describeCondition(what, reason, msg), describeCondition(what, reason, "")
	}
}

// stoppedReason says why a group has stopped asking for nodes, "" when it has not.
func stoppedReason(status map[string]any) string {
	if st, reason, msg := groupCondition(status, condJoinFailing); st == "True" {
		return describeCondition("its nodes fail to join", reason, msg)
	}
	return ""
}

// readMissing counts the nodes of the group that nobody makes as pending, and notes
// whether the group is refused, and when it is its turn.
func (g *demandGroup) readMissing(obj *structs.CustomObject, tries []nodeTry, now time.Time) {
	unmade, stopped := g.unmadeReason(obj, tries, now), stoppedReason(obj.Status)
	if g.isStopped = stopped != ""; g.isStopped {
		g.refused = stopped
		g.pending = max(g.pending, g.spec-g.ready)
	} else {
		g.refused = unmade
	}
	g.readTurn(obj.Spec, obj.Status, unmade != "", now)
}

// unmadeReason says why the provider makes no nodes for the group, "" when it does or has not
// been asked for refusedAfter. Nodes that nobody makes count as pending. What is known of the
// refusal after this look is in g.refusal.
func (g *demandGroup) unmadeReason(obj *structs.CustomObject, tries []nodeTry, now time.Time) string {
	reason, kept := missingReason(obj)
	if reason == "" && g.late > 0 {
		reason = "its nodes have not joined in their time, and its operator has not said so"
		kept = reason
	}
	if missing := g.spec - g.ready; reason != "" && missing > g.joining {
		g.pending = missing
	} else {
		reason = ""
	}

	ref := parseRefusal(obj.Status)
	if ref != nil && ref.template != g.template {
		ref = nil
	}
	now = now.UTC().Truncate(time.Second) // as it is kept
	if g.isUnmade = reason != ""; g.isUnmade {
		lasted := g.waits.goOn(waitUnmade + g.template)
		if ref == nil && lasted < refusedAfter {
			return ""
		}
		if ref == nil {
			ref = &refusal{since: now.Add(-lasted), template: g.template}
		}
		ref.ended, ref.ready, ref.reason = time.Time{}, g.ready, kept
		g.refusal = ref
		return reason
	}
	if ref == nil {
		return ""
	}
	if ref.ended.IsZero() || ref.ended.After(now) {
		ref.ended = now
	}
	if g.joining > 0 || g.ready > ref.ready || g.isRefusalOver(ref, tries, now) {
		return ""
	}
	g.refusal = ref
	return ref.reason
}

// earliest returns the earlier one of two times.
func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// withoutRefused leaves the refused groups out when another one can take the work.
func (d *demandRun) withoutRefused(item *demandItem, groups []*demandGroup, blocked map[string]string) []*demandGroup {
	var others []*demandGroup
	// The refused nodes count against the maximum of the pool. Those that nothing
	// needs any more are taken back in this look, and leave room at the next one.
	promised := map[string]int64{}
	for _, g := range groups {
		if g.refused != "" {
			promised[g.pool] += max(d.cfg.pool(g.pool).counted(g)-g.ready-g.joining, 0)
		} else {
			others = append(others, g)
		}
	}
	canTake := slices.ContainsFunc(others, func(g *demandGroup) bool {
		return g.fitIndex(item.Unplaced) >= 0 || g.projected < g.max && !d.poolIsFull(g, promised[g.pool])
	})
	if !canTake || len(others) == len(groups) {
		return groups
	}
	for _, g := range groups {
		if g.refused != "" {
			blocked["unhealthy/"+g.name] = g.refused
		}
	}
	return others
}

// waitsFor says that the work of a refused group waits for its nodes; "" when it does
// not.
func (g *demandGroup) waitsFor() string {
	missing := g.spec - g.ready - g.joining
	if g.refused == "" || missing <= 0 || len(g.bucket) == 0 {
		return ""
	}
	return fmt.Sprintf("the node group %s waits for %d nodes: %s", g.name, missing, g.refused)
}

// notNeeded returns how many nodes of a refused group are not made and that nothing needs
// any more, with the work as it is packed by now.
func (d *demandRun) notNeeded(g *demandGroup) int64 {
	if g.refused == "" || g.raised || g.decision == nil || asInt(g.decision["replicas"]) != g.spec {
		return 0
	}
	made := g.ready + g.joining + g.late
	unused := min(g.pendingFree(), g.spec-made)
	h := d.heard(g)
	if g.headNodes > 0 {
		unused = min(unused, int64(len(d.standing(h, h.standby)))+g.pendingFree()-g.headNodes)
	}
	if g.keepsShare() {
		if !g.freeKnown {
			return 0
		}
		spare := h.free + float64(g.pendingFree()) - g.aheadWanted(h.freeNodes)
		unused = min(unused, int64(math.Floor(spare+nodeRounding)))
	}
	return max(min(unused, g.spec-max(made, g.ownMin(h.standby), decisionBase(g))), 0)
}

// withdraw takes back what the refused groups ask for and nothing needs any more.
func (d *demandRun) withdraw() {
	for _, g := range d.groups {
		extra := d.notNeeded(g)
		if extra == 0 {
			continue
		}
		desired := g.spec - extra
		reason := fmt.Sprintf("%d nodes that were asked for and not made are not needed any more: %s [%d ready, spec %d]",
			extra, g.refused, g.ready, g.spec)
		held, err := d.r.scaleGroup(g, desired, sdk.ScaleDirectionDown, reason, checkRefused)
		if err != nil {
			d.r.logger.Warn("failed to take back the scale of a node group", "node_group", g.name, "error", err)
			continue
		}
		if held == "" {
			d.r.recordDecision(g, desired, checkRefused, reason)
		}
	}
}
