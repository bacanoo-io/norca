// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"slices"
	"time"
)

// The store remembers times, some of them across a restart: the end of what it
// has written, the newest report, the last point of each series. It leaves out
// what is before them. When the clock of the server was ahead for a moment (a
// virtual machine that starts with a wrong clock, a wrong answer of a time
// server), these times lie in the future, and the store would take nothing
// until they come. So they are set back once they are ahead of the clock.

// aheadIntervals is how many sample intervals a time may be ahead of the
// clock: the window of now ends after now, and a clock is set back a little
// now and then.
const aheadIntervals = 2

// aheadLimit returns the latest time (Unix seconds) that is not ahead of the
// clock.
func (s *Store) aheadLimit(now time.Time) int64 {
	return now.Unix() + aheadIntervals*int64(s.cfg.SampleInterval/time.Second)
}

// setBack sets the times that are ahead of the clock back, and logs it. The
// windows measured under the wrong clock and not written yet are dropped. The
// points that are written stay: they cannot be told from right ones, as a
// clock that is behind, after which this is called as well, looks the same.
// Nor are the last points of the series looked at here, but in forget: that
// can wait until the clock is right.
func (s *Store) setBack(now time.Time) {
	limit := s.aheadLimit(now)
	ahead := s.setBackIndex(now, limit)

	// More than one partition of the future would keep the databases from
	// taking the points of now. The databases are asked each time: the points
	// are in the files, which know nothing of the index.
	to := time.Unix(limit, 0)
	inMain, inHosts := s.main.db.SetBack(to), s.hosts.db.SetBack(to)
	if ahead == 0 && !inMain && !inHosts {
		return
	}
	s.logger.Warn("the clock of the server was ahead, or is behind: times of the metrics store that lie in the future are set back, and metrics of that time may be missing",
		"now", now.UTC().Format(time.RFC3339), "ahead", (time.Duration(ahead) * time.Second).String())
}

// setBackIndex does the part of setBack in memory, and returns by how many
// seconds the latest time was ahead; 0 when none was beyond limit.
func (s *Store) setBackIndex(now time.Time, limit int64) int64 {
	interval := int64(s.cfg.SampleInterval / time.Second)
	at := now.Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	latest := at
	beyond := func(ts int64) bool {
		if ts <= limit {
			return false
		}
		latest = max(latest, ts)
		return true
	}

	if beyond(s.written) {
		// The window of now may have been written before the clock was set
		// back: a window is written once.
		s.written = at - at%interval + interval
	}
	if beyond(s.newest) {
		s.newest = at
	}
	if beyond(s.lastReport) {
		// The reports of that time are not where they belong: a gap.
		s.unbrokenSince, s.lastReport, s.reportGap = 0, 0, 0
	}
	for start := range s.pending {
		if beyond(start) {
			delete(s.pending, start)
		}
	}
	for start := range s.gaugePending {
		if beyond(start) {
			delete(s.gaugePending, start)
		}
	}
	for _, gs := range s.series {
		gs.samples = slices.DeleteFunc(gs.samples, func(n windowSamples) bool { return beyond(n.start) })
	}
	// An older report does not replace a later one.
	for id, n := range s.live {
		if beyond(n.at.Unix()) {
			delete(s.live, id)
		}
	}
	for key, last := range s.reportedLast {
		if beyond(last.At.Unix()) {
			delete(s.reportedLast, key)
		}
	}
	if latest > at {
		s.seriesDirty = true
	}
	return latest - at
}

// setBackLast sets the last points of the series that are ahead of the clock
// back to now, or the series would never be forgotten; s.mu is held.
func (s *Store) setBackLast(now time.Time) {
	limit, at := s.aheadLimit(now), now.Unix()
	setBackValues(s.groupLast, limit, at)
	setBackValues(s.gaugeLast, limit, at)
	for _, gs := range s.series {
		setBackValues(gs.app, limit, at)
		setBackValues(gs.reported, limit, at)
	}
}

func setBackValues[K comparable](last map[K]int64, limit, at int64) {
	for key, ts := range last {
		if ts > limit {
			last[key] = at
		}
	}
}
