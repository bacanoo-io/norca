// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

const (
	// reportedDefaultEvalIntervals is how many evaluation intervals the values
	// of a report that asks for no time to live stay current.
	reportedDefaultEvalIntervals = 3

	// reportedClockSkew is how far the clock of the server that took a report
	// may differ from the clock of the leader. A report taken within it, or
	// ahead of the leader, counts as taken now.
	reportedClockSkew = 5 * time.Second

	// reportedExpiredLogInterval is how often the leader logs that messages
	// of reported values were older than their time to live when they came.
	reportedExpiredLogInterval = time.Minute
)

// errNoReportedValue is returned when no value was reported under the name
// within its time to live.
var errNoReportedValue = errors.New("no valid reported value")

// effectiveTTL is how long a reported value stays current: the time to live
// its report asked for (sent), or three evaluation intervals when it asked
// for none, at most the smaller of the configured maximum and the metrics
// window. A value that is not set takes its default.
func effectiveTTL(sent, evalInterval, ttlMax, window time.Duration) time.Duration {
	if evalInterval <= 0 {
		evalInterval = DefaultEvaluationInterval
	}
	if ttlMax <= 0 {
		ttlMax = DefaultReportedTTLMax
	}
	if window > 0 {
		ttlMax = min(ttlMax, window)
	}
	if sent <= 0 {
		sent = reportedDefaultEvalIntervals * evalInterval
	}
	return min(sent, ttlMax)
}

// reportTakenAt is when a report counts as taken, on the clock of the leader,
// at now. The servers' clocks are not the same: a report taken a few seconds
// ago, or ahead of the leader, would look expired or from the future, so it
// counts as taken now. An older report keeps its time.
func reportTakenAt(at, now time.Time) time.Time {
	if at.After(now.Add(-reportedClockSkew)) {
		return now
	}
	return at
}

// reportedRing is the window of one value an operator reported for a task
// group: the buckets of its reports, and when the newest report was taken and
// how long it asked its values to stay current.
type reportedRing struct {
	valueRing

	// lastAt is when the newest report was taken, on the leader's clock;
	// lastTTL the time to live it asked for (0 when it asked for none).
	lastAt  time.Time
	lastTTL time.Duration

	// lastLag is how old the newest report was, by the leader's clock, when
	// the collector took it live; 0 for a report that came from a seed. A lag
	// of the time to live or more means the value never was current: its
	// message was held up, or the clock of the server that took it is behind.
	lastLag time.Duration

	// lastLive is when the latest report of the value was received live
	// (recordReported). A seed does not set it, although it may set lastAt
	// to the time of the seed (reportTakenAt).
	lastLive time.Time
}

// reportedKey returns the key a message of reported values is kept under: its
// task group, or its custom object (a namespace of "" is that of a
// cluster-scoped kind); false for a message of another shape.
func reportedKey(msg *structs.ReportedMetrics) (targetKey, bool) {
	t := msg.Target
	if t.Object != "" {
		kindRef, name, err := structs.ParseObjectTarget(t.Object)
		if err != nil || t.Job != "" || t.Group != "" {
			return targetKey{}, false
		}
		return targetKey{kind: targetKindObject, namespace: msg.Namespace, job: kindRef, group: name}, true
	}
	if t.Job == "" || t.Group == "" {
		return targetKey{}, false
	}
	ns := msg.Namespace
	if ns == "" {
		ns = structs.DefaultNamespace
	}
	return targetKey{namespace: ns, job: t.Job, group: t.Group}, true
}

