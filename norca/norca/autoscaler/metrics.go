// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

// Names of the built-in metrics. They are computed by the leader from the
// task group usage the clients send with Node.UpdateAlloc and can be used in
// a check without a query.
const (
	// MetricCPU is the CPU usage as a percentage of the allocated CPU.
	MetricCPU = "norca.cpu"

	// MetricMemory is the memory usage as a percentage of the allocated
	// memory.
	MetricMemory = "norca.memory"

	// MetricCPUMHz is the CPU usage in MHz.
	MetricCPUMHz = "norca.cpu_mhz"

	// MetricMemoryMB is the memory usage in MiB.
	MetricMemoryMB = "norca.memory_mb"
)

// usageMetric indexes the values kept per bucket.
type usageMetric int

const (
	usageCPUPercent usageMetric = iota
	usageMemoryPercent
	usageCPUMHz
	usageMemoryMB

	// usageCPUThrottled and usageMemoryCacheMB are read by their group.*
	// names only: the built-in norca.* names and the legacy query form do
	// not have them.
	usageCPUThrottled
	usageMemoryCacheMB
	numUsageMetrics
)

// builtinMetrics maps the built-in metric names to the collected values.
var builtinMetrics = map[string]usageMetric{
	MetricCPU:      usageCPUPercent,
	MetricMemory:   usageMemoryPercent,
	MetricCPUMHz:   usageCPUMHz,
	MetricMemoryMB: usageMemoryMB,
}

// IsBuiltinMetric reports whether name is one of the built-in metrics.
func IsBuiltinMetric(name string) bool {
	_, ok := builtinMetrics[name]
	return ok
}

const (
	// usageBuckets is the number of time buckets of a window. The memory of
	// a task group is fixed: it does not depend on the number of nodes or
	// allocations reporting.
	usageBuckets = 30

	// maxUsageGroups bounds the number of task groups the collector keeps,
	// to protect the leader from misbehaving clients.
	maxUsageGroups = 100_000
)

var (
	// ErrInsufficientData is returned for the built-in metrics until one
	// full metric window has been collected since the autoscaler started on
	// this leader. Until then the checks using them do not scale.
	ErrInsufficientData = errors.New("insufficient data: the metric window since the leader change is not complete yet")

	// errNoUsage is returned when no client reported usage for the task
	// group within the queried range.
	errNoUsage = errors.New("no usage reported for the task group")
)

// usageBucket aggregates the reports received in one time bucket.
type usageBucket struct {
	// start is the start of the bucket in Unix nanoseconds; 0 if unused.
	start int64

	// weight is the number of allocation samples in the bucket.
	weight float64

	// sum is the weighted sum of the averages, max the largest maximum.
	sum [numUsageMetrics]float64
	max [numUsageMetrics]float64

	// oomKills is the number of tasks killed for running out of memory in
	// the reports of the bucket. It is a sum, not an average.
	oomKills float64
}

// valueBucket aggregates the reads of one named application value received
// in one time bucket. Its weight is the number of reads of that name, not the
// samples of the group: allocations without a read do not count.
type valueBucket struct {
	// start is the start of the bucket in Unix nanoseconds; 0 if unused.
	start int64

	weight, sum, max float64
}

// valueRing is the window of one application value of a task group.
type valueRing struct {
	buckets [usageBuckets]valueBucket
}

// add adds the reads of one report to the bucket at slot, which starts at
// start, and reports whether it did. A bucket that already holds newer data
// is left alone. The samples are what a client says: a value counts with at
// most metricsstore.MaxAppSamples of them, and a value that would make the
// sum of the bucket not finite is left out, as the metrics store leaves it
// out of its window (the average would be infinite, or not a number).
func (r *valueRing) add(slot, start int64, v structs.AppUsageValue) bool {
	b := &r.buckets[slot]
	if b.start > start {
		return false
	}
	w := float64(min(v.Samples, metricsstore.MaxAppSamples))
	sum := v.Avg * w
	if b.start == start {
		sum += b.sum
	}
	if math.IsInf(sum, 0) || math.IsNaN(sum) {
		return false
	}
	if b.start != start {
		*b = valueBucket{start: start, max: v.Max} // may be negative
	}
	b.weight += w
	b.sum = sum
	b.max = max(b.max, v.Max)
	return true
}

