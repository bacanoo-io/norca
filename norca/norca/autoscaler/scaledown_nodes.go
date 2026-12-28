// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Which nodes of a group may go. One allocation that has no other place keeps its node,
// not the whole group: the nodes are checked in the order in which the operator takes
// them, until a few are found that may go. These are written into
// status.scaleDownNodes before the scale is lowered, and the operator chooses among
// them by its own rules (nodescaler). It says in status.supports that it does so. One
// that does not say it takes the first node in its order, so only that one is checked,
// and no list is written.
//
// A check is not cheap in a large region, so a try ends after a few nodes that stay, or
// after one that took too long. Then the other groups wait for the next look.
// These come last in the next try, which is after unneeded_for. When no node was found
// the scale is not lowered, and the condition ScaleDownHeld of the group says why until
// that is over. Who reads node groups may have no right to read jobs or nodes, so the
// condition and the event name neither; the log of the leader does.

const (
	// supportsKey is the status field in which the operator lists the fields of the
	// status that it follows.
	supportsKey       = "supports"
	scaleDownNodesKey = "scaleDownNodes"

	// condScaleDownHeld is the condition of a group that is not lowered because the
	// work of its nodes has no other place.
	condScaleDownHeld  = "ScaleDownHeld"
	reasonNoOtherPlace = "NoOtherPlace"

	// maxLetGo is how many nodes the operator gets to choose from, and maxStays after
	// how many that stay a try ends.
	maxLetGo = 3
	maxStays = 5
)

// stay is why a node of a group may not go.
type stay struct {
	node   *structs.Node
	alloc  *structs.Allocation // nil when there was no time to find it
	reason string              // without names
	// refused is what most nodes refuse the allocation for. It can have a constraint of
	// the job in it.
	refused string
	at      time.Time // of the check
}

// errLookIsLate says that a check of another group took so long that this one has to wait
// for the next look.
var errLookIsLate = errors.New("the check of another node group took too long")

// errUnheard says that a node may go, or its work have another place, only when nodes are there of
// which this leader, or the operator, has not heard yet. The next look says more.
var errUnheard = errors.New("the leader has not heard yet of the nodes that would go or take the work")

// downCheck is what the checks of a group found, kept for the next ones.
type downCheck struct {
	// stays are the nodes that may not go, by ID.
	stays map[string]stay
	// seed is not "" when the leader before found that nodes may not go. It does not say which,
	// so the checks begin with any of them, and not each leader with the same ones.
	seed string
	// checked is when the last check was, and until when the next one may be after no
	// node was found.
	checked, until time.Time
	// late is when the last check was, if it took too long, else zero.
	late time.Time
	// held is why the group is not lowered, and told the reason of the last event.
	// hasResult is false until a leader knows whether it is held.
	held      *stay
	hasResult bool
	told      string
}

func (r *runner) downCheckOf(g *demandGroup) *downCheck {
	c := r.downChecks[g.name]
	if c == nil {
		c = &downCheck{stays: map[string]stay{}, told: g.heldMsg}
		if g.heldMsg != "" {
			c.seed = r.now().String()
		}
		r.downChecks[g.name] = c
	}
	return c
}

// setHeld notes why the group is not lowered, nil when nothing holds it.
func (c *downCheck) setHeld(held *stay) {
	c.held, c.hasResult = held, true
	if held == nil {
		c.told, c.until = "", time.Time{}
	}
}

// isLate reports whether a check of this look took too long.
func (d *demandRun) isLate() bool { return d.mover != nil && d.mover.isLate }

// lateAt is when the last check of the group was, if it took too long, else zero.
func (d *demandRun) lateAt(g *demandGroup) time.Time { return d.r.downCheckOf(g).late }

