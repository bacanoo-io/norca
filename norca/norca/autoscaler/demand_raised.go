// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// What became of the nodes that were added for blocked work. The scheduler has more
// checks than the packing knows, so work can stay blocked although nodes joined for
// it. More nodes of that group would then be bought for nothing, up to its maximum:
// the group is given up for the work (review finding ASC-1). But a group must not be
// given up while its nodes help: work of other jobs can take the nodes first, and the
// scheduler can fill them in another way than they were packed.
//
// So a group is given up for a task group on evidence only. A node that joined for it has
// been without any work for stuckAfter, and the scheduler did not put the blocked
// allocations there: that is kept for all work that asks for the same
// (nodegroup_no_place.go). When that node is broken, or when the nodes that joined took none
// of the allocations maxVain times in a row, the group is given up until
//
//   - the job changes,
//   - what decides the nodes of the group changes (templateOf): its image, say,
//   - a node that was added for the task group takes an allocation of it after all,
//   - the maximum of the group or of its pool is raised.
//
// Then, and in each further group that is tried once one was given up, one node is added
// first, and more when it takes an allocation. So work that fits
// nowhere costs one node for each further group, not all that it would need.
//
// Only the nodes that were added for the work say whether more of them help. An allocation
// on an older node says nothing of that: the machines that are made now can differ from it
// under the same template, and work that fails is placed there again and again.
//
// The records are kept in status.raisedFor of the node group, so a new leader goes on
// with them.

const (
	// stuckAfter is how long a node that joined for blocked work may stay without
	// any work before it counts as one that the work cannot use: the scheduler tries
	// blocked work again when a node joins, which takes a moment.
	stuckAfter = 2 * time.Minute

	// maxVain is how many times in a row nodes may be added for work that gets no
	// place on them, because others took them.
	maxVain = 5

	// forgetAfter is how long work must not have been blocked before what is known
	// of it is dropped: while the scheduler tries it, it is not blocked for a moment.
	forgetAfter = 10 * time.Minute

	// raisedForKey is the field of the status with the records, and maxRaisedFor
	// the most it holds, those that were given up first.
	raisedForKey = "raisedFor"
	maxRaisedFor = 100
)

// blockedWork is the task group that blocked work is of.
type blockedWork struct {
	namespace, job, group string
}

func workOf(u Unplaced) blockedWork {
	return blockedWork{namespace: u.Namespace, job: u.Job, group: u.Group}
}

// raisedFacts are the fields of a raisedRecord that are kept in the status.
type raisedFacts struct {
	jobIndex uint64 // the JobModifyIndex of the job
	index    uint64 // the index of the state when the group was raised or given up
	newFrom  uint64 // a node that joined after this index was added for the work, and none of them had taken any
	want     int64  // the scale the group was raised to
	limit    int64  // the maximum of the group then, with that of its pool
	vain     int64  // raises in a row whose nodes took none of the work
	isStuck  bool   // the group is given up for the work
	isTrial  bool   // one node at a time, until one of them takes an allocation
	template string // what decided the nodes then (templateOf)

	// unblocked is since when the work has not been blocked any more, in seconds, once that is
	// stuckAfter ago; 0 otherwise. The record is dropped after forgetAfter.
	unblocked int64
}

// raisedRecord is what a node group was last raised to for blocked work, and whether
// that helped.
type raisedRecord struct {
	raisedFacts

	asked *Unplaced // the work in the last look of this leader that found it blocked

	read    time.Time // when this leader read the record, zero when it made it
	seen    time.Time // the last look that found the work blocked
	blocked time.Time // since when it has been blocked without a break
	waiting time.Time // since when it has been waiting for the scheduler to try the new nodes

	// These are found out at each look.
	isPlaced  bool // a node that joined after newFrom took an allocation after index
	hasJoined bool // a node of the group joined after index
	idle      idleNodes
}

// idleNodes says which nodes that joined after a raise are without work.
type idleNodes int

const (
	idleNone     idleNodes = iota
	idleNew                // one is, for less than stuckAfter
	idleUnsound            // one has been longer, but it is broken
	idleLongTime           // one has been longer
)

// templateOf returns a short sum of what decides the nodes that are made for a group:
// the provider, its group there, the node block, the class, and the generation with which
// a person asks for new nodes.
func templateOf(spec map[string]any) string {
	return shortSum([]any{spec["provider"], spec["group"], spec["node"], spec["node_class"], asMap(spec["rolling"])["generation"]})
}