// groupUsage is the usage window of one task group, a ring of buckets, and
// one ring per application value name.
type groupUsage struct {
	buckets [usageBuckets]usageBucket
	app     map[string]*valueRing

	// reported are the rings of the values reported for the group, by name.
	reported map[string]*reportedRing

	// last is when the latest report of the group was received.
	last time.Time

	// nodes are, by node, how many allocations its reports measured
	// (few_reports.go).
	nodes map[string][]allocSpan

	// lastAppOnly is when the latest report with application values and
	// without a measured allocation was received (Unix nanoseconds).
	lastAppOnly int64

	// lastUsage is when the latest usage report of the group was received
	// live (record). A reported value does not set it: it travels apart
	// from the usage reports.
	lastUsage time.Time
}

// usageAggregate is the result of a collector query.
type usageAggregate struct {
	avg float64
	max float64

	// sum is the total of a counter over the range; the other values leave
	// it zero.
	sum float64
}

// usageCollector keeps the task group usage reported by clients in memory,
// for a sliding window. It runs on the leader only: it is reset on every
// leadership change and reports ErrInsufficientData until one full window
// has passed since then. Nothing of it is written to Raft.
type usageCollector struct {
	l sync.Mutex

	active      bool
	window      time.Duration
	bucketWidth time.Duration
	started     time.Time
	lastSweep   time.Time
	// liveSince is when the collector began to take reports; seeds move
	// started back, not this.
	liveSince time.Time
	// newest is the wall clock of the latest report (Unix nanoseconds).
	newest int64
	groups map[targetKey]*groupUsage
}

func newUsageCollector() *usageCollector {
	return &usageCollector{groups: map[targetKey]*groupUsage{}}
}

// setActive starts or stops collecting. Any change, including a different
// window, drops all data and restarts the insufficient data period.
func (c *usageCollector) setActive(active bool, window time.Duration, now time.Time) {
	if window <= 0 {
		window = DefaultMetricsWindow
	}

	c.l.Lock()
	defer c.l.Unlock()

	if c.active == active && (!active || c.window == window) {
		return
	}

	c.active = active
	c.window = window
	c.bucketWidth = window / usageBuckets
	if c.bucketWidth <= 0 {
		c.bucketWidth = 1
	}
	c.started = now
	c.liveSince = now
	c.lastSweep = now
	c.newest = 0
	c.groups = map[targetKey]*groupUsage{}
	metrics.SetGauge([]string{"autoscaler", "usage", "groups"}, 0)
}

// record adds a client report received at now.
func (c *usageCollector) record(now time.Time, report *structs.TaskGroupUsageReport) {
	if report == nil {
		return
	}

	c.l.Lock()
	defer c.l.Unlock()

	if !c.active {
		return
	}

	c.clockLocked(now)
	nowNano := now.UnixNano()
	width := int64(c.bucketWidth)
	start := nowNano - nowNano%width
	slot := (nowNano / width) % usageBuckets
	cutoff := nowNano - int64(c.window)
	gap := 2*int64(min(max(report.Window, 0), maxReportGap)) + width

	for _, g := range report.Groups {
		if g == nil || (g.Samples <= 0 && len(g.App) == 0 && g.OOMKills <= 0) || g.JobID == "" || g.TaskGroup == "" {
			continue
		}
		ns := g.Namespace
		if ns == "" {
			ns = structs.DefaultNamespace
		}
		key := targetKey{namespace: ns, job: g.JobID, group: g.TaskGroup}

		gu, ok := c.groups[key]
		if !ok {
			if len(c.groups) >= maxUsageGroups {
				metrics.IncrCounter([]string{"autoscaler", "usage", "dropped"}, 1)
				continue
			}
			gu = &groupUsage{}
			c.groups[key] = gu
		}
		gu.last = now
		gu.lastUsage = now

		// A window with application values only (no group samples) adds no
		// resource sample: a zero would pull the averages down. Tasks that
		// were killed before their first sample still count as killed.
		if g.Samples > 0 {
			gu.addResources(slot, start, g)
			gu.addAllocs(report.NodeID, start, gap, cutoff, min(max(g.Allocs, 0), metricsstore.MaxAppSamples))
		} else {
			gu.addKills(slot, start, g.OOMKills)
			if len(g.App) > 0 {
				gu.lastAppOnly = nowNano
			}
		}
		gu.addApp(slot, start, cutoff, g.App)
	}

	if now.Sub(c.lastSweep) >= c.window {
		c.sweepLocked(now)
	}
}