// staysFor reports whether the group is not lowered because the work of its nodes has no
// other place, and tells so once for each reason. Otherwise g.letGo are the nodes that
// may go. An error counts as such. The next check is after unneeded_for, or at the next
// look when there was no time for this group, or nodes were not heard of yet.
func (d *demandRun) staysFor(g *demandGroup) bool {
	c := d.r.downCheckOf(g)
	if d.now.Before(c.until) {
		return true
	}
	wasLate := d.isLate()
	letGo, held, err := d.mayLeave(g, c)
	if errors.Is(err, errLookIsLate) || errors.Is(err, errUnheard) {
		return true
	}
	c.checked = d.now
	c.until = d.now.Add(cmp.Or(g.down.unneededFor, defaultUnneededFor))
	c.late = time.Time{}
	if d.isLate() && !wasLate {
		// Not again at each look, which would cost the leader as much each time.
		c.late, c.until = d.now, d.now.Add(max(g.down.unneededFor, defaultUnneededFor))
	}
	if err != nil {
		d.r.logger.Warn("a node group is not lowered, its work could not be checked", "node_group", g.name, "error", err)
		return true
	}
	if held == nil {
		g.letGo = letGo
		c.setHeld(nil)
		return false
	}
	c.setHeld(held)
	names := []any{"node_group", g.name, "node_name", held.node.Name, "reason", held.reason}
	if held.alloc != nil {
		names = append(names, "alloc_id", held.alloc.ID, "namespace", held.alloc.Namespace, "job_id", held.alloc.JobID, "refused_for", held.refused)
	}
	d.r.logger.Info("a node group is not lowered", names...)
	if c.told == held.reason {
		return true
	}
	c.told = held.reason
	if d.r.deps.PublishEvent != nil {
		d.r.deps.PublishEvent(structs.TypeScalingNodeBlocked, &structs.ScalingDecisionEvent{
			Direction: "down", Group: g.name, Time: d.now.UnixNano(),
			Reason: fmt.Sprintf("the node group %s is not lowered: %s", g.name, held.reason),
		})
	}
	return true
}

// postpone puts the next check of the group off for unneeded_for: the executor holds its
// scale.
func (d *demandRun) postpone(g *demandGroup) {
	d.r.downCheckOf(g).until = d.now.Add(cmp.Or(g.down.unneededFor, defaultUnneededFor))
}

