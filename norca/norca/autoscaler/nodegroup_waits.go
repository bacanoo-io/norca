// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The waits of a node group: what must have been so for a while before something is done, as a
// node that nothing needs, or a node that joined and stays without work. A new leader goes on
// with them (status.waits). Otherwise a wait that is longer than the time of a leader would
// never end.
//
// At each look goOn says that a wait goes on. One that is not named in a look is over, so there
// is no other place that ends them, but for restart and stop.
//
// The status says how long each wait had lasted when it was written, not since when it is on. So
// that time is counted by the clock of the leader that saw it. Only the time from the write to
// the first look of the new leader is between two clocks: waitsRenewed of it counts at most, and
// after waitsKept all begin again, as nobody can say what was in between.
//
// The leader works on a copy, so that a wait that comes and goes is not a write each time:
//
//   - one that ended or began again is taken out of the status at once, and nothing is added: the
//     status never says that a wait has lasted longer than it did;
//   - once in waitsRenewed all that go on are written, but for those that began just now. A new
//     leader does so in its second look, when it has seen for waitsSeen what goes on.

const (
	// waitsKey is the field of the status with the waits.
	waitsKey = "waits"

	waitsRenewed = 5 * time.Minute
	waitsKept    = 10 * time.Minute

	// waitsSeen is how long a wait must have lasted before it is written.
	waitsSeen = 30 * time.Second

	// maxWaits is the most that the status holds, those that have lasted longest.
	maxWaits = 100
)

// The waits. Those with a slash are followed by what they are for: a node, or a sum of the work.
const (
	waitUnready   = "unready"    // fewer than half of the nodes are ready
	waitUnneeded  = "unneeded"   // the group has a node too many
	waitEmpty     = "empty/"     // a node that joined for work has none
	waitStandby   = "standby/"   // a node that stands by is there; not in the status (readySince)
	waitRefused   = "refused/"   // the own nodes refuse the work
	waitBlocked   = "blocked/"   // the work is blocked
	waitForSched  = "waiting/"   // the scheduler is to try the new nodes for the work
	waitUnblocked = "unblocked/" // the work is not blocked any more

	// waitStays is no wait, but when it was found that a node cannot go: the next check looks at
	// the others first. An old time does no harm, so a new one can wait for the next write.
	waitStays = "stays/"
)

type waitEntry struct {
	since time.Time
	look  time.Time // the last look in which it went on
}

// waits are those of one node group.
type waits struct {
	objectID string
	now      time.Time
	index    uint64 // of the state in this look
	byKey    map[string]*waitEntry
	// stored are the waits of the status with their start by the clock of this leader, and
	// renewed is when it last wrote all of them.
	stored  map[string]time.Time
	renewed time.Time
	read    time.Time // the first look of this leader at the group
}

// waitsOf returns the waits of the group for this look. A leader reads them once, and knows
// after that what it wrote.
func (r *runner) waitsOf(g *demandGroup, obj *structs.CustomObject, index uint64, now time.Time) *waits {
	w := r.waits[g.name]
	if w == nil || w.objectID != obj.ID {
		w = readWaits(obj, now)
		// The node too many could be another one now.
		if last := uint64(max(asInt(asMap(obj.Status[waitsKey])["index"]), 0)); slices.ContainsFunc(g.members,
			func(node *structs.Node) bool { return node.CreateIndex > last }) {
			w.stop(waitUnneeded)
		}
		r.waits[g.name] = w
	}
	w.now, w.index = now, index
	return w
}

func readWaits(obj *structs.CustomObject, now time.Time) *waits {
	w := &waits{objectID: obj.ID, now: now, read: now, byKey: map[string]*waitEntry{}, stored: map[string]time.Time{},
		renewed: now.Add(waitsSeen - waitsRenewed)}
	doc := asMap(obj.Status[waitsKey])
	at, err := time.Parse(time.RFC3339, asString(doc["at"]))
	if err != nil {
		return w
	}
	gap := now.Sub(at)
	for key, seconds := range asMap(doc["seconds"]) {
		lasted := time.Duration(max(asInt(seconds), 0))*time.Second + min(max(gap, 0), waitsRenewed)
		w.stored[key] = now.Add(-lasted)
		if gap <= waitsKept {
			w.byKey[key] = &waitEntry{since: w.stored[key]}
		}
	}
	return w
}

// goOn says that the wait goes on in this look, or begins, and returns how long it has lasted.
func (w *waits) goOn(key string) time.Duration {
	since, ok := w.since(key)
	if !ok {
		since = w.now
	}
	w.set(key, since)
	return w.now.Sub(since)
}