// readRaised loads the records of the groups that this leader has not read yet, and
// looks at what became of the nodes of each.
func (d *demandRun) readRaised() {
	r := d.r
	for _, g := range d.groups {
		if !r.raisedRead[g.name] {
			r.raisedRead[g.name] = true
			for work, facts := range parseRaisedFor(g.raisedDoc) {
				rec := &raisedRecord{raisedFacts: facts, read: d.now}
				if facts.unblocked > 0 {
					rec.seen = earliest(time.Unix(facts.unblocked, 0), d.now)
				}
				d.setRaised(work, g.name, rec)
			}
			r.noPlaceFor[g.name] = parseNoPlaceFor(g.noPlaceDoc)
		}
		for work, rec := range r.raisedIn(g.name) {
			d.lookAt(g, work, rec)
		}
	}
}

// raisedIn returns the records of a node group by the work.
func (r *runner) raisedIn(group string) map[blockedWork]*raisedRecord {
	out := map[blockedWork]*raisedRecord{}
	for work, byGroup := range r.raisedFor {
		if rec := byGroup[group]; rec != nil {
			out[work] = rec
		}
	}
	return out
}

func (d *demandRun) setRaised(work blockedWork, group string, rec *raisedRecord) {
	byGroup := d.r.raisedFor[work]
	if byGroup == nil {
		byGroup = map[string]*raisedRecord{}
		d.r.raisedFor[work] = byGroup
	}
	if rec.seen.IsZero() {
		rec.seen = d.now
	}
	if rec.blocked.IsZero() {
		rec.blocked = d.now
	}
	byGroup[group] = rec
}

// lookAt finds out what the nodes that joined after the raise are used for.
func (d *demandRun) lookAt(g *demandGroup, work blockedWork, rec *raisedRecord) {
	isOnAny, isOnNew := d.placedSince(g, work, rec)
	rec.isPlaced, rec.hasJoined, rec.idle = isOnNew, false, idleNone
	if isOnAny && rec.asked != nil {
		d.gotPlace(g, *rec.asked, isOnNew)
	}
	for _, node := range g.members {
		if node.CreateIndex <= rec.index {
			break // the newest come first
		}
		rec.hasJoined = true
		idle, ok := d.emptyFor(g, node)
		switch {
		case !ok:
		case idle < stuckAfter:
			rec.idle = max(rec.idle, idleNew)
		case isSound(node):
			rec.idle = idleLongTime
		default:
			rec.idle = max(rec.idle, idleUnsound)
		}
	}
}

// placedSince reports whether an allocation of the work was placed on a node of the group
// after the index of the record, whatever became of it, and whether that was on one of the
// nodes that were added for the work.
func (d *demandRun) placedSince(g *demandGroup, work blockedWork, rec *raisedRecord) (isOnAny, isOnNew bool) {
	allocs, err := d.r.deps.State().AllocsByJob(nil, work.namespace, work.job, false)
	if err != nil {
		return false, false
	}
	for _, alloc := range allocs {
		if alloc.TaskGroup == work.group && alloc.CreateIndex > rec.index {
			joined, ok := g.memberIndex(alloc.NodeID)
			isOnAny, isOnNew = isOnAny || ok, isOnNew || ok && joined > rec.newFrom
		}
	}
	return isOnAny, isOnNew
}

// memberIndex returns the CreateIndex of the node, and whether it is one of the group.
func (g *demandGroup) memberIndex(nodeID string) (uint64, bool) {
	if g.memberIDs == nil {
		g.memberIDs = make(map[string]uint64, len(g.members))
		for _, node := range g.members {
			g.memberIDs[node.ID] = node.CreateIndex
		}
	}
	index, ok := g.memberIDs[nodeID]
	return index, ok
}

// limitOf returns the scale the group can have within its maximum and that of its
// pool alone.
func (d *demandRun) limitOf(g *demandGroup) int64 {
	if most := d.cfg.pool(g.pool).MaxNodes; most > 0 {
		return min(g.max, int64(most))
	}
	return g.max
}

