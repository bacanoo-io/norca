// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

func nodeLabels(id string) map[string]string {
	return map[string]string{"node": id, "dc": "dc1", "pool": "default", "class": ""}
}

// wholeHost is a report with every value a node has.
var wholeHost = &structs.NodeHostUsage{Samples: 1, CPUTotalMHz: 1, MemoryTotalMB: 1, DiskTotalMB: 1}

// The nodes and the cluster are recorded also when the jobs have used up
// max_series, and the other way round.
func TestStore_JobsLeaveTheShareOfTheCluster(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	cfg.MaxSeries = withReserve(2 * seriesPerGroup)
	s := openTest(t, cfg)

	now := time.Now()
	for i := range 5 {
		s.Ingest(usage(fmt.Sprintf("job%d", i), 1, 1, 1), now)
	}
	must.Len(t, 2, s.Groups())
	must.Eq(t, 3, s.Status().DroppedGroups)

	pool := map[string]string{"dc": "dc1", "pool": "default"}
	other := map[string]string{"dc": "made-up-by-a-job", "pool": "default"}
	s.RecordNodeHost(nodeLabels("n1"), wholeHost, now)
	s.RecordGauges(now, []Gauge{
		{Metric: MetricNodesDown, Labels: pool, Value: 0},
		{Metric: MetricClusterBlockedCPU, Labels: pool, Value: 1},
		{Metric: MetricQuotaCPUUsed, Labels: map[string]string{"quota": "team"}, Value: 1},
		// These are of the jobs: they do not fit.
		{Metric: MetricClusterBlockedCPU, Labels: other, Value: 1},
		{Metric: MetricJobsRunning, Labels: map[string]string{"ns": "default"}, Value: 1},
	})
	check := func(s *Store) {
		t.Helper()
		must.Len(t, 7+3, s.Gauges())
		st := s.Status()
		must.Eq(t, 2*seriesPerGroup, st.Series)
		must.Eq(t, cfg.MaxSeries, st.MaxSeries)
		must.Eq(t, 2*(7+3), st.ClusterSeries)
		must.Eq(t, clusterSeriesLimit, st.MaxClusterSeries)
		must.Eq(t, uint64(0), st.DroppedClusterSeries)
	}
	check(s)
	must.Eq(t, 5, s.Status().DroppedGroups)
	must.NoError(t, s.Close())
	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	check(s)

	// The gauges of the cluster leave the jobs their share.
	next := *cfg
	next.MaxSeries = withReserve(3 * seriesPerGroup)
	must.NoError(t, s.Reload(&next))
	s.Ingest(usage("job9", 1, 1, 1), now.Add(time.Minute))
	must.Len(t, 3, s.Groups())
}

// The blocked work of a datacenter without nodes counts as a series of the
// jobs, also after a restart, whatever the order of the gauges in the file is.
func TestStore_BlockedWorkOfJobDatacenters(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	s := openTest(t, cfg)
	pool := map[string]string{"dc": "dc1", "pool": "default"}
	other := map[string]string{"dc": "dc2", "pool": "default"}
	s.RecordGauges(time.Now(), []Gauge{
		{Metric: MetricNodesDown, Labels: pool},
		{Metric: MetricClusterBlockedEvals, Labels: pool},
		{Metric: MetricClusterBlockedEvals, Labels: other},
	})
	must.Eq(t, 2, s.Status().Series)
	must.Eq(t, 4, s.Status().ClusterSeries)
	must.NoError(t, s.Close())
	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	must.Eq(t, 2, s.Status().Series)
	must.Eq(t, 4, s.Status().ClusterSeries)
	must.Eq(t, 6, s.forget(time.Now().Add(48*time.Hour)))
	must.Eq(t, 0, s.Status().Series)
	must.Eq(t, 0, s.Status().ClusterSeries)
}

// There is room for 10,000 nodes with the default settings, and the nodes
// leave room for the gauges of the cluster.
func TestStore_RoomForTheNodes(t *testing.T) {
	ci.Parallel(t)
	cfg := DefaultConfig() // in memory
	s := openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()

	now := time.Now()
	const perNode = 14
	const nodes = nodeSeriesLimit / perNode
	must.GreaterEq(t, 10_000, nodes)
	for i := range nodes + 10 {
		s.RecordNodeHost(nodeLabels(fmt.Sprintf("n%05d", i)), wholeHost, now)
	}
	st := s.Status()
	must.LessEq(t, nodeSeriesLimit, st.ClusterSeries)
	must.GreaterEq(t, nodes*perNode, st.ClusterSeries)
	must.Positive(t, st.DroppedClusterSeries)
	must.Eq(t, uint64(0), st.DroppedGroups)
	must.Eq(t, 0, st.Series)

	s.RecordGauges(now, []Gauge{{Metric: MetricClusterNodesReady, Labels: map[string]string{"dc": "dc1", "pool": "default"}, Value: 1}})
	must.Eq(t, st.ClusterSeries+2, s.Status().ClusterSeries)
}

// Refused series are in the log once an hour for each share, not each time.
func TestStore_WarnsOfRefusedSeries(t *testing.T) {
	ci.Parallel(t)
	var buf bytes.Buffer
	cfg := testConfig("")
	cfg.MaxSeries = 1
	s, err := Open(cfg, hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Warn}))
	must.NoError(t, err)

	now := time.Now()
	warnings := func(at time.Time) int {
		t.Helper()
		s.warnRefused(at)
		return strings.Count(buf.String(), "raise max_series")
	}
	must.Eq(t, 0, warnings(now)) // nothing was refused
	for i := range 10 {
		s.Ingest(usage(fmt.Sprintf("job%d", i), 1, 1, 1), now)
	}
	must.Eq(t, 1, warnings(now))
	must.StrContains(t, buf.String(), "job9")
	s.Ingest(usage("job1", 1, 1, 1), now)
	must.Eq(t, 1, warnings(now.Add(59*time.Minute)))
	must.Eq(t, 2, warnings(now.Add(time.Hour)))
	must.Eq(t, 2, warnings(now.Add(3*time.Hour))) // nothing since
	must.StrNotContains(t, buf.String(), "gauges of the cluster")
	must.NoError(t, s.Close())
}
