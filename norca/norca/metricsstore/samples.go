// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The databases hold an average for each interval and not the number of samples it
// comes from. A new leader needs that number for the window of its autoscaler:
// without it 30 seconds of a whole group weighed as much as one sample of one
// allocation. Every server takes all reports, so each keeps the numbers of its
// newest intervals in memory. After a restart it has none of the intervals before.

// defaultKeepSamples is how long the numbers are kept until KeepSamples is called.
const defaultKeepSamples = 5 * time.Minute

// windowSamples are the samples of a task group in one interval.
type windowSamples struct {
	start int64
	usage int
	app   map[string]int
}

// samplesOf returns the samples of a window.
func samplesOf(start int64, w *window) windowSamples {
	n := windowSamples{start: start, usage: int(w.weight[metricIndex(MetricCPU)])}
	for name, a := range w.app {
		if n.app == nil {
			n.app = make(map[string]int, len(w.app))
		}
		n.app[name] = int(a.weight)
	}
	return n
}

// set gives the usage of the interval its samples. What has no value there, and
// what no sample is known of, stays as it is.
func (n windowSamples) set(g *structs.TaskGroupUsage) {
	if g.Samples > 0 && n.usage > 0 {
		g.Samples = n.usage
	}
	for name, samples := range n.app {
		if v, ok := g.App[name]; ok && samples > 0 {
			v.Samples = samples
			g.App[name] = v
		}
	}
}

// KeepSamples sets how long the samples of the written intervals are kept: the
// window the autoscaler of a new leader is given.
func (s *Store) KeepSamples(window time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keepSamples = int64(window / time.Second)
}

// noteSamplesLocked keeps the samples of a window that is written, and drops those
// that are too old. The interval in which the time to keep starts belongs to it.
// s.mu is held.
func (s *Store) noteSamplesLocked(key GroupKey, start int64, w *window) {
	gs := s.series[key]
	if gs == nil {
		return
	}
	oldest := start - s.keepSamples
	gs.samples = slices.DeleteFunc(gs.samples, func(n windowSamples) bool { return n.start < oldest || n.start == start })
	if n := samplesOf(start, w); n.usage > 0 || len(n.app) > 0 {
		gs.samples = append(gs.samples, n)
	}
}