// tried looks at the records of blocked work in the groups. It returns a group whose nodes have
// just joined: the scheduler is still to try the work on them, and the group keeps
// them meanwhile.
func (d *demandRun) tried(item *demandItem, among []*demandGroup) *demandGroup {
	var waiting *demandGroup
	byGroup := d.r.raisedFor[workOf(item.Unplaced)]
	for _, g := range among {
		rec := byGroup[g.name]
		if rec == nil {
			continue
		}
		if rec.jobIndex != item.JobIndex {
			if !rec.wasNoHelp() {
				delete(byGroup, g.name)
				continue
			}
			// The nodes that did not help are still there, and most changes of a job
			// have nothing to do with it.
			rec.jobIndex = item.JobIndex
			d.startAgain(rec)
		}
		if d.now.Sub(rec.seen) >= stuckAfter {
			rec.blocked, rec.waiting = d.now, time.Time{}
		}
		rec.seen, rec.asked = d.now, &item.Unplaced
		if d.judge(g, rec, item) {
			waiting = g
		}
	}
	return waiting
}

// wasNoHelp reports whether no node of the last raise took any of the work.
func (rec *raisedRecord) wasNoHelp() bool {
	return rec.isTrial || rec.isStuck || rec.hasJoined && !rec.isPlaced
}

// countFrom lets only what happens after the index count. The nodes that were added until
// then stay those for the work, unless one of them took some: then they are known, and only
// later ones tell something new.
func (rec *raisedRecord) countFrom(index uint64) {
	if rec.isPlaced {
		rec.newFrom = index
	}
	rec.index, rec.isPlaced, rec.hasJoined = index, false, false
}

// startAgain forgets what became of the nodes, as something else is tried now: with one
// node when the last ones did not help.
func (d *demandRun) startAgain(rec *raisedRecord) {
	rec.isTrial = rec.wasNoHelp()
	rec.countFrom(d.index)
	rec.isStuck, rec.vain, rec.idle = false, 0, idleNone
	rec.waiting, rec.blocked = time.Time{}, d.now
}

// stillBlocked notes that the work is blocked in this look, for which no node is asked
// for a reason of its own: its records are kept.
func (d *demandRun) stillBlocked(item *demandItem) {
	for _, rec := range d.r.raisedFor[workOf(item.Unplaced)] {
		if rec.jobIndex == item.JobIndex {
			rec.seen = d.now
		}
	}
}

// judge decides whether the group is given up for the work, or tried again, and
// reports whether the scheduler is still to try the work on the nodes that joined.
func (d *demandRun) judge(g *demandGroup, rec *raisedRecord, item *demandItem) bool {
	if rec.template != g.template {
		// What the nodes of the earlier template did says nothing of the next ones.
		if isKnown := rec.template != ""; isKnown {
			d.startAgain(rec)
			rec.newFrom = d.index
		}
		rec.template = g.template
	}
	if limit := d.limitOf(g); rec.isStuck {
		if rec.isPlaced || limit > rec.limit {
			rec.countFrom(d.index)
			rec.isStuck, rec.isTrial, rec.vain = false, true, 0
			rec.limit = max(rec.limit, limit)
		}
		return false
	}
	if rec.isPlaced {
		rec.vain, rec.isTrial = 0, false
	}

	isRefused := rec.idle == idleLongTime || rec.idle == idleUnsound && !rec.isPlaced
	isVain := rec.hasJoined && !rec.isPlaced && rec.idle == idleNone && g.pending == 0 && rec.vain >= maxVain-1
	switch {
	case slices.Contains(item.IneligibleGroups, g.name):
		// The scheduler says it itself: the nodes that joined are of a kind that
		// cannot take the work.
		if rec.hasJoined {
			d.giveUp(g, rec, item, isSound(g.members[0]))
		}
		return false
	case isVain, isRefused && d.now.Sub(rec.blocked) >= stuckAfter:
		d.giveUp(g, rec, item, rec.idle == idleLongTime)
		return false
	case !isRefused && rec.idle != idleNew:
		rec.waiting = time.Time{}
		return false
	}
	// Nodes that join one after the other for others must not hold the work up.
	if rec.waiting.IsZero() {
		rec.waiting = d.now
	}
	return d.now.Sub(rec.waiting) < stuckAfter
}

// giveUp notes that the nodes of the group do not help the work. From now on only
// what is placed later counts. hadNode says that a sound node was there for it.
func (d *demandRun) giveUp(g *demandGroup, rec *raisedRecord, item *demandItem, hadNode bool) {
	if hadNode {
		d.noteNoPlace(g, item.Unplaced)
		d.startAgain(rec)
		return
	}
	rec.countFrom(d.index)
	rec.isStuck = true
}

