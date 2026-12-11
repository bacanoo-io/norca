// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"maps"
	"math"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

// reportedRing is the window of one value an operator reported for a task
// group: the buckets of its reports, and when the newest report was taken and
// how long it asked its values to stay current.
type reportedRing struct {
	valueRing

	// lastAt is when the newest message was taken by its server, lastTTL the
	// time to live it asked for (0 when it asked for none).
	lastAt  time.Time
	lastTTL time.Duration
}

// recordReported adds the values of a message to the rings of its task group,
// at now. Only a task group is a target; a name that is not valid, a value
// that is not a number and a name beyond the limit per group are left out.
// When the limit is reached, the rings of names that did not report since the
// start of the window are freed first, as for the application values.
func (c *usageCollector) recordReported(now time.Time, msg *structs.ReportedMetrics) {
	if msg == nil || msg.Target.Object != "" || msg.Target.Job == "" || msg.Target.Group == "" {
		return
	}

	c.l.Lock()
	defer c.l.Unlock()

	if !c.active {
		return
	}

	ns := msg.Namespace
	if ns == "" {
		ns = structs.DefaultNamespace
	}
	key := targetKey{namespace: ns, job: msg.Target.Job, group: msg.Target.Group}

	gu, existed := c.groups[key]
	if !existed {
		if len(c.groups) >= maxUsageGroups {
			metrics.IncrCounter([]string{"autoscaler", "usage", "dropped"}, 1)
			return
		}
		gu = &groupUsage{}
	}

	nowNano := now.UnixNano()
	width := int64(c.bucketWidth)
	start := nowNano - nowNano%width
	slot := (nowNano / width) % usageBuckets
	if !gu.addReported(slot, start, nowNano-int64(c.window), msg) {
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

// addReported adds the values of a message to their rings, and reports
// whether a value was added.
func (gu *groupUsage) addReported(slot, start, cutoff int64, msg *structs.ReportedMetrics) bool {
	added := false
	for _, name := range slices.Sorted(maps.Keys(msg.Values)) {
		v := msg.Values[name]
		if !structs.ValidAppMetricName(name) || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		ring, ok := gu.reported[name]
		if !ok {
			if len(gu.reported) >= structs.MaxAppMetricsPerGroup {
				gu.dropStaleReported(cutoff)
				if len(gu.reported) >= structs.MaxAppMetricsPerGroup {
					continue
				}
			}
			ring = &reportedRing{}
			if gu.reported == nil {
				gu.reported = map[string]*reportedRing{}
			}
			gu.reported[name] = ring
		}
		if ring.buckets[slot].start > start {
			continue
		}
		ring.add(slot, start, structs.AppUsageValue{Avg: v, Max: v, Samples: 1})
		if msg.At.After(ring.lastAt) {
			ring.lastAt, ring.lastTTL = msg.At, msg.TTL
		}
		added = true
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

// RecordReported hands the values an operator reported for a task group to
// the collector. Messages are ignored while the autoscaler does not run on
// this server, so only the leader keeps them.
func (a *Autoscaler) RecordReported(msg *structs.ReportedMetrics) {
	a.usage.recordReported(a.now(), msg)
}

// HasReported reports whether the leader keeps values reported under name for
// the task group. It is meant for tests.
func (a *Autoscaler) HasReported(key metricsstore.GroupKey, name string) bool {
	c := a.usage
	c.l.Lock()
	defer c.l.Unlock()
	gu, ok := c.groups[targetKey{namespace: key.Namespace, job: key.Job, group: key.Group}]
	if !ok {
		return false
	}
	_, ok = gu.reported[name]
	return ok
}
