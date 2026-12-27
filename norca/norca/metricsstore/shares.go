// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"slices"
	"strings"
	"time"
)

// The series have two shares. That of the jobs is max_series: the task groups,
// their application and reported values, and the gauges of what is in a
// namespace. That of the cluster has a fixed limit: the nodes, the datacenters
// and node pools, the quotas and the servers. Whoever may run jobs decides how
// many series the first one gets, so it must not take the room of the second.
const (
	// nodeSeriesLimit is where the series of new nodes (norca.node.*) stop. A
	// node has 14, so there is room for 10,000 nodes, and for some that were
	// replaced: their series stay for host_retention.
	nodeSeriesLimit = 150_000

	// clusterSeriesLimit is the limit of the whole share: the nodes leave the
	// rest to the gauges of the cluster.
	clusterSeriesLimit = nodeSeriesLimit + 10_000

	// refusedWarnInterval is the least time between two warnings that series
	// of one share are refused.
	refusedWarnInterval = time.Hour
)

// refusedSeries is what the warning about the refused series of a share needs.
type refusedSeries struct {
	// example is one that was refused since the last warning, "" for none.
	example string
	warned  time.Time
}

// ofJobsLocked reports whether a gauge series belongs to the share of the
// jobs: it is about something in a namespace, or about the blocked work of a
// datacenter that has no nodes. The jobs name their datacenters themselves, so
// they could make any number of the latter. s.mu is held.
func (s *Store) ofJobsLocked(metric string, labels map[string]string) bool {
	if slices.Contains(gaugeLabelsOf(metric), "ns") {
		return true
	}
	switch metric {
	case MetricClusterBlockedCPU, MetricClusterBlockedMemory, MetricClusterBlockedEvals,
		MetricClusterBlockedAllocsExclusive, MetricClusterBlockedUnverifiable:
	default:
		return false
	}
	// The servers sample the nodes by state before the blocked work, for every
	// datacenter and node pool with a node.
	_, hasNodes := s.gauges[gaugeKey(MetricNodesDown, labels)]
	return !hasNodes
}

// admitGaugeLocked reports whether a new series of a gauge metric fits into
// its share, and counts it when it does not; s.mu is held.
func (s *Store) admitGaugeLocked(metric string, labels map[string]string, ofJobs bool) bool {
	n := gaugeSeriesCount(metric)
	if ofJobs {
		scaled := scalingGauge(metric)
		if s.admitLocked(n, scaled) {
			return true
		}
		example := metric + " in namespace " + labels["ns"]
		if labels["ns"] == "" {
			example = metric
		}
		s.refusedLocked(scaled, example)
		return false
	}
	// No max_series is no limit here either.
	ofNode := strings.HasPrefix(metric, "norca.node.")
	limit := clusterSeriesLimit
	if ofNode {
		limit = nodeSeriesLimit
	}
	if s.cfg.MaxSeries <= 0 || s.clusterSeriesLocked()+n <= limit {
		return true
	}
	s.droppedClusterSeries.Add(1)
	s.refusedCluster.example = metric
	if ofNode {
		s.refusedCluster.example += " of node " + labels["node"]
	}
	return false
}

// addGaugeLocked and dropGaugeLocked keep the gauge series with their counts
// and indexes; s.mu is held.
func (s *Store) addGaugeLocked(key string, g GaugeSeries, ofJobs bool) {
	s.gauges[key] = g
	s.indexObjectNameLocked(key, g, true)
	if SingleValueGauge(g.Metric) {
		s.singleGauges++
	}
	if ofJobs {
		s.jobGauges[key] = struct{}{}
	}
}

func (s *Store) dropGaugeLocked(key string) {
	g := s.gauges[key]
	s.indexObjectNameLocked(key, g, false)
	if SingleValueGauge(g.Metric) {
		s.singleGauges--
	}
	delete(s.gauges, key)
	delete(s.gaugeLast, key)
	delete(s.jobGauges, key)
}

// jobSeriesLocked is the number of series in the share of the jobs, which
// max_series limits; s.mu is held. A gauge stored as one series is one of the
// scaling, which are all in it.
func (s *Store) jobSeriesLocked() int {
	return len(s.series)*seriesPerGroup + 2*(s.appNames+s.reportedNames) + 2*len(s.jobGauges) - s.singleGauges
}

// clusterSeriesLocked is the number of series in the share of the cluster;
// s.mu is held.
func (s *Store) clusterSeriesLocked() int {
	return 2 * (len(s.gauges) - len(s.jobGauges))
}

// warnRefused logs that new series did not fit into a share since the last
// warning, at most once in refusedWarnInterval for each share: the same series
// are refused again in every interval.
func (s *Store) warnRefused(now time.Time) {
	take := func(r *refusedSeries) string {
		if r.example == "" || (!r.warned.IsZero() && now.Sub(r.warned) < refusedWarnInterval) {
			return ""
		}
		example := r.example
		*r = refusedSeries{warned: now}
		return example
	}
	s.mu.Lock()
	job, cluster := take(&s.refusedJobs), take(&s.refusedCluster)
	jobSeries, clusterSeries, maxSeries := s.jobSeriesLocked(), s.clusterSeriesLocked(), s.cfg.MaxSeries
	s.mu.Unlock()
	if job != "" {
		s.logger.Warn("new task groups or values of jobs have no history: the series of the jobs are at their limit; raise max_series",
			"series", jobSeries, "max_series", maxSeries, "example", job)
	}
	if cluster != "" {
		s.logger.Warn("new nodes or gauges of the cluster have no history: their series are at their limit",
			"series", clusterSeries, "limit", clusterSeriesLimit, "example", cluster)
	}
}