// givenUp says why the group is given up for the work; "" when it is not.
func (d *demandRun) givenUp(g *demandGroup, item *demandItem) string {
	rec := d.r.raisedFor[workOf(item.Unplaced)][g.name]
	if rec == nil || !rec.isStuck {
		if g.pending > 0 || rec != nil && rec.hasJoined {
			return "" // the scheduler is still to use the node that was added again
		}
		return d.hadNoPlace(g, item.Unplaced)
	}
	return fmt.Sprintf("the node group %s was raised to %d nodes for it, they joined, and the scheduler still "+
		"cannot place it: a check that the new nodes fail as well is likely, so no node of the group is added for it "+
		"until its job, the template or the maximum of the group changes, or a node that was added for it takes an allocation of it",
		g.name, rec.want)
}

// mayOpen returns how many nodes this look may add to the group for the work: -1 for
// any number, and one at a time while it is a trial.
func (d *demandRun) mayOpen(g *demandGroup, item *demandItem) int {
	rec := d.r.raisedFor[workOf(item.Unplaced)][g.name]
	known, tried := d.noPlace(g, item.Unplaced)
	switch {
	case known == placeUnknown && !d.isTrial(g, rec, item):
		return -1
	case g.pending > 0:
		return 0 // that node tells
	case known != placeUnknown && !d.mayRetry(tried):
		return 0
	case rec != nil && !rec.hasJoined && countReady(g.members) > g.spec:
		// An earlier node is on its way out. With a higher scale it would stay, and no
		// new one would join.
		return 0
	}
	return 1
}

// isTrial reports whether what the nodes did for the work until now asks for one node
// first: those of the group, or of another one when this one was not raised for it. The
// first one is a trial as well when each node that is there has something broken.
func (d *demandRun) isTrial(g *demandGroup, rec *raisedRecord, item *demandItem) bool {
	if rec != nil {
		return rec.isTrial
	}
	if !slices.ContainsFunc(g.members, isReadySound) {
		return true
	}
	byGroup := d.r.raisedFor[workOf(item.Unplaced)]
	return slices.ContainsFunc(d.groups, func(other *demandGroup) bool {
		known, _ := d.noPlace(other, item.Unplaced)
		return known == placeNone || byGroup[other.name] != nil && byGroup[other.name].isStuck
	})
}

// openedWork is work that nodes were opened for in this look. first is the number of
// the first of them among all that were opened in the group, from 1.
type openedWork struct {
	item  *demandItem
	first int64
}

// noteOpened notes that the last node of the group was opened for the work.
func (g *demandGroup) noteOpened(item *demandItem) {
	if g.openedFor == nil {
		g.openedFor = map[blockedWork]openedWork{}
	}
	work := workOf(item.Unplaced)
	if _, ok := g.openedFor[work]; !ok {
		g.openedFor[work] = openedWork{item: item, first: g.opened()}
	}
}

// noteWork notes that the group was raised to want, by add nodes, for the work that
// opened nodes. A limit can make add less than what was opened: the work whose nodes
// are not among them was raised for nothing yet.
func (d *demandRun) noteWork(g *demandGroup, add, want int64) {
	for work, opened := range g.openedFor {
		if opened.first > add {
			continue
		}
		item := opened.item
		rec := &raisedRecord{asked: &item.Unplaced, raisedFacts: raisedFacts{jobIndex: item.JobIndex, index: d.index, newFrom: d.index,
			want: want, limit: d.limitOf(g), template: g.template}}
		rec.isTrial = d.mayOpen(g, item) >= 0
		if old := d.r.raisedFor[work][g.name]; old != nil {
			rec.vain, rec.seen, rec.blocked = old.vain, old.seen, old.blocked
			if !old.isPlaced {
				rec.newFrom = old.newFrom
			}
			if old.hasJoined && !old.isPlaced {
				rec.vain++
				rec.isTrial = true
			}
		}
		d.setRaised(work, g.name, rec)
		d.noteTried(g, item.Unplaced)
	}
}

// forgetWork drops what is known of work that has not been blocked for a while. Just after a new
// leader began the scheduler may still be to say that it is.
func (d *demandRun) forgetWork() {
	for work, byGroup := range d.r.raisedFor {
		maps.DeleteFunc(byGroup, func(_ string, rec *raisedRecord) bool {
			return d.now.Sub(rec.seen) >= forgetAfter && d.now.Sub(rec.read) >= ownLook
		})
		if len(byGroup) == 0 {
			delete(d.r.raisedFor, work)
		}
	}
	for _, g := range d.groups {
		for _, rec := range d.r.raisedIn(g.name) {
			if rec.unblocked = 0; d.now.Sub(rec.seen) >= stuckAfter {
				rec.unblocked = rec.seen.Unix()
			}
		}
	}
}

