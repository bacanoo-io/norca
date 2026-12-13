// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package appmetrics

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

var t0 = time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

func c(v float64) map[string]Reading {
	return map[string]Reading{"n": {Value: v, Counter: true}}
}

func TestRates_CounterRestart(t *testing.T) {
	var r Rates
	must.MapEmpty(t, r.Values(t0, 0, c(1000)))                          // first read: no value
	must.Eq(t, 10.0, r.Values(t0.Add(10*time.Second), 0, c(1100))["n"]) // increase per second
	must.MapEmpty(t, r.Values(t0.Add(20*time.Second), 0, c(50)))        // decrease is a restart
	must.Eq(t, 10.0, r.Values(t0.Add(30*time.Second), 0, c(150))["n"])
}

func TestRates_GaugePassesThrough(t *testing.T) {
	var r Rates
	got := r.Values(t0, 0, map[string]Reading{"g": {Value: 7}, "n": {Value: 5, Counter: true}})
	must.Eq(t, map[string]float64{"g": 7}, got)
}

func TestRates_NoTimeAdvance(t *testing.T) {
	var r Rates
	r.Values(t0, 0, c(10))
	must.MapEmpty(t, r.Values(t0, 0, c(20)))
	must.Eq(t, 1.0, r.Values(t0.Add(10*time.Second), 0, c(20))["n"]) // baseline stayed at the first read
}

func TestRates_AbsentNameStartsOver(t *testing.T) {
	var r Rates
	r.Values(t0, 0, c(10))
	r.Values(t0.Add(time.Second), 0, nil)
	must.MapEmpty(t, r.Values(t0.Add(2*time.Second), 0, c(20)))
	must.Eq(t, 5.0, r.Values(t0.Add(4*time.Second), 0, c(30))["n"])
}

func TestRates_UnreadableKeepsBaseline(t *testing.T) {
	var r Rates
	r.Values(t0, 0, c(1000))
	bad := map[string]Reading{"n": {Unreadable: true}, "g": {Unreadable: true}}
	must.MapEmpty(t, r.Values(t0.Add(10*time.Second), 0, bad))
	// The rate is taken over the two intervals since the last value read.
	must.Eq(t, 10.0, r.Values(t0.Add(20*time.Second), 0, c(1200))["n"])
}

func TestRates_UnreadableFirstReading(t *testing.T) {
	var r Rates
	must.MapEmpty(t, r.Values(t0, 0, map[string]Reading{"n": {Unreadable: true}}))
	must.MapEmpty(t, r.Values(t0.Add(time.Second), 0, c(10)))
	must.Eq(t, 5.0, r.Values(t0.Add(3*time.Second), 0, c(20))["n"])
}

// A baseline that is too old gives no rate: the mean over a long gap is not
// the rate now, and a restart inside the gap may hide behind a higher value.
func TestRates_OldBaselineStartsOver(t *testing.T) {
	const maxAge = 30 * time.Second
	var r Rates
	r.Values(t0, maxAge, c(1000))
	must.Eq(t, 10.0, r.Values(t0.Add(30*time.Second), maxAge, c(1300))["n"]) // at the limit

	// 55 minutes without a value read, then a far higher counter.
	gap := t0.Add(55 * time.Minute)
	must.MapEmpty(t, r.Values(gap, maxAge, c(3_300_000)))
	must.Eq(t, 10.0, r.Values(gap.Add(10*time.Second), maxAge, c(3_300_100))["n"])
}

func TestRates_UnreadableDoesNotKeepOldBaseline(t *testing.T) {
	const maxAge = 30 * time.Second
	bad := map[string]Reading{"n": {Unreadable: true}}
	var r Rates
	r.Values(t0, maxAge, c(1000))
	for s := 10; s <= 40; s += 10 {
		must.MapEmpty(t, r.Values(t0.Add(time.Duration(s)*time.Second), maxAge, bad))
	}
	must.MapEmpty(t, r.Values(t0.Add(50*time.Second), maxAge, c(1500)))
	must.Eq(t, 10.0, r.Values(t0.Add(60*time.Second), maxAge, c(1600))["n"])
}

func TestMaxBaselineAge(t *testing.T) {
	must.Eq(t, 30*time.Second, MaxBaselineAge(10*time.Second))
	must.Eq(t, minBaselineAge, MaxBaselineAge(time.Second))
	must.Eq(t, minBaselineAge, MaxBaselineAge(0))
}