// clockLocked notes the time of a report. When the clock of the server was set
// back by more than a bucket (reports come a little out of order), all that was
// taken at times that are ahead now is dropped: it would shut out what comes
// from now on, and count again when its time comes.
func (c *usageCollector) clockLocked(now time.Time) {
	nowNano := now.UnixNano()
	if nowNano >= c.newest-int64(max(c.bucketWidth, time.Second)) {
		c.newest = max(c.newest, nowNano)
		return
	}
	c.newest = nowNano
	earlier := func(t time.Time) time.Time {
		if t.After(now) {
			return now
		}
		return t
	}
	c.started, c.liveSince, c.lastSweep = earlier(c.started), earlier(c.liveSince), earlier(c.lastSweep)
	for _, gu := range c.groups {
		gu.last, gu.lastUsage = earlier(gu.last), earlier(gu.lastUsage)
		gu.dropAfter(nowNano, nowNano-nowNano%int64(c.bucketWidth))
	}
}

// dropAfter drops what was taken after now, whose bucket starts at start (Unix
// nanoseconds).
func (gu *groupUsage) dropAfter(now, start int64) {
	for i := range gu.buckets {
		if gu.buckets[i].start > now {
			gu.buckets[i] = usageBucket{}
		}
	}
	for _, ring := range gu.app {
		ring.dropAfter(now)
	}
	for _, ring := range gu.reported {
		ring.dropAfter(now)
		if ring.lastAt.UnixNano() > now {
			ring.lastAt, ring.lastTTL, ring.lastLag = time.Time{}, 0, 0
		}
	}
	if gu.lastAppOnly > now {
		gu.lastAppOnly = 0
	}
	for node, spans := range gu.nodes {
		spans = slices.DeleteFunc(spans, func(s allocSpan) bool { return s.first > start })
		if len(spans) == 0 {
			delete(gu.nodes, node)
			continue
		}
		spans[len(spans)-1].last = min(spans[len(spans)-1].last, start)
		gu.nodes[node] = spans
	}
}

// dropAfter drops the buckets that start after now (Unix nanoseconds).
func (r *valueRing) dropAfter(now int64) {
	for i := range r.buckets {
		if r.buckets[i].start > now {
			r.buckets[i] = valueBucket{}
		}
	}
}

// UsageSeed is the usage of a task group in a past interval, read back from
// the metrics store to fill the window of a new leader.
type UsageSeed struct {
	// At is the start of the interval, End its end (At when not set).
	At    time.Time
	End   time.Time
	Usage *structs.TaskGroupUsage

	// Reported are the values reported for the group in the interval, by name.
	Reported map[string]structs.TaskGroupUsageValue

	// ReportedLast are, by name of Reported, when the newest report the store
	// took was taken and the time to live it asked for: a seeded value stays
	// current as long as that report asked. A name without it (the store took
	// no report of it since its server started) is current for the default
	// time to live from End.
	ReportedLast map[string]metricsstore.ReportedLast

	// Objects are the values reported for custom objects in the interval, by
	// object and name, like Reported, and ObjectsLast their newest reports,
	// like ReportedLast. A seed may carry them without Usage.
	Objects     map[metricsstore.ObjectKey]map[string]structs.TaskGroupUsageValue
	ObjectsLast map[metricsstore.ObjectKey]map[string]metricsstore.ReportedLast
}