// recordReported adds the values of a message to the rings of its task group
// or custom object, received at now, in the bucket of the time its report was
// taken (reportTakenAt). A value whose bucket holds newer data is dropped and
// counted. A name that is not valid, a value that is not a number and a name
// beyond the limit per target are left out. When the limit is reached, the
// rings of names that did not report since the start of the window are freed
// first, as for the application values.
func (c *usageCollector) recordReported(now time.Time, msg *structs.ReportedMetrics) {
	if msg == nil {
		return
	}
	key, ok := reportedKey(msg)
	if !ok {
		return
	}

	c.l.Lock()
	defer c.l.Unlock()

	if !c.active {
		return
	}

	gu, existed := c.groups[key]
	if !existed {
		if len(c.groups) >= maxUsageGroups {
			metrics.IncrCounter([]string{"autoscaler", "usage", "dropped"}, 1)
			return
		}
		gu = &groupUsage{}
	}

	c.clockLocked(now)
	// The values go to the bucket of the time the report was taken: a message
	// that comes late (a replay of the bus) is not averaged with the fresh
	// values.
	takenAt := reportTakenAt(msg.At, now)
	takenNano := takenAt.UnixNano()
	width := int64(c.bucketWidth)
	start := takenNano - takenNano%width
	slot := (takenNano / width) % usageBuckets
	cutoff := now.UnixNano() - int64(c.window)

	added := false
	for _, name := range slices.Sorted(maps.Keys(msg.Values)) {
		v := msg.Values[name]
		if ring := gu.reported[name]; ring != nil && ring.buckets[slot].start > start {
			// The bucket holds newer data: the report is older than the
			// window of the ring.
			metrics.IncrCounter([]string{"autoscaler", "usage", "dropped_late_reported"}, 1)
			continue
		}
		if gu.putReported(name, slot, start, cutoff, structs.AppUsageValue{Avg: v, Max: v, Samples: 1}, takenAt, msg.TTL) {
			ring := gu.reported[name]
			ring.lastLive = now
			if ring.lastAt.Equal(takenAt) {
				ring.lastLag = now.Sub(takenAt)
			}
			added = true
		}
	}
	if !added {
		return
	}
	if !existed {
		c.groups[key] = gu
	}
	gu.last = now

	if now.Sub(c.lastSweep) >= c.window {
		c.sweepLocked(now)
	}
}

// putReported adds one reported value to its ring, taken at takenAt with the
// time to live it asked for, and reports whether it was added. A name that is
// not valid, a value that is not a number or would make the sum of its bucket
// not finite, and a name beyond the limit per group are left out; at the limit
// the rings of names without a bucket since cutoff (Unix nanoseconds) are
// freed first.
func (gu *groupUsage) putReported(name string, slot, start, cutoff int64, v structs.AppUsageValue, takenAt time.Time, ttl time.Duration) bool {
	if !structs.ValidAppMetricName(name) ||
		math.IsNaN(v.Avg) || math.IsInf(v.Avg, 0) || math.IsNaN(v.Max) || math.IsInf(v.Max, 0) {
		return false
	}
	ring, ok := gu.reported[name]
	if !ok {
		if len(gu.reported) >= structs.MaxAppMetricsPerGroup {
			gu.dropStaleReported(cutoff)
			if len(gu.reported) >= structs.MaxAppMetricsPerGroup {
				metrics.IncrCounter([]string{"autoscaler", "usage", "dropped_reported_names"}, 1)
				return false
			}
		}
		ring = &reportedRing{}
	}
	// A bucket that holds newer data, or whose sum would not be finite with
	// the value, does not take it; a new ring that took nothing is not kept.
	if !ring.add(slot, start, v) {
		return false
	}
	if !ok {
		if gu.reported == nil {
			gu.reported = map[string]*reportedRing{}
		}
		gu.reported[name] = ring
	}
	if takenAt.After(ring.lastAt) {
		// The lag is that of a live report, which recordReported notes.
		ring.lastAt, ring.lastTTL, ring.lastLag = takenAt, ttl, 0
	}
	return true
}

