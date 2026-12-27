// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"math"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func TestMeasureClock(t *testing.T) {
	ci.Parallel(t)

	sent := time.Now()
	cases := []struct {
		name      string
		received  time.Time
		other     time.Time
		ahead     time.Duration
		roundTrip time.Duration
	}{
		{
			name:      "same time",
			received:  sent.Add(100 * time.Millisecond),
			other:     sent.Add(50 * time.Millisecond),
			roundTrip: 100 * time.Millisecond,
		},
		{
			name:      "ahead",
			received:  sent.Add(100 * time.Millisecond),
			other:     sent.Add(50*time.Millisecond - 3*time.Second),
			ahead:     3 * time.Second,
			roundTrip: 100 * time.Millisecond,
		},
		{
			name:      "behind",
			received:  sent.Add(100 * time.Millisecond),
			other:     sent.Add(50*time.Millisecond + 3*time.Second),
			ahead:     -3 * time.Second,
			roundTrip: 100 * time.Millisecond,
		},
		{
			// The clock was set back while the answer was on its way.
			name:      "received before it was sent",
			received:  sent.Round(0).Add(-time.Hour),
			other:     sent,
			ahead:     -30 * time.Minute,
			roundTrip: time.Hour,
		},
		{
			name:      "the other clock is at the end of time",
			received:  sent,
			other:     time.Unix(0, math.MaxInt64),
			ahead:     sent.Round(0).Sub(time.Unix(0, math.MaxInt64)),
			roundTrip: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ahead, roundTrip := MeasureClock(sent, tc.received, tc.other)
			must.Eq(t, tc.ahead, ahead)
			must.Eq(t, tc.roundTrip, roundTrip)
		})
	}
}

func TestDescribeClock(t *testing.T) {
	ci.Parallel(t)
	must.Eq(t, "1.235s ahead", DescribeClock(1234567890))
	must.Eq(t, "3s behind", DescribeClock(-3*time.Second))
	must.Eq(t, "none", DescribeClock(-1000))
	must.Eq(t, "2562047h47m16.854775807s behind", DescribeClock(math.MinInt64))
}

func TestNode_ClockEvent(t *testing.T) {
	ci.Parallel(t)

	begin := NewNodeEvent().SetSubsystem(NodeEventSubsystemClock).SetMessage(NodeClockEventDiffers)
	end := NewNodeEvent().SetSubsystem(NodeEventSubsystemClock).SetMessage(NodeClockEventAgrees)
	other := NewNodeEvent().SetSubsystem(NodeEventSubsystemDriver).SetMessage(NodeClockEventDiffers)

	node := &Node{}
	must.Nil(t, node.LastClockEvent())
	must.False(t, node.ClockDiffers())

	node.Events = []*NodeEvent{other}
	must.False(t, node.ClockDiffers(), must.Sprint("the event of another subsystem"))

	node.Events = []*NodeEvent{begin, other}
	must.Eq(t, begin, node.LastClockEvent())
	must.True(t, node.ClockDiffers())

	node.Events = []*NodeEvent{begin, end, other}
	must.Eq(t, end, node.LastClockEvent())
	must.False(t, node.ClockDiffers())
}
