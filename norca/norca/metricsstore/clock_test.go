// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// The clock of the server was ahead for a while, and the store wrote metrics
// under it. When the clock is right again the store takes metrics again, while
// it runs and after a restart, and says once what happened.
func TestStore_ClockWasAhead(t *testing.T) {
	ci.Parallel(t)
	for _, ahead := range []time.Duration{10 * time.Minute, 5 * time.Hour, 365 * 24 * time.Hour} {
		for _, restart := range []bool{false, true} {
			t.Run(ahead.String()+map[bool]string{true: ", restart"}[restart], func(t *testing.T) {
				var buf bytes.Buffer
				logger := hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Warn})
				cfg := testConfig(t.TempDir()) // partitions of 2 hours
				s, err := Open(cfg, logger)
				must.NoError(t, err)

				now := time.Now()
				healthy := []Gauge{{Metric: MetricAutopilotHealthy, Value: 1}}
				record := func(at time.Time) {
					s.Ingest(usage("api", 10, 50, 50), at)
					s.RecordGauges(at, healthy)
					s.RecordNodeHost(nodeLabels("n1"), wholeHost, at)
				}
				record(now.Add(-5 * time.Minute))
				// The metrics of two partitions, so that none is left to now.
				for _, at := range []time.Duration{ahead, ahead + cfg.PartitionDuration, ahead + 2*cfg.PartitionDuration} {
					record(now.Add(at))
					must.NoError(t, s.flush(now.Add(at+time.Minute)))
				}
				record(now.Add(ahead + 2*cfg.PartitionDuration + 5*time.Minute)) // not written yet

				if restart {
					s.seriesDirty = true
					must.NoError(t, s.saveSeries())
					close(s.stopCh) // the program was killed
					<-s.doneCh
					must.NoError(t, s.main.db.Close())
					must.NoError(t, s.hosts.db.Close())
					s, err = Open(cfg, logger)
					must.NoError(t, err)
				} else {
					s.setBack(now)
				}
				must.Eq(t, 1, strings.Count(buf.String(), "clock of the server"), must.Sprint(buf.String()))
				must.MapEmpty(t, s.pending)
				must.True(t, s.UnbrokenSince(now).IsZero())

				// From the next interval on everything is recorded.
				at := now.Add(cfg.SampleInterval)
				record(at)
				must.Eq(t, 0, s.Status().DroppedReports)
				must.False(t, s.UnbrokenSince(at).IsZero())
				must.NoError(t, s.flush(at.Add(cfg.SampleInterval)))
				from := now.Add(-time.Minute)
				points, _, err := s.Query(web, MetricCPU, from, at.Add(time.Minute), 0)
				must.NoError(t, err)
				must.Len(t, 1, points)
				for metric, labels := range map[string]map[string]string{MetricAutopilotHealthy: nil, MetricNodeMemoryTotalMB: nodeLabels("n1")} {
					points, _, err = s.QueryGauge(metric, labels, from, at.Add(time.Minute), 0)
					must.NoError(t, err)
					must.Len(t, 1, points, must.Sprint(metric))
				}
				// What was there before is still there.
				points, _, err = s.Query(web, MetricCPU, now.Add(-10*time.Minute), now.Add(-time.Minute), 0)
				must.NoError(t, err)
				must.Len(t, 1, points)

				s.setBack(now)
				must.Eq(t, 1, strings.Count(buf.String(), "clock of the server"))
				must.NoError(t, s.Close())
			})
		}
	}
}

// A series whose last point is in the future is forgotten after the retention
// like the others.
func TestStore_ForgetsSeriesFromTheFuture(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(""))
	defer func() { must.NoError(t, s.Close()) }()
	now := time.Now()
	ahead := now.Add(365 * 24 * time.Hour)
	s.Ingest(usage("api", 10, 50, 50), ahead)
	s.RecordGauges(ahead, []Gauge{{Metric: MetricAutopilotHealthy, Value: 1}})
	must.NoError(t, s.flush(ahead.Add(time.Minute)))

	must.Eq(t, 0, s.forget(now))
	must.Eq(t, seriesPerGroup+2, s.forget(now.Add(s.Retention()+time.Minute)))
	must.SliceEmpty(t, s.Groups())
	must.SliceEmpty(t, s.Gauges())
}

// A clock that goes back a little, and the window of now, change nothing.
func TestStore_ClockIsRight(t *testing.T) {
	ci.Parallel(t)
	var buf bytes.Buffer
	s, err := Open(testConfig(""), hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Warn}))
	must.NoError(t, err)
	now := time.Now()
	s.Ingest(usage("api", 10, 50, 50), now)
	since := s.UnbrokenSince(now)
	s.setBack(now)
	s.setBack(now.Add(-s.cfg.SampleInterval))
	must.MapLen(t, 1, s.pending)
	must.Eq(t, since, s.UnbrokenSince(now))
	must.Eq(t, "", buf.String())
	must.NoError(t, s.Close())
}