// seedReported adds the values the metrics store has for an interval that ended
// at end (not after now) to their rings, in the bucket of end. last holds, by
// name, when the newest report the store took was taken and the time to live
// it asked for; a seeded value keeps them, so it is current as long as that
// report asked, its time taken at now as a live report's is (reportTakenAt).
// A name without one (the store started after the report) is
// current for the default time to live from end. The values of the interval in
// progress when the collector started (at started; inProgress) are left out
// for a name the collector already took a report of live (lastLive; an earlier
// seed is no live report, whatever time it left in lastAt): the store's average
// of that interval holds the live report too, which would count twice. A seed
// never takes the place of a report taken later. It reports whether a value
// was added.
func (gu *groupUsage) seedReported(width, cutoff int64, started, end, now time.Time, inProgress bool,
	values map[string]structs.TaskGroupUsageValue, last map[string]metricsstore.ReportedLast) bool {
	endNano := end.UnixNano()
	start := endNano - endNano%width
	slot := (endNano / width) % usageBuckets
	added := false
	for _, name := range slices.Sorted(maps.Keys(values)) {
		v := values[name]
		takenAt, ttl := end, time.Duration(0)
		l, noted := last[name]
		noted = noted && !l.At.IsZero()
		if noted {
			// The time is that of the server that took the report: taken as
			// the live path takes it, on the leader's clock.
			takenAt, ttl = reportTakenAt(l.At, now), l.TTL
		}
		if ring := gu.reported[name]; inProgress && ring != nil && !ring.lastLive.IsZero() && !ring.lastLive.Before(started) {
			// Only a report time the store noted may move the live one: the
			// end of the window is no report time, and its default time to
			// live would replace the one the live report asked for.
			if noted && takenAt.After(ring.lastAt) {
				ring.lastAt, ring.lastTTL, ring.lastLag = takenAt, ttl, 0
			}
			continue
		}
		if gu.putReported(name, slot, start, cutoff, structs.AppUsageValue{Avg: v.Avg, Max: v.Max, Samples: 1}, takenAt, ttl) {
			added = true
		}
	}
	return added
}

// dropStaleReported frees the rings whose newest bucket starts before cutoff
// (Unix nanoseconds).
func (gu *groupUsage) dropStaleReported(cutoff int64) {
	for name, ring := range gu.reported {
		var newest int64
		for i := range ring.buckets {
			newest = max(newest, ring.buckets[i].start)
		}
		if newest < cutoff {
			delete(gu.reported, name)
		}
	}
}

// queryReported aggregates one reported value of a task group over [from, to],
// limited to the time to live of its newest report: a value older than that
// is not there. The time to live is that of the report, or three evaluation
// intervals of the policy that asks, at most ttlMax and the window. A range
// that ends after the newest report holds that report, also when it starts
// later: the value is current until its time to live ends. An instant query
// (from is not before to) reads the bucket of the newest report that is not
// after to. It does not wait for a full window: a reported value is valid
// from its first report.
func (c *usageCollector) queryReported(now time.Time, key targetKey, name string, evalInterval, ttlMax time.Duration, from, to time.Time) (usageAggregate, error) {
	c.l.Lock()
	defer c.l.Unlock()

	if !c.active {
		return usageAggregate{}, errNoReportedValue
	}
	gu, ok := c.groups[key]
	if !ok {
		return usageAggregate{}, errNoReportedValue
	}
	ring, ok := gu.reported[name]
	if !ok {
		return usageAggregate{}, errNoReportedValue
	}

	ttl := effectiveTTL(ring.lastTTL, evalInterval, ttlMax, c.window)
	if !now.Before(ring.lastAt.Add(ttl)) {
		if ring.lastLag >= ttl {
			// The report was past its time to live when it came: no report
			// stopped, the value never was current for this policy.
			metrics.IncrCounter([]string{"autoscaler", "usage", "reported_expired_on_arrival"}, 1)
			return usageAggregate{}, fmt.Errorf("%w: the newest report was %s old when it reached the leader, its time to live is %s "+
				"(its message was held up, or the clocks of the servers differ)",
				errNoReportedValue, ring.lastLag.Round(time.Second), ttl)
		}
		return usageAggregate{}, errNoReportedValue
	}
	oldest := now.Add(-ttl)
	if to.Before(oldest) {
		// The window ended before the value was current: it is expired.
		return usageAggregate{}, errNoReportedValue
	}
	instant := !from.Before(to)
	if from.Before(oldest) || instant {
		from = oldest
	}

	fromNano, toNano := c.rangeLocked(now, from, to)
	width := int64(c.bucketWidth)
	newest, ok := ring.newestStart(math.MaxInt64)
	if !ok {
		return usageAggregate{}, errNoReportedValue
	}
	switch {
	case instant:
		// The value at an instant is that of the newest report by then, as
		// an instant query of the other metrics reads the latest bucket.
		// That report is current when it is the newest of all, or when its
		// bucket is within the time to live.
		at, ok := ring.newestStart(toNano)
		if !ok || (at != newest && at+width <= fromNano) {
			return usageAggregate{}, errNoReportedValue
		}
		fromNano, toNano = at, at
	case newest <= toNano && newest < fromNano:
		// The newest report is current until its time to live ends, however
		// short the window of the query is: a window that ends after that
		// report reaches back to its bucket. Without this a value reported
		// less often than the window is long would be missing between its
		// reports.
		fromNano = newest
	}
	agg, ok := ring.aggregate(fromNano, toNano, width)
	if !ok {
		return usageAggregate{}, errNoReportedValue
	}
	return agg, nil
}

