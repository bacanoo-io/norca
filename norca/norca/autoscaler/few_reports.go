// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The usage of a few allocations can stand for a whole group: after a pause of
// all reports the first node that reports again was all there was, and its low use
// took 8 instances down to 1. So a count is lowered only on the usage of at least
// half of the allocations that ran. It is raised on any: that costs some instances
// for a while, and holding it can cost the service.

// maxReportGap bounds the time a client says its report covers.
const maxReportGap = 5 * time.Minute

// allocSpan is a time in which each report of a node measured the same number of
// allocations of a task group: from the bucket that starts at first to the one that
// starts at last (Unix nanoseconds). A node has one for as long as the number does
// not change and its reports come without a gap.
type allocSpan struct {
	first, last int64
	allocs      int
}

// addAllocs notes how many allocations a report of a node measured in the bucket
// that starts at start. gap is the longest time between two reports of a node that
// follow each other; spans that ended before cutoff are dropped.
func (gu *groupUsage) addAllocs(node string, start, gap, cutoff int64, allocs int) {
	spans := gu.nodes[node]
	if n := len(spans); n > 0 {
		last := &spans[n-1]
		switch {
		case start < last.last:
			return
		case allocs == last.allocs && start-last.last <= gap:
			last.last = start
			return
		case start == last.last && allocs < last.allocs:
			return
		case start == last.first:
			last.allocs = allocs
			return
		}
	}
	kept := spans[:0]
	for _, s := range spans {
		if s.last >= cutoff {
			kept = append(kept, s)
		}
	}
	if gu.nodes == nil {
		gu.nodes = map[string][]allocSpan{}
	}
	gu.nodes[node] = append(kept, allocSpan{first: start, last: start, allocs: allocs})
}

// dropStaleNodes frees the nodes whose last report is older than cutoff (Unix
// nanoseconds).
func (gu *groupUsage) dropStaleNodes(cutoff int64) {
	for node, spans := range gu.nodes {
		if spans[len(spans)-1].last < cutoff {
			delete(gu.nodes, node)
		}
	}
}

// reporting returns how many allocations of a task group the usage reported in
// [from, to] comes from: of each node the largest number of its reports, added up.
// appOnly tells that a node reported application values of allocations it did not
// measure; how many those are no report says. The range is limited to the window. It
// is false when the collector took no reports in the range itself: the range ended
// before this leader started, or before the window.
func (c *usageCollector) reporting(now time.Time, key targetKey, from, to time.Time) (allocs int, appOnly, ok bool) {
	c.l.Lock()
	defer c.l.Unlock()
	if !c.active || !to.After(c.liveSince) || !to.After(now.Add(-c.window)) {
		return 0, false, false
	}
	gu := c.groups[key]
	if gu == nil {
		return 0, false, true
	}
	fromNano, toNano := c.rangeLocked(now, from, to)
	width := int64(c.bucketWidth)
	for _, spans := range gu.nodes {
		most := 0
		for _, s := range spans {
			if s.last+width > fromNano && s.first <= toNano {
				most = max(most, s.allocs)
			}
		}
		allocs += most
	}
	return allocs, gu.lastAppOnly >= fromNano, true
}

// reportShare is how many allocations a value comes from, and how many ran on
// average in the time it was measured.
type reportShare struct {
	reporting int
	running   float64
}

// isFew reports whether the value comes from less than half of what ran.
func (s *reportShare) isFew() bool {
	return s != nil && 2*float64(s.reporting) < s.running
}

func (s *reportShare) String() string {
	return fmt.Sprintf("%d of %s allocations", s.reporting, s.runningText())
}

// runningText is the average with at most one digit after the point.
func (s *reportShare) runningText() string {
	return strconv.FormatFloat(math.Round(s.running*10)/10, 'f', -1, 64)
}

// shareOf returns how many allocations the value of a query comes from; nil for a
// value that is not measured on allocations, and when the number is not known. Of a
// range beyond the window of the leader the part within the window counts. The range
// holds at least two reports of a node: an instant query sees only the nodes that
// reported in the last moment.
func (u *usageAPM) shareOf(q string, r sdk.TimeRange) *reportShare {
	query, err := u.parseQuery(q)
	if err != nil || (query.kind != metricResource && query.kind != metricApp) {
		return nil
	}
	now := u.now()
	interval := u.clientInterval
	if interval <= 0 {
		interval = DefaultClientMetricsInterval
	}
	if from := r.To.Add(-2 * interval); from.Before(r.From) {
		r.From = from
	}
	if oldest := now.Add(-u.collector.windowSize()); r.From.Before(oldest) {
		r.From = oldest
	}
	reporting, appOnly, ok := u.collector.reporting(now, query.key, r.From, r.To)
	if !ok || (appOnly && query.kind == metricApp) {
		return nil
	}
	running, err := u.averageAllocs(query.key, r)
	if err != nil {
		return nil
	}
	return &reportShare{reporting: reporting, running: running}
}

