// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"os"
	"testing"
)

// measureEnv runs TestFleet_Measure.
const measureEnv = "NORCA_SCHED_FLEET_TABLE"

// TestFleet_Measure counts over the seeds of the random fleets what node scaling
// costs and what it leaves without a place. It checks nothing: the numbers are to be
// compared between two versions of the code. NORCA_SCHED_FLEET is the number of
// seeds, 60 without it. The last kind of run lasts four hours instead of 30 minutes,
// with a scale down in each group.
func TestFleet_Measure(t *testing.T) {
	if os.Getenv(measureEnv) == "" {
		t.Skip("set " + measureEnv + "=1 to run it")
	}
	for _, tc := range []struct {
		name   string
		random fleetRandom
		stand  bool
	}{
		{name: "single", random: fleetRandom{shape: simpleWork, alike: true, single: true}},
		{name: "mixed", random: fleetRandom{shape: simpleWork, alike: true}},
		{name: "open", random: fleetRandom{shape: openWork}},
		{name: "stand", random: fleetRandom{shape: openWork}, stand: true},
	} {
		t.Run(tc.name, func(t *testing.T) { measureFleets(t, tc.random, tc.stand) })
	}
}

func measureFleets(t *testing.T, r fleetRandom, stand bool) {
	t.Helper()
	first, last := fleetSeeds(t, 60)
	var runs, waits, unverifiable, unhelped, bought, empty, removed, again, againRuns int
	for seed := first; seed < last; seed++ {
		groups, jobs := randomFleet(seed, r)
		ticks, start := 60, 0
		for i, g := range groups {
			if stand {
				ticks, g.start, g.min = 480, 6, 1
				g.spec = map[string]any{
					"policy":         map[string]any{"scale_down": map[string]any{}},
					"headroom_nodes": float64((int(seed) + i) % 3),
				}
			}
			start += g.start
		}
		f := runFleet(t, seed, nil, groups, jobs, ticks)
		runs++
		switch {
		case len(f.givenUp()) > 0:
			waits++
		case len(f.waiting) > 0:
			unverifiable++
		}
		if len(f.unhelped) > 0 {
			unhelped++
		}
		bought += f.made - start
		empty += len(f.empty)
		seen := false
		for _, g := range groups {
			h, down := f.history[g.name], int64(0)
			for i := 1; i < len(h); i++ {
				if h[i] < h[i-1] {
					removed += int(h[i-1] - h[i])
					down += h[i-1] - h[i]
				}
				if h[i] > h[i-1] && down > 0 {
					back := min(down, h[i]-h[i-1])
					down -= back
					again += int(back)
					seen = true
				}
			}
		}
		if seen {
			againRuns++
		}
	}
	t.Logf("runs %d; with work given up that a new node would take %d, more only unverifiable %d; with work that none would take %d; "+
		"nodes bought %d; empty at the end %d; scales lowered by %d, raised again by %d in %d runs",
		runs, waits, unverifiable, unhelped, bought, empty, removed, again, againRuns)
}