// seed fills the window with usage of before the collector started, and
// moves its start back to the oldest seed: with a full window of seeds the
// built-in metrics are available at once instead of after one window. It is not
// moved back beyond since: the seeds of before have a gap after them, and what
// followed it may be the reports of a few nodes. Seeds
// not older than the start (live reports cover them), seeds that ended before
// the window, and seeds for a bucket holding newer data are left out. The
// seed in which the window starts belongs to a full window. Of the interval
// in progress at the start (it ends after it), the usage and
// application values of a group the collector already took a live usage
// report of are left out, and so are the reported values it took live
// (seedReported): the store holds those reports too. A live reported value
// does not leave out the usage of its group, which comes in other reports.
// Such a group loses the part of that window before the start; a group
// without a live usage report before the seed (the usual case, the seed is
// read at once) keeps the whole window.
func (c *usageCollector) seed(now, since time.Time, seeds []UsageSeed) int {
	c.l.Lock()
	defer c.l.Unlock()

	if !c.active || len(seeds) == 0 {
		return 0
	}
	width := int64(c.bucketWidth)
	cutoff := now.UnixNano() - int64(c.window)
	oldest := c.started
	used := 0
	// groupOf returns the entry of a target, adding it when there is room;
	// added tells that it is new.
	groupOf := func(key targetKey) (gu *groupUsage, added bool) {
		gu, ok := c.groups[key]
		if !ok {
			if len(c.groups) >= maxUsageGroups {
				return nil, false
			}
			gu = &groupUsage{}
			c.groups[key] = gu
			added = true
		}
		return gu, added
	}
	// release drops an entry the seed added but did not fill: a seed whose
	// values are all refused leaves no empty entry behind.
	release := func(key targetKey, added, took bool) {
		if added && !took {
			delete(c.groups, key)
		}
	}
	for _, s := range seeds {
		g := s.Usage
		if g != nil && (g.Samples <= 0 && len(g.App) == 0 && len(s.Reported) == 0 && g.OOMKills <= 0 || g.JobID == "" || g.TaskGroup == "") {
			g = nil
		}
		end := s.End
		if end.IsZero() {
			end = s.At
		}
		if (g == nil && len(s.Objects) == 0) || !s.At.Before(c.started) || now.Sub(end) > c.window {
			continue
		}
		atNano := s.At.UnixNano()
		start := atNano - atNano%width
		slot := (atNano / width) % usageBuckets
		taken := false
		// A reported value goes to the bucket of the end of its interval,
		// never of a time that has not come yet. The interval in progress at
		// the start of the collector also holds reports it took live.
		inProgress := end.After(c.started)
		if end.After(now) {
			end = now
		}
		for _, key := range slices.SortedFunc(maps.Keys(s.Objects), func(a, b metricsstore.ObjectKey) int {
			return strings.Compare(a.Namespace+"\x00"+a.Kind+"\x00"+a.Name, b.Namespace+"\x00"+b.Kind+"\x00"+b.Name)
		}) {
			if key.Kind == "" || key.Name == "" {
				continue
			}
			tk := targetKey{kind: targetKindObject, namespace: key.Namespace, job: key.Kind, group: key.Name}
			gu, added := groupOf(tk)
			if gu == nil {
				continue
			}
			took := gu.seedReported(width, cutoff, c.started, end, now, inProgress, s.Objects[key], s.ObjectsLast[key])
			release(tk, added, took)
			if took {
				taken = true
				if s.At.After(gu.last) {
					gu.last = s.At
				}
			}
		}
		if g != nil {
			ns := g.Namespace
			if ns == "" {
				ns = structs.DefaultNamespace
			}
			gk := targetKey{namespace: ns, job: g.JobID, group: g.TaskGroup}
			if gu, added := groupOf(gk); gu != nil {
				groupTaken := false
				// The window in progress at the start also holds the usage
				// reports the collector took live before the seed was read:
				// for a group with such a report its usage and application
				// values would count them twice (a sum such as the OOM kills
				// does), so they are left out, as seedReported rules for a
				// reported value. A group without a live usage report since
				// the start (the usual case: the seed is read at once) takes
				// the window, of whose reports the collector took none; a
				// live reported value comes in other reports and does not
				// count. Only record sets lastUsage. A window with
				// application values only has no group samples: it adds no
				// resource sample.
				skip := inProgress && !gu.lastUsage.Before(c.started)
				if !skip && g.Samples > 0 && gu.buckets[slot].start <= start &&
					gu.addResources(slot, start, g) {
					groupTaken = true
				}
				if !skip && g.Samples <= 0 && gu.buckets[slot].start <= start &&
					gu.addKills(slot, start, g.OOMKills) {
					groupTaken = true
				}
				if !skip && gu.addApp(slot, start, cutoff, g.App) {
					groupTaken = true
				}
				if gu.seedReported(width, cutoff, c.started, end, now, inProgress, s.Reported, s.ReportedLast) {
					groupTaken = true
				}
				release(gk, added, groupTaken)
				if groupTaken {
					taken = true
					if s.At.After(gu.last) {
						gu.last = s.At
					}
				}
			}
		}
		if !taken {
			continue
		}
		if s.At.Before(oldest) {
			oldest = s.At
		}
		used++
	}
	if oldest.Before(since) {
		oldest = since
	}
	if oldest.Before(c.started) {
		c.started = oldest
	}
	metrics.SetGauge([]string{"autoscaler", "usage", "groups"}, float32(len(c.groups)))
	return used
}

