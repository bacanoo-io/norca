// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Work that found no place on an empty node of a group. The node was there and the
// scheduler did not use it, whatever the reason is: the room beside the system jobs, a
// driver that does not start, a check that nobody foresaw. The node goes again, and what an
// empty group tells of its nodes is less than what the node told. So the outcome is kept in
// status.noPlaceFor, not a reason that would have to be found again: no node is added for
// this work, nor for any that asks for the same and at least as much of it, under whatever
// name its job has.
//
// This holds while what makes and fills an empty node is the same (nodesMark): the template
// of the group and the system jobs of its pool and datacenter in their versions. Then one
// node is tried again. The first time that is at once, so that a repair helps at once. After
// that it is once in an hour, so that no mistake in this comparison can buy nodes without an
// end.

const (
	noPlaceForKey = "noPlaceFor"
	// maxNoPlaceFor is the most entries that a group keeps, the latest ones.
	maxNoPlaceFor = 100
	// retryAfter is the least time from one try of a new node for an entry to the next.
	retryAfter = time.Hour
)

// noPlace is an entry of status.noPlaceFor.
type noPlace struct {
	asks  string   // what the work asks for beside its size (AsksOf), or allWork
	size  NodeSize // the size of one allocation
	nodes string   // the nodesMark of the group, "" when the work got a place there after all
	tried int64    // when a node was last added in spite of the entry, in seconds, or 0

	// Of the entry for allWork: the index at which its template was first seen, and whether a
	// node of the template has taken work.
	after     uint64
	hasWorked bool
}

// AsksOf returns a short sum of all that a task group asks of a node beside its CPU, memory
// and disk. What does not decide about a place, as the image or the environment of a task,
// is not in it. It is the same for two jobs that ask for the same.
func AsksOf(job *structs.Job, tg *structs.TaskGroup) string {
	asks := []any{job.Namespace, job.NodePool, job.Priority, job.Constraints, tg.Constraints, tg.Colocate, tg.Separate,
		tg.Networks, tg.Volumes}
	for _, task := range tg.Tasks {
		asks = append(asks, task.Driver, task.Constraints)
		if r := task.Resources; r != nil {
			asks = append(asks, r.Cores, r.Networks, r.Devices)
		}
	}
	return shortSum(asks)
}

// shortSum returns a short sum of the value, "" when it has none.
func shortSum(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:6])
}

// nodesMark returns a short sum of what makes an empty node of the group and what runs on it.
func (g *demandGroup) nodesMark(system []systemWork) string {
	node := &structs.Node{Datacenter: g.dc, NodePool: g.pool}
	jobs := []string{}
	for _, w := range system {
		if node.IsInPool(w.job.NodePool) && node.IsInAnyDC(w.job.Datacenters) {
			jobs = append(jobs, fmt.Sprintf("%s/%s/%s %d", w.job.Namespace, w.job.ID, w.tg.Name, w.job.JobModifyIndex))
		}
	}
	slices.Sort(jobs)
	return shortSum([]any{g.template, jobs})
}

func (e noPlace) work() Unplaced {
	return Unplaced{Asks: e.asks, CPU: e.size.CPU, Memory: e.size.Memory, Disk: e.size.Disk}
}

// covers reports whether the work asks for what found no place, or for more of it.
func (e noPlace) covers(u Unplaced) bool {
	return e.asks == u.Asks && e.size.CPU <= u.CPU && e.size.Memory <= u.Memory && e.size.Disk <= u.Disk
}

// noteNoPlace notes that the work found no place on an empty node of the group. The entry
// takes the place of those for the same work and for more of it.
func (d *demandRun) noteNoPlace(g *demandGroup, u Unplaced) {
	next := noPlace{asks: u.Asks, size: NodeSize{CPU: u.CPU, Memory: u.Memory, Disk: u.Disk}, nodes: g.mark}
	_, next.tried = d.noPlace(g, u)
	list := slices.DeleteFunc(d.r.noPlaceFor[g.name], func(e noPlace) bool {
		isCovered := next.covers(e.work())
		if isCovered {
			next.tried = max(next.tried, e.tried)
		}
		return isCovered
	})
	list = append(list, next)
	if len(list) > maxNoPlaceFor {
		i := slices.IndexFunc(list, func(e noPlace) bool { return e.asks != allWork })
		list = slices.Delete(list, i, i+1)
	}
	d.r.noPlaceFor[g.name] = list
}