// mayLeave returns nodes of the group whose work has another place, each of them alone.
// Without one it says what holds the first node that the operator would take. It returns
// neither when there is nothing to check: the operator takes empty nodes only, or the
// servers do not know the nodes of the group.
func (d *demandRun) mayLeave(g *demandGroup, c *downCheck) ([]*structs.Node, *stay, error) {
	if g.down.selector == selectorEmpty {
		return nil, nil, nil
	}
	m, err := d.placeFinder()
	if err != nil {
		return nil, nil, err
	}
	h := d.heard(g)
	leavers, err := m.leavers(h)
	if err != nil {
		return nil, nil, err
	}
	if len(leavers) == 0 && len(h.missing) > 0 {
		return nil, nil, errUnheard
	}
	if !g.followsList {
		leavers = leavers[:min(1, len(leavers))]
	}
	if len(leavers) == 0 {
		return nil, nil, nil
	}
	if m.isLate {
		return nil, nil, errLookIsLate
	}
	maps.DeleteFunc(c.stays, func(id string, _ stay) bool {
		return !slices.ContainsFunc(leavers, func(l leaver) bool { return l.node.ID == id })
	})

	// Those that stayed come last, the one that was checked longest ago first.
	order := slices.Clone(leavers)
	if c.seed != "" {
		slices.SortFunc(order, func(a, b leaver) int {
			return strings.Compare(shortSum([]string{c.seed, a.node.ID}), shortSum([]string{c.seed, b.node.ID}))
		})
	}
	slices.SortStableFunc(order, func(a, b leaver) int { return c.stays[a.node.ID].at.Compare(c.stays[b.node.ID].at) })
	var letGo []*structs.Node
	stayed, isUnheard := 0, false
	for _, l := range order {
		id := l.node.ID
		if _, didStay := c.stays[id]; didStay && len(letGo) > 0 {
			break
		}
		held, err := m.whyStays(l)
		if errors.Is(err, errUnheard) {
			if isUnheard, stayed = true, stayed+1; stayed == maxStays {
				break
			}
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if held == nil {
			delete(c.stays, id)
			if letGo = append(letGo, l.node); len(letGo) == maxLetGo {
				break
			}
			continue
		}
		held.at = d.now
		c.stays[id] = *held
		if stayed++; stayed == maxStays || m.isLate {
			break
		}
	}
	if len(letGo) > 0 {
		return letGo, nil, nil
	}
	if isUnheard {
		return nil, nil, errUnheard
	}
	for _, l := range leavers {
		if held, ok := c.stays[l.node.ID]; ok {
			return nil, &held, nil
		}
	}
	return nil, nil, nil
}

// lower lowers the scale of a group, after the nodes that may go were written for the
// operator: it must not see the lower scale without them.
func (d *demandRun) lower(g *demandGroup, desired int64, reason, check string) (string, error) {
	if len(g.letGo) > 0 && g.followsList && !g.isDryRun() {
		if err := d.writeLetGo(g, desired); err != nil {
			return "", fmt.Errorf("writing the nodes that may go: %w", err)
		}
	}
	return d.r.scaleGroup(g, desired, sdk.ScaleDirectionDown, reason, check)
}

// writeLetGo writes status.scaleDownNodes for the scale. One that says the same and is
// not old stays: the executor may hold the scale for some looks.
func (d *demandRun) writeLetGo(g *demandGroup, replicas int64) error {
	obj, err := d.r.groupObject(g)
	if err != nil {
		return err
	}
	if obj == nil {
		return fmt.Errorf("the node group %s is gone", g.name)
	}
	nodes := make([]any, len(g.letGo))
	for i, node := range g.letGo {
		nodes[i] = map[string]any{"id": node.ID, "name": node.Name}
	}
	if have := asMap(obj.Status[scaleDownNodesKey]); have != nil && asInt(have["replicas"]) == replicas {
		at, err := time.Parse(time.RFC3339, asString(have["time"]))
		old, _ := have["nodes"].([]any)
		if err == nil && d.now.Sub(at) < time.Minute && slices.EqualFunc(old, nodes, func(a, b any) bool {
			return asMap(a)["id"] == asMap(b)["id"]
		}) {
			return nil
		}
	}
	return d.r.writeGroupStatus(obj, map[string]any{scaleDownNodesKey: map[string]any{
		"replicas": float64(replicas),
		"time":     d.now.UTC().Format(time.RFC3339),
		"nodes":    nodes,
	}})
}

// writeHeld brings the condition ScaleDownHeld of the groups up to date. A group with
// needed nodes that was not checked again when it could be is held no longer. Nothing
// holds a dry run, as it is not lowered anyway.
func (d *demandRun) writeHeld(isNeeded map[*demandGroup]bool) {
	maps.DeleteFunc(d.r.downChecks, func(name string, _ *downCheck) bool {
		return !slices.ContainsFunc(d.groups, func(g *demandGroup) bool { return g.name == name })
	})
	for _, g := range d.groups {
		c := d.r.downCheckOf(g)
		if isNeeded[g] && !c.checked.Equal(d.now) && !d.now.Before(c.until) {
			c.setHeld(nil)
		}
		held, message := c.held, ""
		switch {
		case g.isDryRun():
			held = nil
		case !c.hasResult:
			continue
		}
		if held != nil {
			message = held.reason
		}
		if message == g.heldMsg {
			continue
		}
		obj, err := d.r.groupObject(g)
		if err != nil || obj == nil {
			continue
		}
		list, _ := obj.Status["conditions"].([]any)
		conditions := withCondition(list, heldCondition(held), d.now)
		if err := d.r.writeGroupStatus(obj, map[string]any{"conditions": conditions}); err != nil {
			d.r.logger.Warn("failed to write what holds the scale down of a node group", "node_group", g.name, "error", err)
		}
	}
}

func heldCondition(held *stay) map[string]any {
	if held == nil {
		return map[string]any{"type": condScaleDownHeld, "status": "False", "reason": "None"}
	}
	return map[string]any{"type": condScaleDownHeld, "status": "True", "reason": reasonNoOtherPlace, "message": held.reason}
}

// heldMessage reads the condition ScaleDownHeld, "" when it is not set.
func heldMessage(status map[string]any) string {
	list, _ := status["conditions"].([]any)
	for _, raw := range list {
		if c := asMap(raw); asString(c["type"]) == condScaleDownHeld && asString(c["status"]) == "True" {
			return asString(c["message"])
		}
	}
	return ""
}

// withCondition returns the conditions with c in place of the one of its type. The time
// of the transition stays while the status of the condition is the same.
func withCondition(list []any, c map[string]any, now time.Time) []any {
	out := slices.Clone(list)
	c["lastTransitionTime"] = now.UTC().Format(time.RFC3339)
	i := slices.IndexFunc(out, func(raw any) bool { return asMap(raw)["type"] == c["type"] })
	if i < 0 {
		return append(out, c)
	}
	if old := asMap(out[i]); old["status"] == c["status"] {
		c["lastTransitionTime"] = cmp.Or(asString(old["lastTransitionTime"]), asString(c["lastTransitionTime"]))
	}
	out[i] = c
	return out
}

// followsList reports whether the operator says that it takes a node of
// status.scaleDownNodes.
func followsList(status map[string]any) bool {
	list, _ := status[supportsKey].([]any)
	return slices.Contains(list, any(scaleDownNodesKey))
}

// nodesWithMachine returns the IDs of the nodes in status.nodes, where the operator has an
// entry for each of its machines. It is nil when there are no entries.
func nodesWithMachine(status map[string]any) map[string]bool {
	list, _ := status["nodes"].([]any)
	if len(list) == 0 {
		return nil
	}
	ids := make(map[string]bool, len(list))
	for _, raw := range list {
		if id := asString(asMap(raw)["node"]); id != "" {
			ids[id] = true
		}
	}
	return ids
}