// sweepLocked drops the task groups without a report within the window.
func (c *usageCollector) sweepLocked(now time.Time) {
	c.lastSweep = now
	for key, gu := range c.groups {
		if now.Sub(gu.last) > c.window {
			delete(c.groups, key)
			continue
		}
		gu.dropStaleApp(now.UnixNano() - int64(c.window))
		gu.dropStaleReported(now.UnixNano() - int64(c.window))
		gu.dropStaleNodes(now.UnixNano() - int64(c.window))
	}
	metrics.SetGauge([]string{"autoscaler", "usage", "groups"}, float32(len(c.groups)))
}

// windowSize returns the window of the collector.
func (c *usageCollector) windowSize() time.Duration {
	c.l.Lock()
	defer c.l.Unlock()
	return c.window
}

// hasFullWindow reports whether the collector has taken reports for a full
// window: the built-in metrics give no value before.
func (c *usageCollector) hasFullWindow(now time.Time) bool {
	c.l.Lock()
	defer c.l.Unlock()
	return c.active && now.Sub(c.started) >= c.window
}

// query aggregates the usage of a task group received in [from, to],
// limited to the collector's window.
func (c *usageCollector) query(now time.Time, key targetKey, metric usageMetric, from, to time.Time) (usageAggregate, error) {
	c.l.Lock()
	defer c.l.Unlock()

	if !c.active || now.Sub(c.started) < c.window {
		return usageAggregate{}, ErrInsufficientData
	}

	gu, ok := c.groups[key]
	if !ok {
		return usageAggregate{}, errNoUsage
	}

	fromNano, toNano := c.rangeLocked(now, from, to)
	width := int64(c.bucketWidth)

	var weight, sum, maxValue float64
	for i := range gu.buckets {
		b := &gu.buckets[i]
		if b.start == 0 || b.weight == 0 || b.start+width <= fromNano || b.start > toNano {
			continue
		}
		weight += b.weight
		sum += b.sum[metric]
		if b.max[metric] > maxValue {
			maxValue = b.max[metric]
		}
	}
	if weight == 0 {
		return usageAggregate{}, errNoUsage
	}
	return usageAggregate{avg: sum / weight, max: maxValue}, nil
}

