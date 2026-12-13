// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package appmetrics

import (
	"sync"
	"time"
)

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
func (r *Rates) Values(at time.Time, readings map[string]Reading) map[string]float64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	next := make(map[string]counterSample, len(readings))
	out := make(map[string]float64, len(readings))
	for name, rd := range readings {
		if rd.Unreadable {
			if prev, seen := r.prev[name]; seen {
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
		case !seen:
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