// newestStart returns the start of the newest bucket that holds a value and
// does not start after until (Unix nanoseconds); ok is false for a ring
// without one.
func (r *valueRing) newestStart(until int64) (start int64, ok bool) {
	for i := range r.buckets {
		if b := &r.buckets[i]; b.weight > 0 && b.start <= until && b.start > start {
			start, ok = b.start, true
		}
	}
	return start, ok
}

// RecordReported hands the values an operator reported for a task group or a
// custom object to the collector. Messages are ignored while the autoscaler
// does not run on this server, so only the leader keeps them. Values that are
// not current any more are left out, counted
// (autoscaler.usage.dropped_expired_reported) and logged once in a while: when
// the clock of a server runs behind, every report it takes looks old. The
// time to live a message asks for counts at most as long as
// autoscaler.reported_ttl_max, whichever server took it.
func (a *Autoscaler) RecordReported(msg *structs.ReportedMetrics) {
	if msg == nil || msg.At.IsZero() || !a.usage.isActive() {
		return
	}
	ttlMax := a.ReportedTTLMax()

	now := a.now()
	// Without a policy to say the evaluation interval, the longest time to live
	// the message can have is the one that is kept.
	ttl := effectiveTTL(msg.TTL, ttlMax, ttlMax, a.MetricsWindow())
	if !now.Before(reportTakenAt(msg.At, now).Add(ttl)) {
		a.noteExpiredReport(now, msg, ttl)
		return
	}
	a.usage.recordReported(now, msg)
}

// noteExpiredReport counts a message of reported values that was older than
// its time to live (ttl) when it came at now, and logs it at most once per
// reportedExpiredLogInterval.
func (a *Autoscaler) noteExpiredReport(now time.Time, msg *structs.ReportedMetrics, ttl time.Duration) {
	metrics.IncrCounter([]string{"autoscaler", "usage", "dropped_expired_reported"}, 1)
	total := a.expiredReports.Add(1)
	nano := now.UnixNano()
	last := a.expiredReportLogged.Load()
	if (last != 0 && nano-last < int64(reportedExpiredLogInterval)) || !a.expiredReportLogged.CompareAndSwap(last, nano) {
		return
	}
	a.logger.Warn("a message of reported values was older than its time to live when it came and is left out; "+
		"if this goes on, compare the clocks of the servers",
		"server", msg.Server, "age", now.Sub(msg.At).Round(time.Second), "ttl", ttl, "total", total)
}

// isActive reports whether the collector collects: the autoscaler runs on
// this server.
func (c *usageCollector) isActive() bool {
	c.l.Lock()
	defer c.l.Unlock()
	return c.active
}
