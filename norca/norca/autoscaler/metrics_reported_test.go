// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

func reportedMsg(job string, at time.Time, ttl time.Duration, values map[string]float64) *structs.ReportedMetrics {
	return &structs.ReportedMetrics{
		Namespace: structs.DefaultNamespace,
		Target:    structs.MetricsTarget{Job: job, Group: "web"},
		Values:    values,
		TTL:       ttl,
		At:        at,
		Server:    "srv",
	}
}

func TestUsageCollector_RecordReported(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	key := webKey("api")

	// Inactive (not the leader): the message is ignored.
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), time.Minute, map[string]float64{"queue_depth": 1}))
	must.Eq(t, 0, c.numGroups())

	c.setActive(true, 5*time.Minute, clock.Now())
	at := clock.Now().Add(-time.Second)
	c.recordReported(clock.Now(), reportedMsg("api", at, time.Minute, map[string]float64{"queue_depth": 1240}))

	ring := c.groups[key].reported["queue_depth"]
	must.NotNil(t, ring)
	must.Eq(t, at, ring.lastAt)
	must.Eq(t, time.Minute, ring.lastTTL)

	// A later message moves the last time and the ttl; an older one does not.
	later := clock.Now()
	c.recordReported(clock.Now(), reportedMsg("api", later, 2*time.Minute, map[string]float64{"queue_depth": 1}))
	c.recordReported(clock.Now(), reportedMsg("api", at, 9*time.Minute, map[string]float64{"queue_depth": 1}))
	must.Eq(t, later, ring.lastAt)
	must.Eq(t, 2*time.Minute, ring.lastTTL)
}

func TestUsageCollector_ReportedIgnoresUnusable(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, clock.Now())

	c.recordReported(clock.Now(), nil)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, map[string]float64{
		"nan": math.NaN(), "inf": math.Inf(-1), "Bad-Name": 1,
	}))
	obj := reportedMsg("api", clock.Now(), 0, map[string]float64{"queue_depth": 1})
	obj.Target = structs.MetricsTarget{Object: "x"}
	c.recordReported(clock.Now(), obj)
	noJob := reportedMsg("", clock.Now(), 0, map[string]float64{"queue_depth": 1})
	c.recordReported(clock.Now(), noJob)
	must.Eq(t, 0, c.numGroups())
}

// A group keeps 16 reported names; the rings of names that did not report for
// a window are freed first, so the names of a new job version are not
// refused while old names hold the slots.
func TestUsageCollector_ReportedNameCapAndStale(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	key := webKey("api")

	names := func(prefix string, n int) map[string]float64 {
		m := map[string]float64{}
		for i := 0; i < n; i++ {
			m[fmt.Sprintf("%s%02d", prefix, i)] = 5
		}
		return m
	}
	record := func(values map[string]float64) {
		c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, values))
	}

	record(names("old", structs.MaxAppMetricsPerGroup))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(c.groups[key].reported))

	clock.Advance(30 * time.Second)
	record(names("new", 1))
	must.MapNotContainsKey(t, c.groups[key].reported, "new00")

	clock.Advance(45 * time.Second)
	record(names("new", structs.MaxAppMetricsPerGroup))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(c.groups[key].reported))
	must.MapContainsKey(t, c.groups[key].reported, "new15")
	must.MapNotContainsKey(t, c.groups[key].reported, "old00")

	// The reported names and the application names are counted apart.
	must.Eq(t, 0, len(c.groups[key].app))
}

func TestAutoscaler_RecordReportedLeaderOnly(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	a := New(hclog.NewNullLogger(), &Config{Enabled: true, MetricsWindow: time.Minute}, &Deps{
		Now:          clock.Now,
		ServersReady: func() bool { return false },
	})
	key := metricsstore.GroupKey{Namespace: structs.DefaultNamespace, Job: "api", Group: "web"}
	msg := reportedMsg("api", clock.Now(), time.Minute, map[string]float64{"queue_depth": 3})

	a.RecordReported(msg)
	must.False(t, a.HasReported(key, "queue_depth"), must.Sprint("followers ignore the message"))

	a.SetLeader(true)
	t.Cleanup(a.Stop)
	a.RecordReported(msg)
	must.True(t, a.HasReported(key, "queue_depth"))
	must.False(t, a.HasReported(key, "other"))

	a.SetLeader(false)
	must.False(t, a.HasReported(key, "queue_depth"), must.Sprint("losing leadership drops the data"))
}