// noPlace returns what is known of the work in the group: unknown, that it had no place on
// an empty node, or that this was so with other nodes than those of now. tried is when a
// node was last added in spite of that.
func (d *demandRun) noPlace(g *demandGroup, u Unplaced) (known placeKnown, tried int64) {
	for _, e := range d.r.noPlaceFor[g.name] {
		if e.covers(u) {
			known, tried = max(known, placeOutdated), max(tried, e.tried)
			if e.nodes == g.mark {
				known = placeNone
			}
		}
	}
	return known, tried
}

// placeKnown says what is known of a place for work on an empty node of a group.
type placeKnown int

const (
	placeUnknown placeKnown = iota
	placeOutdated
	placeNone
)

// mayRetry reports whether a node may be tried for the work again.
func (d *demandRun) mayRetry(tried int64) bool {
	return d.now.Sub(time.Unix(tried, 0)) >= retryAfter
}

// hadNoPlace says why no node of the group is added for the work, "" when one may be.
func (d *demandRun) hadNoPlace(g *demandGroup, u Unplaced) string {
	switch known, tried := d.noPlace(g, u); {
	case known == placeNone:
		return fmt.Sprintf("a node of the node group %s was there for it, or for work that asks for no more than it, and "+
			"the scheduler did not place it there: no node of the group is added for it until what it asks for, the template "+
			"of the group or a system job of its nodes changes", g.name)
	case known == placeOutdated && !d.mayRetry(tried):
		return fmt.Sprintf("a node of the node group %s was added again for it, and the next one is not before %s",
			g.name, time.Unix(tried, 0).Add(retryAfter).UTC().Format(time.RFC3339))
	}
	return ""
}

// noteTried notes that a node is added for the work.
func (d *demandRun) noteTried(g *demandGroup, u Unplaced) {
	for i, e := range d.r.noPlaceFor[g.name] {
		if e.covers(u) || e.asks == allWork && e.tried > 0 {
			d.r.noPlaceFor[g.name][i].tried = d.now.Unix()
		}
	}
}

// gotPlace notes that the work was placed on a node of the group after all. On a new node
// this ends the entries. An older one may differ from the next: then one is tried again.
func (d *demandRun) gotPlace(g *demandGroup, u Unplaced, isNewNode bool) {
	list := d.r.noPlaceFor[g.name]
	if isNewNode {
		d.r.noPlaceFor[g.name] = slices.DeleteFunc(list, func(e noPlace) bool { return e.covers(u) })
		return
	}
	for i, e := range list {
		if e.covers(u) {
			list[i].nodes = ""
		}
	}
}

// noPlaceForDoc builds status.noPlaceFor.
func noPlaceForDoc(list []noPlace) []any {
	var out []any
	for _, e := range list {
		doc := map[string]any{"asks": e.asks, "cpu": e.size.CPU, "memory": e.size.Memory, "disk": e.size.Disk, "nodes": e.nodes}
		if e.tried > 0 {
			doc["tried"] = float64(e.tried)
		}
		if e.asks == allWork {
			doc["after"], doc["hasWorked"] = float64(e.after), e.hasWorked
		}
		out = append(out, doc)
	}
	return out
}

// parseNoPlaceFor reads status.noPlaceFor.
func parseNoPlaceFor(list []any) []noPlace {
	var out []noPlace
	for _, raw := range list {
		doc := asMap(raw)
		if _, ok := doc["asks"].(string); !ok || len(out) == maxNoPlaceFor {
			continue
		}
		size := NodeSize{CPU: float64(asInt(doc["cpu"])), Memory: float64(asInt(doc["memory"])), Disk: float64(asInt(doc["disk"]))}
		hasWorked, _ := doc["hasWorked"].(bool)
		out = append(out, noPlace{asks: asString(doc["asks"]), size: size, nodes: asString(doc["nodes"]), tried: asInt(doc["tried"]),
			after: uint64(max(asInt(doc["after"]), 0)), hasWorked: hasWorked})
	}
	return out
}
