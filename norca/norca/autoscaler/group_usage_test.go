// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/shoenig/test/must"
)

// sampledUse makes the gauges of the harness answer from one sample each 30 seconds, the
// newest last: the ready nodes, and how many of them are allocated.
func sampledUse(h *harness, now time.Time, samples ...[2]float64) {
	h.deps.GaugePoints = func(metric string, _ map[string]string, from, to time.Time) (map[int64]float64, error) {
		points := map[int64]float64{}
		for i, s := range samples {
			at := now.Add(-time.Duration(len(samples)-1-i)*30*time.Second - 10*time.Second)
			if at.Before(from) || at.After(to) {
				continue
			}
			points[at.Unix()] = s[1] / s[0] * 100
			if metric == metricsstore.MetricNodeGroupNodesReady {
				points[at.Unix()] = s[0]
			}
		}
		return points, nil
	}
	h.newRunner()
}

// The allocated part of a group is what its nodes carry, also while the number of the
// nodes changes. The other groups of the pool get their reserve from it, so an error of a
// hundredth of a node would raise one of them by a whole node.
func TestGroupUsage_NodesChange(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name    string
		samples [][2]float64
		used    float64
	}{
		{"the same nodes", [][2]float64{{6, 4}, {6, 4}, {6, 4}, {6, 4}}, 4},
		{"a node joined just now", [][2]float64{{6, 4}, {6, 4}, {6, 4}, {7, 4}}, 4},
		{"a node joined a minute ago", [][2]float64{{6, 4}, {6, 4}, {7, 4}, {7, 4}}, 4},
		{"a node went", [][2]float64{{7, 4}, {6, 4}, {6, 4}, {6, 4}}, 4},
		{"a node each half minute", [][2]float64{{4, 4}, {5, 4}, {6, 4}, {7, 4}}, 4},
		{"the work changes and the nodes do not", [][2]float64{{6, 2}, {6, 2}, {6, 4}, {6, 4}}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := demandHarness(t, []testGroup{downGroup("workers-a", "dc-a", nil)}, nil)
			sampledUse(h, h.clock.Now(), tc.samples...)
			groups, err := h.runner.readDemandGroups(h.clock.Now())
			must.NoError(t, err)
			must.Len(t, 1, groups)
			nodes, share, ok := h.runner.groupUsage(groups[0].policy, h.clock.Now())
			must.True(t, ok)
			must.InDelta(t, tc.used, nodes*share, 1e-9)
		})
	}
}
