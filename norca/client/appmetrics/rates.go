// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package appmetrics

import (
	"sync"
	"time"
)

const (
	// baselineIntervals is how many read intervals a counter's previous
	// reading may be old and still give a rate.
	baselineIntervals = 3
	// minBaselineAge is the least age limit: with a short interval, a read
	// or two that timed out do not cost the baseline.
	minBaselineAge = 10 * time.Second
)

// MaxBaselineAge returns the age limit of a counter's previous reading for
// an application read every interval: baselineIntervals intervals, at least
// minBaselineAge.
func MaxBaselineAge(interval time.Duration) time.Duration {
	return max(baselineIntervals*interval, minBaselineAge)
}

type counterSample struct {
	value float64
	at    time.Time
}

// Rates turns the counter readings of one application into per-second rates.
// It keeps the previous value and time of every counter name. The zero value
// is ready to use; dropping the Rates forgets everything.
type Rates struct {
	mu   sync.Mutex
	prev map[string]counterSample
}

// Values returns the value to report for each reading at the time at. A gauge
// is returned as it is. A counter is returned as the increase per second since
// its previous reading; it has no value on its first reading, after a decrease
// (the application restarted) and when time did not advance. A counter that is
// missing from readings is forgotten, so its next reading starts over. An
// unreadable reading has no value and changes nothing: the next reading of the
// counter gives the rate since the last one that was read.
//
// A previous reading older than maxAge gives no rate either, and the counter
// starts over: the mean increase over a long time without a reading is not the
// rate now, and a restart in that time shows only if the counter is still
// below its old value. A maxAge that is not positive sets no limit.
func (r *Rates) Values(at time.Time, maxAge time.Duration, readings map[string]Reading) map[string]float64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	tooOld := func(prev counterSample) bool {
		return maxAge > 0 && at.Sub(prev.at) > maxAge
	}

	next := make(map[string]counterSample, len(readings))
	out := make(map[string]float64, len(readings))
	for name, rd := range readings {
		if rd.Unreadable {
			if prev, seen := r.prev[name]; seen && !tooOld(prev) {
				next[name] = prev
			}
			continue
		}
		if !finite(rd.Value) {
			continue
		}
		if !rd.Counter {
			out[name] = rd.Value
			continue
		}
		prev, seen := r.prev[name]
		switch {
		case !seen || tooOld(prev):
			next[name] = counterSample{rd.Value, at}
		case !at.After(prev.at):
			next[name] = prev // keep the older baseline
		case rd.Value < prev.value:
			next[name] = counterSample{rd.Value, at}
		default:
			rate := (rd.Value - prev.value) / at.Sub(prev.at).Seconds()
			if finite(rate) {
				out[name] = rate
			}
			next[name] = counterSample{rd.Value, at}
		}
	}
	r.prev = next
	return out
}