// queryKills returns the number of OOM kills of a task group reported in
// [from, to], limited to the collector's window, like query.
func (c *usageCollector) queryKills(now time.Time, key targetKey, from, to time.Time) (float64, error) {
	c.l.Lock()
	defer c.l.Unlock()

	if !c.active || now.Sub(c.started) < c.window {
		return 0, ErrInsufficientData
	}
	gu, ok := c.groups[key]
	if !ok {
		return 0, errNoUsage
	}

	fromNano, toNano := c.rangeLocked(now, from, to)
	width := int64(c.bucketWidth)

	var weight, kills float64
	for i := range gu.buckets {
		b := &gu.buckets[i]
		if b.start == 0 || b.start+width <= fromNano || b.start > toNano {
			continue
		}
		weight += b.weight
		kills += b.oomKills
	}
	if weight == 0 && kills == 0 {
		return 0, errNoUsage
	}
	return kills, nil
}

// rangeLocked returns the range of a query in Unix nanoseconds: an instant
// query uses the latest bucket, and the range is limited to the window.
func (c *usageCollector) rangeLocked(now, from, to time.Time) (int64, int64) {
	if !from.Before(to) {
		from = to.Add(-c.bucketWidth)
	}
	if oldest := now.Add(-c.window); from.Before(oldest) {
		from = oldest
	}
	return from.UnixNano(), to.UnixNano()
}

// addResources adds the resource values of a report with group samples to the
// bucket at slot, which starts at start, and reports whether it did. The
// numbers are what a client says: the report counts with at most
// metricsstore.MaxAppSamples samples, and a report with a value that is not a
// number, or that would make a sum of the bucket not finite, is left out
// whole (the values of a bucket share its weight).
func (gu *groupUsage) addResources(slot, start int64, g *structs.TaskGroupUsage) bool {
	b := &gu.buckets[slot]
	w := float64(min(g.Samples, metricsstore.MaxAppSamples))
	values := [numUsageMetrics]structs.TaskGroupUsageValue{
		usageCPUPercent:    g.CPUPercent,
		usageMemoryPercent: g.MemoryPercent,
		usageCPUMHz:        g.CPUMHz,
		usageMemoryMB:      g.MemoryMB,
		usageCPUThrottled:  g.CPUThrottledPercent,
		usageMemoryCacheMB: g.MemoryCacheMB,
	}
	var sums [numUsageMetrics]float64
	for i, v := range values {
		sums[i] = v.Avg * w
		if b.start == start {
			sums[i] += b.sum[i]
		}
		if math.IsInf(sums[i], 0) || math.IsNaN(sums[i]) || math.IsInf(v.Max, 0) || math.IsNaN(v.Max) {
			return false
		}
	}
	if b.start != start {
		*b = usageBucket{start: start}
	}
	b.weight += w
	b.oomKills += float64(max(g.OOMKills, 0))
	b.sum = sums
	for i, v := range values {
		if v.Max > b.max[i] {
			b.max[i] = v.Max
		}
	}
	return true
}

// addKills adds the tasks killed for running out of memory of a report without
// group samples to the bucket at slot, which starts at start, and reports
// whether there were any. The bucket gets no weight: it has no usage.
func (gu *groupUsage) addKills(slot, start int64, kills int) bool {
	if kills <= 0 {
		return false
	}
	b := &gu.buckets[slot]
	if b.start != start {
		*b = usageBucket{start: start}
	}
	b.oomKills += float64(kills)
	return true
}

// addApp adds the application values of a report to their rings, each
// weighted by its own samples (valueRing.add bounds them). A name that is not
// valid, a value without a read or that is not a number, a value that would
// make the sum of its bucket not finite, and a name beyond the limit per group
// are left out. When the limit is reached, the rings of names that did not report
// since cutoff (Unix nanoseconds) are freed first, so the names of a new job
// version are not refused while old names hold the slots. It reports whether a
// value was added.
func (gu *groupUsage) addApp(slot, start, cutoff int64, app map[string]structs.AppUsageValue) bool {
	added := false
	for name, v := range app {
		if !structs.ValidAppMetricName(name) || v.Samples <= 0 ||
			math.IsNaN(v.Avg) || math.IsInf(v.Avg, 0) || math.IsNaN(v.Max) || math.IsInf(v.Max, 0) {
			continue
		}
		ring, ok := gu.app[name]
		if !ok {
			if len(gu.app) >= structs.MaxAppMetricsPerGroup {
				gu.dropStaleApp(cutoff)
				if len(gu.app) >= structs.MaxAppMetricsPerGroup {
					continue
				}
			}
			// A new ring is empty: its bucket takes the value, unless the
			// value alone is too large for a sum.
			ring = &valueRing{}
			if !ring.add(slot, start, v) {
				continue
			}
			if gu.app == nil {
				gu.app = map[string]*valueRing{}
			}
			gu.app[name] = ring
			added = true
			continue
		}
		if ring.add(slot, start, v) {
			added = true
		}
	}
	return added
}