// writeKept writes what is kept in the status of the groups where it changed: the
// records of the blocked work, the work that found no place on an empty node, what is known of
// its refusal, and its waits.
func (d *demandRun) writeKept() {
	d.r.dropWaits(d.groups)
	for _, g := range d.groups {
		g.waits.endLook()
		obj, err := d.r.groupObject(g)
		if err != nil || obj == nil {
			continue
		}
		fields := map[string]any{}
		doc := raisedForDoc(d.r.raisedIn(g.name))
		have, _ := obj.Status[raisedForKey].([]any)
		if !maps.Equal(parseRaisedFor(have), parseRaisedFor(doc)) {
			fields[raisedForKey] = nil
			if len(doc) > 0 {
				fields[raisedForKey] = doc
			}
		}
		doc = noPlaceForDoc(d.r.noPlaceFor[g.name])
		have, _ = obj.Status[noPlaceForKey].([]any)
		if !slices.Equal(parseNoPlaceFor(have), parseNoPlaceFor(doc)) {
			fields[noPlaceForKey] = nil
			if len(doc) > 0 {
				fields[noPlaceForKey] = doc
			}
		}
		if refused := g.refusal.doc(); !maps.Equal(parseRefusal(obj.Status).doc(), refused) {
			fields[refusalKey] = nil
			if refused != nil {
				fields[refusalKey] = refused
			}
		}
		if doc, isChanged := g.waits.doc(obj.Status, d.index); isChanged {
			fields[waitsKey] = nil
			if doc != nil {
				fields[waitsKey] = doc
			}
		}
		if len(fields) == 0 {
			continue
		}
		if err := d.r.writeGroupStatus(obj, fields); err != nil {
			d.r.logger.Warn("failed to write what is known of the nodes of a node group", "node_group", g.name, "error", err)
		}
	}
}

// raisedForDoc builds status.raisedFor.
func raisedForDoc(records map[blockedWork]*raisedRecord) []any {
	works := slices.SortedFunc(maps.Keys(records), func(a, b blockedWork) int {
		if stuck := records[a].isStuck; stuck != records[b].isStuck {
			if stuck {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(a.namespace, b.namespace), strings.Compare(a.job, b.job), strings.Compare(a.group, b.group))
	})
	var out []any
	for _, work := range works[:min(len(works), maxRaisedFor)] {
		rec := records[work]
		doc := map[string]any{
			"namespace": work.namespace, "job": work.job, "group": work.group,
			"jobModifyIndex": float64(rec.jobIndex), "index": float64(rec.index), "newFrom": float64(rec.newFrom),
			"replicas": float64(rec.want), "limit": float64(rec.limit),
		}
		if rec.template != "" {
			doc["template"] = rec.template
		}
		if rec.vain > 0 {
			doc["vain"] = float64(rec.vain)
		}
		if rec.isTrial {
			doc["trial"] = true
		}
		if rec.isStuck {
			doc["stuck"] = true
		}
		if rec.unblocked > 0 {
			doc["unblocked"] = time.Unix(rec.unblocked, 0).UTC().Format(time.RFC3339)
		}
		out = append(out, doc)
	}
	return out
}

// parseRaisedFor reads status.raisedFor.
func parseRaisedFor(list []any) map[blockedWork]raisedFacts {
	out := map[blockedWork]raisedFacts{}
	for _, raw := range list {
		doc := asMap(raw)
		work := blockedWork{namespace: asString(doc["namespace"]), job: asString(doc["job"]), group: asString(doc["group"])}
		if work.job == "" || work.group == "" {
			continue
		}
		facts := raisedFacts{
			jobIndex: uint64(asInt(doc["jobModifyIndex"])), index: uint64(asInt(doc["index"])),
			newFrom: uint64(asInt(doc["newFrom"])), want: asInt(doc["replicas"]), limit: asInt(doc["limit"]), vain: asInt(doc["vain"]),
			template: asString(doc["template"]),
		}
		facts.isTrial, _ = doc["trial"].(bool)
		facts.isStuck, _ = doc["stuck"].(bool)
		if at, err := time.Parse(time.RFC3339, asString(doc["unblocked"])); err == nil {
			facts.unblocked = max(at.Unix(), 0)
		}
		out[work] = facts
	}
	return out
}