// The records of a policy that is held for few reports: a ScalingHeld event and one
// audit record in the log of the leader when the hold has lasted for hold_warn, then
// once an hour while it lasts, and when it ends.
const (
	// fewReportsReminder is the least time between two records of one policy that
	// it is held.
	fewReportsReminder = time.Hour

	// maxHeldRecords is the most policies that are named within an hour. When more
	// are due, those that were never told come first, then those told longest ago,
	// and once an hour one record tells how many are held.
	maxHeldRecords = 100

	// heldRankEvery is how long the order of the policies that are due is used
	// before it is made again: each evaluation of a policy that is due asks for it.
	heldRankEvery = 10 * time.Second
)

// heldRecords is what was told of the policies held for few reports.
type heldRecords struct {
	// named has the times of the last hour at which a policy was named, the
	// oldest first.
	named []time.Time

	// numberTold is when only the number of the policies was told last.
	numberTold time.Time

	// lastInTurn is the last policy for which there was room at rankedAt; nil when
	// there was room for all.
	lastInTurn *heldRank
	rankedAt   time.Time
}

// heldRank orders the policies that are due: told is when a policy was named last,
// zero for never.
type heldRank struct {
	told, since time.Time
	policyID    string
}

func (r heldRank) compare(o heldRank) int {
	return cmp.Or(r.told.Compare(o.told), r.since.Compare(o.since), strings.Compare(r.policyID, o.policyID))
}

// heldRank returns the place of a policy that is held for few reports, and whether it
// is due: the hold has lasted for hold_warn, and the policy was not named within the
// hour, also for an earlier hold. b.l is held.
func (b *statusBook) heldRank(policyID string, hold *policyHold, now time.Time) (heldRank, bool) {
	rank := heldRank{told: b.fewReportsTold[policyID], since: hold.since, policyID: policyID}
	return rank, now.Sub(hold.since) >= b.holdWarn && now.Sub(rank.told) >= fewReportsReminder
}

// isInTurn reports whether the policy is among the first of those that are due, as many
// as there is room for. b.l is held.
func (b *statusBook) isInTurn(rank heldRank, room int, now time.Time) bool {
	r := &b.heldRecords
	if now.Sub(r.rankedAt) >= heldRankEvery {
		var due []heldRank
		for id, hold := range b.holds {
			if hold.reason != HoldFewReports {
				continue
			}
			if other, ok := b.heldRank(id, hold, now); ok {
				due = append(due, other)
			}
		}
		r.rankedAt, r.lastInTurn = now, nil
		if len(due) > room {
			slices.SortFunc(due, heldRank.compare)
			r.lastInTurn = &due[room-1]
		}
	}
	return r.lastInTurn == nil || rank.compare(*r.lastInTurn) <= 0
}

// tellFewReports decides whether a policy that is held for few reports is named now,
// and returns how many policies are held for that reason when only their number is
// told, 0 otherwise. b.l is held.
func (b *statusBook) tellFewReports(policyID string, hold *policyHold, now time.Time) (tell bool, number int) {
	rank, isDue := b.heldRank(policyID, hold, now)
	if !isDue {
		return false, 0
	}
	r := &b.heldRecords
	for len(r.named) > 0 && now.Sub(r.named[0]) >= fewReportsReminder {
		r.named = r.named[1:]
	}
	if room := maxHeldRecords - len(r.named); room > 0 && b.isInTurn(rank, room, now) {
		r.named = append(r.named, now)
		b.fewReportsTold[policyID] = now
		return true, 0
	}
	if now.Sub(r.numberTold) < fewReportsReminder {
		return false, 0
	}
	r.numberTold = now
	for _, h := range b.holds {
		if h.reason == HoldFewReports {
			number++
		}
	}
	return false, number
}

// auditHeld writes the audit record of a hold for few reports. state is "held",
// told at first and as the reminder, or "ended".
func (b *statusBook) auditHeld(policyID string, target scalingTarget, state string, since time.Time, eval *Evaluation) {
	if b.audit == nil {
		return
	}
	kv := append([]any{"policy_id", policyID}, target.key.logFields()...)
	if target.objectKind != "" {
		kv = append(kv, "object_kind", target.objectKind, "object_name", target.objectName)
	}
	kv = append(kv, "reason", HoldFewReports, "state", state, "held_since", since.UTC().Format(time.RFC3339))
	if state == heldStateHeld {
		for _, check := range eval.Checks {
			if check.share.isFew() {
				kv = append(kv, "check", check.Name, "reporting", check.share.reporting, "running", check.share.runningText())
				break
			}
		}
	}
	b.audit(structs.TypeScalingHeld, kv...)
}

const (
	heldStateHeld  = "held"
	heldStateEnded = "ended"
)