// dropStaleApp frees the rings whose newest bucket starts before cutoff
// (Unix nanoseconds).
func (gu *groupUsage) dropStaleApp(cutoff int64) {
	for name, ring := range gu.app {
		var newest int64
		for i := range ring.buckets {
			newest = max(newest, ring.buckets[i].start)
		}
		if newest < cutoff {
			delete(gu.app, name)
		}
	}
}

// queryApp aggregates one application value of a task group received in
// [from, to], limited to the collector's window, like query.
func (c *usageCollector) queryApp(now time.Time, key targetKey, name string, from, to time.Time) (usageAggregate, error) {
	c.l.Lock()
	defer c.l.Unlock()

	if !c.active || now.Sub(c.started) < c.window {
		return usageAggregate{}, ErrInsufficientData
	}

	gu, ok := c.groups[key]
	if !ok {
		return usageAggregate{}, errNoUsage
	}
	ring, ok := gu.app[name]
	if !ok {
		return usageAggregate{}, errNoUsage
	}

	fromNano, toNano := c.rangeLocked(now, from, to)
	agg, ok := ring.aggregate(fromNano, toNano, int64(c.bucketWidth))
	if !ok {
		return usageAggregate{}, errNoUsage
	}
	return agg, nil
}

// aggregate returns the weighted average and the largest maximum of the
// buckets that overlap [fromNano, toNano] (Unix nanoseconds), each width
// nanoseconds long; ok is false when none holds a value.
func (r *valueRing) aggregate(fromNano, toNano, width int64) (agg usageAggregate, ok bool) {
	var weight, sum float64
	maxValue := math.Inf(-1) // the values may all be negative
	for i := range r.buckets {
		b := &r.buckets[i]
		if b.start == 0 || b.weight == 0 || b.start+width <= fromNano || b.start > toNano {
			continue
		}
		weight += b.weight
		sum += b.sum
		maxValue = max(maxValue, b.max)
	}
	if weight == 0 {
		return usageAggregate{}, false
	}
	return usageAggregate{avg: sum / weight, max: maxValue}, true
}

// numGroups returns the number of targets kept: task groups, and the custom
// objects values were reported for. The gauge autoscaler.usage.groups counts
// them all.
func (c *usageCollector) numGroups() int {
	c.l.Lock()
	defer c.l.Unlock()
	return len(c.groups)
}

// RecordUsage hands a task group usage report received with
// Node.UpdateAlloc to the collector. Reports are ignored while the
// autoscaler does not run on this server.
func (a *Autoscaler) RecordUsage(report *structs.TaskGroupUsageReport) {
	a.usage.record(a.now(), report)
}

// UsageGroups returns the number of targets with usage data: task groups and
// custom objects (the gauge autoscaler.usage.groups counts both).
func (a *Autoscaler) UsageGroups() int {
	return a.usage.numGroups()
}

// UsageInterval returns the aggregation window the clients should use for
// their task group usage reports, or zero if the built-in autoscaler is
// disabled and clients should not send them.
func (a *Autoscaler) UsageInterval() time.Duration {
	a.l.Lock()
	defer a.l.Unlock()
	if !a.config.Enabled {
		return 0
	}
	if a.config.ClientMetricsInterval <= 0 {
		return DefaultClientMetricsInterval
	}
	return a.config.ClientMetricsInterval
}