// goOnFrom is goOn. When the wait is on at the first look of this leader at the group, first says
// since when.
func (w *waits) goOnFrom(key string, first func() time.Time) time.Duration {
	if _, ok := w.since(key); !ok && w.now.Equal(w.read) {
		w.set(key, first())
	}
	return w.goOn(key)
}

// restart lets the wait begin again, now.
func (w *waits) restart(key string) { w.set(key, w.now) }

// set says that the wait goes on in this look, and since when it is on.
func (w *waits) set(key string, since time.Time) {
	w.byKey[key] = &waitEntry{since: since, look: w.now}
}

// stop ends the wait.
func (w *waits) stop(key string) { delete(w.byKey, key) }

// since returns since when the wait is on, false when it is not.
func (w *waits) since(key string) (time.Time, bool) {
	if e := w.byKey[key]; e != nil {
		return e.since, true
	}
	return time.Time{}, false
}

// endLook drops the waits that did not go on in this look.
func (w *waits) endLook() {
	maps.DeleteFunc(w.byKey, func(_ string, e *waitEntry) bool { return !e.look.Equal(w.now) })
}

// isStored reports whether the status has the wait as it is.
func (w *waits) isStored(key string) bool {
	since, ok := w.stored[key]
	e := w.byKey[key]
	return ok && e != nil && e.since.Sub(since).Abs() < time.Second
}

// isWrong reports whether the status has a wait that ended or began again.
func (w *waits) isWrong() bool {
	for key := range w.stored {
		if !isStay(key) && !w.isStored(key) {
			return true
		}
	}
	return false
}

// isToRenew reports whether it is time to write all waits, and there is something to write.
func (w *waits) isToRenew() bool {
	if w.now.Sub(w.renewed) < waitsRenewed {
		return false
	}
	for key := range w.stored {
		if !w.isStored(key) {
			return true
		}
	}
	for key, e := range w.byKey {
		if isStandby(key) {
			continue
		}
		if isStay(key) && !w.isStored(key) || !isStay(key) && w.now.Sub(e.since) >= waitsSeen {
			return true
		}
	}
	return false
}

// toWrite returns what the status is to hold when it is to be written now, or is written
// anyway. The caller calls written after that.
func (w *waits) toWrite(isWritten bool) (doc any, written func(), ok bool) {
	isRenewal := w.isToRenew()
	if !isWritten && !isRenewal && !w.isWrong() {
		return nil, nil, false
	}
	doc, stored := w.next(isRenewal)
	return doc, func() {
		w.stored = stored
		if isRenewal {
			w.renewed = w.now
		}
	}, true
}

// next returns what the status is to hold: a new document, nil without a wait, and the waits
// that are in it.
func (w *waits) next(isRenewal bool) (doc any, stored map[string]time.Time) {
	var keys []string
	for key, e := range w.byKey {
		if !isStandby(key) && (isStay(key) || w.isStored(key) || isRenewal && w.now.Sub(e.since) >= waitsSeen) {
			keys = append(keys, key)
		}
	}
	// The waits first, the longest one first, and then the checks, the last one first.
	slices.SortFunc(keys, func(a, b string) int {
		order := w.byKey[a].since.Compare(w.byKey[b].since)
		switch {
		case isStay(a) && isStay(b):
			order = -order
		case isStay(a):
			order = 1
		case isStay(b):
			order = -1
		}
		return cmp.Or(order, strings.Compare(a, b))
	})
	stored = map[string]time.Time{}
	seconds := map[string]any{}
	for _, key := range keys[:min(len(keys), maxWaits)] {
		stored[key] = w.byKey[key].since
		seconds[key] = float64(w.now.Sub(stored[key]) / time.Second)
	}
	if len(seconds) == 0 {
		return nil, stored
	}
	return map[string]any{"at": w.now.UTC().Format(time.RFC3339), "index": float64(w.index), "seconds": seconds}, stored
}

func isStandby(key string) bool { return strings.HasPrefix(key, waitStandby) }

func isStay(key string) bool { return strings.HasPrefix(key, waitStays) }

// shortID is a node ID as it is in the key of a wait.
func shortID(nodeID string) string { return nodeID[:min(len(nodeID), 13)] }

// sum is work as it is in the key of a wait.
func (work blockedWork) sum() string { return shortSum([]string{work.namespace, work.job, work.group}) }
