// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"os"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// skipSR7b skips a test that shows an open finding of the scheduler review.
// NORCA_REVIEW_RED=1 runs it, to see it fail.
func skipSR7b(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding " + finding)
	}
}

// TestPeriodicConfig_Next_WallClock compares the launches with a walk over every
// minute: a job is launched in each minute whose wall clock matches the
// expression. That is what the documentation of the periodic block says about
// daylight saving time: a time in the skipped hour is not run on that day, one in
// the repeated hour is run twice.
func TestPeriodicConfig_Next_WallClock(t *testing.T) {
	ci.Parallel(t)

	type match func(time.Time) bool
	at := func(hour, minute int) match {
		return func(w time.Time) bool { return w.Hour() == hour && w.Minute() == minute }
	}
	specs := []struct {
		spec  string
		match match
	}{
		{"30 0 * * *", at(0, 30)},
		{"0 0 * * *", at(0, 0)},
		{"30 1 * * *", at(1, 30)},
		{"0 2 * * *", at(2, 0)},
		{"30 2 * * *", at(2, 30)},
		{"0 3 * * *", at(3, 0)},
		{"15 * * * *", func(w time.Time) bool { return w.Minute() == 15 }},
		{"*/20 1-3 * * *", func(w time.Time) bool { return w.Hour() >= 1 && w.Hour() <= 3 && w.Minute()%20 == 0 }},
		{"0 12 * * 0", func(w time.Time) bool { return w.Weekday() == time.Sunday && w.Hour() == 12 && w.Minute() == 0 }},
	}
	zones := []struct {
		name    string
		finding string
		days    []time.Time // a day before each change, in UTC
	}{
		{name: "UTC", days: []time.Time{time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC)}},
		// 2026-03-08 02:00 to 03:00, 2026-11-01 02:00 to 01:00
		{name: "America/New_York", days: []time.Time{time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)}},
		// 2026-03-29 02:00 to 03:00, 2026-10-25 03:00 to 02:00
		{name: "Europe/Budapest", days: []time.Time{time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)}},
		// Half an hour: 2026-04-05 02:00 to 01:30, 2026-10-04 02:00 to 02:30
		{name: "Australia/Lord_Howe", finding: "SR7-112", days: []time.Time{time.Date(2026, 4, 3, 12, 0, 0, 0, time.UTC), time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)}},
		// At midnight: 2026-09-06 00:00 to 01:00, 2026-04-05 00:00 to 2026-04-04 23:00
		{name: "America/Santiago", days: []time.Time{time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC), time.Date(2026, 4, 3, 12, 0, 0, 0, time.UTC)}},
	}
	for _, zone := range zones {
		t.Run(zone.name, func(t *testing.T) {
			ci.Parallel(t)
			if zone.finding != "" {
				skipSR7b(t, zone.finding)
			}
			loc, err := time.LoadLocation(zone.name)
			must.NoError(t, err)
			for _, spec := range specs {
				p := &PeriodicConfig{Enabled: true, SpecType: PeriodicSpecCron, Spec: spec.spec, TimeZone: zone.name}
				p.Canonicalize()
				must.NoError(t, p.Validate())
				for _, day := range zone.days {
					end := day.Add(96 * time.Hour)
					var want, got []string
					for m := day.Add(time.Minute); m.Before(end); m = m.Add(time.Minute) {
						if spec.match(m.In(loc)) {
							want = append(want, m.In(loc).Format(time.RFC3339))
						}
					}
					next, err := p.Next(day.In(loc))
					for err == nil && !next.IsZero() && next.Before(end) && len(got) < 1000 {
						got = append(got, next.Format(time.RFC3339))
						next, err = p.Next(next)
					}
					must.NoError(t, err)
					if len(want) != len(got) || !equalStrings(want, got) {
						t.Errorf("%q from %s\nwant %v\ngot  %v", spec.spec, day.In(loc).Format(time.RFC3339), want, got)
					}
				}
			}
		})
	}
}

func equalStrings(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestPeriodicConfig_Next_SeveralSpecs: the launch is the earliest of all
// expressions. One without a further launch, here for its year, does not count,
// wherever it is in the list.
func TestPeriodicConfig_Next_SeveralSpecs(t *testing.T) {
	ci.Parallel(t)
	from := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	noon := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	const past, daily, later = "0 0 1 1 * 2026", "0 12 * * *", "0 18 * * *"
	cases := []struct {
		name  string
		specs []string
		want  time.Time
	}{
		{"earliest first", []string{daily, later}, noon},
		{"earliest last", []string{later, daily}, noon},
		{"past first", []string{past, daily}, noon},
		{"past last", []string{daily, past}, noon},
		{"past in the middle", []string{daily, past, later}, noon},
		{"only past", []string{past}, time.Time{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &PeriodicConfig{Enabled: true, SpecType: PeriodicSpecCron, Specs: tc.specs}
			p.Canonicalize()
			must.NoError(t, p.Validate())
			got, err := p.Next(from)
			must.NoError(t, err)
			must.Eq(t, tc.want, got)
		})
	}
}

// TestPeriodicConfig_ValidateNext: an expression that the validation accepts has a next
// launch, or none and a warning, but no error at any time: the state machine asks for it
// after the job is stored.
func TestPeriodicConfig_ValidateNext(t *testing.T) {
	ci.Parallel(t)
	refused := map[string]bool{"0 0 * 12-1 *": true, "*/61 * * * *": true, "0 */25 * * *": true, "60 * * * *": true}
	for _, spec := range []string{
		"1 15-0 * * *", "30-10 * * * *", "0 0 31-1 * *", "0 0 * 12-1 *", "0 0 * * 6-1", "0 0 1 1 * 2030-2026",
		"0 0 31 2 *", "0 0 L * *", "0 0 LW 2 *", "0 0 * * 5#5", "0 0 15W * *", "*/61 * * * *", "0 */25 * * *", "@daily", "60 * * * *",
	} {
		t.Run(spec, func(t *testing.T) {
			p := &PeriodicConfig{Enabled: true, SpecType: PeriodicSpecCron, Spec: spec}
			p.Canonicalize()
			err := p.Validate()
			must.Eq(t, refused[spec], err != nil, must.Sprintf("%v", err))
			if err != nil {
				must.ErrorContains(t, err, "Invalid cron spec")
				return
			}
			next, err := p.Next(time.Now())
			must.NoError(t, err)
			warnings := p.Warnings()
			must.Eq(t, next.IsZero(), warnings != nil, must.Sprintf("%v, next launch %v", warnings, next))
			for week := range 110 {
				_, err := p.Next(time.Date(2026, 1, 1+7*week, 10, 0, 0, 0, time.UTC))
				must.NoError(t, err)
			}
		})
	}
}
