// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"maps"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The waits of a node group: what must have been so for a while before something is done, as a
// node that nothing needs, or a node that joined and stays without work. At each look goOn says
// that a wait goes on. One that is not named in a look is over, so there is no other place that
// ends them, but for restart and stop.
//
// Without a leader nobody places work, no operator can write, and no node is taken for down. So
// that time is none in which somebody could act, and a new leader does nothing on what it knows
// from the time before until it has seen the same for ownLook itself. That is also as long as
// most of the waits are, so these begin again with each leader. Only what takes longer, or what
// is so for good once it was found, is in the status:
//
//   - unneeded: since when the group has had a node too many. A new leader goes on with it, and
//     acts on it after ownLook (hasLooked). Otherwise a group would never be lowered when leaders
//     change more often than unneeded_for;
//   - unready: since when the nodes of the group have been missing, once that is long enough;
//   - the refusal of the provider (nodegroup_refused.go), and since when work is not blocked any
//     more (demand_raised.go), have their own place there.
//
// A wait is written once, when it has lasted for ownLook, and taken out as soon as it ended. So
// one that comes and goes is not a write each time, and a state that does not change is none
// at all. The time is by the clock of the leader that wrote it. One that has not come yet counts
// as now, so clocks that differ make a wait shorter or longer by as much.

const (
	// waitsKey is the field of the status with the waits.
	waitsKey = "waits"

	// ownLook is how long a new leader looks for itself before it acts on a stored time. Leaders
	// that change each 5 minutes still come to act.
	ownLook = 2 * time.Minute
)

// The waits. Those with a slash are followed by what they are for: a node, or a sum of the work.
const (
	waitUnready  = "unready"  // fewer than half of the nodes are ready
	waitUnneeded = "unneeded" // the group has a node too many
	waitUnmade   = "unmade/"  // nobody makes the nodes of the template
	waitEmpty    = "empty/"   // a node that joined for work has none
	waitStandby  = "standby/" // a node that stands by is there
	waitRefused  = "refused/" // the own nodes refuse the work
)

// storedWaits are those that the status has.
var storedWaits = []string{waitUnready, waitUnneeded}

type waitEntry struct {
	since time.Time
	seen  time.Time // the first look of this leader in which it was on
	look  time.Time // the last look in which it went on
	// isRead says that the status had it when this leader began.
	isRead bool
}

// waits are those of one node group.
type waits struct {
	objectID string
	now      time.Time
	read     time.Time // the first look of this leader at the group
	byKey    map[string]*waitEntry
}

// waitsOf returns the waits of the group for this look. A leader reads them once.
func (r *runner) waitsOf(g *demandGroup, obj *structs.CustomObject, now time.Time) *waits {
	w := r.waits[g.name]
	if w == nil || w.objectID != obj.ID {
		w = readWaits(obj, now)
		// Without its nodes the group does not wait to be lowered. So one that joined after
		// that was written says that the wait was broken, and nobody saw it.
		if last := uint64(max(asInt(asMap(obj.Status[waitsKey])["index"]), 0)); slices.ContainsFunc(g.members,
			func(node *structs.Node) bool { return node.CreateIndex > last }) {
			w.stop(waitUnneeded)
		}
		r.waits[g.name] = w
	}
	w.now = now
	return w
}

// dropWaits drops the waits of the groups that are gone, and ends those of the groups that the
// autoscaler does not look at any more: when it does again, nobody saw what was in between.
func (r *runner) dropWaits(groups []*demandGroup) {
	for name, w := range r.waits {
		if slices.ContainsFunc(groups, func(g *demandGroup) bool { return g.name == name }) {
			continue
		}
		clear(w.byKey)
		obj, err := r.deps.State().CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", name)
		if err == nil && obj == nil {
			delete(r.waits, name)
		}
	}
}

func readWaits(obj *structs.CustomObject, now time.Time) *waits {
	w := &waits{objectID: obj.ID, now: now, read: now, byKey: map[string]*waitEntry{}}
	for key, since := range parseWaits(obj.Status) {
		w.byKey[key] = &waitEntry{since: earliest(since, now), isRead: true}
	}
	return w
}

// parseWaits reads status.waits.
func parseWaits(status map[string]any) map[string]time.Time {
	out := map[string]time.Time{}
	doc := asMap(status[waitsKey])
	for _, key := range storedWaits {
		if since, err := time.Parse(time.RFC3339, asString(doc[key])); err == nil {
			out[key] = since
		}
	}
	return out
}

// goOn says that the wait goes on in this look, or begins, and returns how long it has lasted.
func (w *waits) goOn(key string) time.Duration {
	return w.goOnFrom(key, func() time.Time { return w.now })
}

// goOnFrom is goOn. When the wait is on at the first look of this leader at the group, and the
// status does not have it, first says since when.
func (w *waits) goOnFrom(key string, first func() time.Time) time.Duration {
	e := w.byKey[key]
	if e == nil {
		e = &waitEntry{since: w.now}
		if w.now.Equal(w.read) {
			e.since = first()
		}
		w.byKey[key] = e
	}
	if e.seen.IsZero() {
		e.seen = w.now
	}
	e.look = w.now
	return w.now.Sub(e.since)
}

// hasLooked reports whether this leader has seen for long enough itself that the wait goes on, to
// act on it when it is to last that long.
func (w *waits) hasLooked(key string, long time.Duration) bool {
	e := w.byKey[key]
	return e != nil && w.now.Sub(e.seen) >= min(ownLook, long)
}

// isOn reports whether the wait was on at the last look.
func (w *waits) isOn(key string) bool { return w.byKey[key] != nil }

// stop ends the wait.
func (w *waits) stop(key string) { delete(w.byKey, key) }

// endLook drops the waits that did not go on in this look.
func (w *waits) endLook() {
	maps.DeleteFunc(w.byKey, func(_ string, e *waitEntry) bool { return !e.look.Equal(w.now) })
}

// doc builds status.waits, and reports whether it differs from the status in more than the index,
// which is that of the state at the last write.
func (w *waits) doc(status map[string]any, index uint64) (doc map[string]any, isChanged bool) {
	stored := parseWaits(status)
	doc = map[string]any{}
	for _, key := range storedWaits {
		since, isStored := stored[key]
		if e := w.byKey[key]; e != nil && (e.isRead || w.now.Sub(e.since) >= ownLook) {
			doc[key] = e.since.UTC().Format(time.RFC3339)
			isChanged = isChanged || !isStored || !since.Equal(e.since.Truncate(time.Second))
			continue
		}
		isChanged = isChanged || isStored
	}
	if len(doc) == 0 {
		return nil, isChanged || status[waitsKey] != nil
	}
	doc["index"] = float64(index)
	return doc, isChanged
}
