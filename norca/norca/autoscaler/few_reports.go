// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"
	"strconv"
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

	// maxHeldRecords is the most policies that are named in one hour. The others
	// are told by their number, once, and come first in the hour after.
	maxHeldRecords = 100
)

// heldRecords counts the policies named in the hour that began at start.
type heldRecords struct {
	start time.Time
	named int
	// isFull is set once a policy was not named, which is told once; wasFull is
	// that of the hour before.
	isFull, wasFull bool
}

// take reports whether one more policy may be named at now, and whether this is the
// first one that may not. last is when the policy was named before, zero for never:
// when the hour before was full, one that was named in it lets the others go first.
func (r *heldRecords) take(now, last time.Time) (ok, isFirstLeftOut bool) {
	if r.start.IsZero() || now.Sub(r.start) >= fewReportsReminder {
		*r = heldRecords{start: now, wasFull: r.isFull}
	}
	if r.wasFull && now.Sub(last) < 2*fewReportsReminder {
		return false, false
	}
	if r.named < maxHeldRecords {
		r.named++
		return true, false
	}
	isFirstLeftOut = !r.isFull
	r.isFull = true
	return false, isFirstLeftOut
}

// tellFewReports decides whether a policy that is held for few reports is told now,
// and returns how many policies are held for that reason when only their number is
// told, 0 otherwise. A policy whose holds come and go is told once an hour too. b.l
// is held.
func (b *statusBook) tellFewReports(policyID string, hold *policyHold, now time.Time) (tell bool, notNamed int) {
	last, told := b.fewReportsTold[policyID]
	if now.Sub(hold.since) < b.holdWarn || (told && now.Sub(last) < fewReportsReminder) {
		return false, 0
	}
	ok, isFirstLeftOut := b.heldRecords.take(now, last)
	if ok {
		b.fewReportsTold[policyID] = now
		return true, 0
	}
	if isFirstLeftOut {
		for _, h := range b.holds {
			if h.reason == HoldFewReports {
				notNamed++
			}
		}
	}
	return false, notNamed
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
