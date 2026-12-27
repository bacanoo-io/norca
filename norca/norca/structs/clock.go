// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import "time"

const (
	// NodeClockEventDiffers is the message of the node event written when the clock of the node
	// begins to differ from that of the leader.
	NodeClockEventDiffers = "Clock differs from that of the leader"

	// NodeClockEventAgrees is the message of the node event written when that is over.
	NodeClockEventAgrees = "Clock agrees with that of the leader again"
)

// ServerClock is the time of the leader when it answered a heartbeat. The client compares its
// clock with it, and reports the result with its next heartbeat.
type ServerClock struct {
	// Server is the ID of the leader.
	Server string

	// Time is in nanoseconds since the Unix epoch.
	Time int64

	// Differs says that the clock of the node counts as different, for the log of the client.
	Differs bool
}

// ClockSample is what a client found when it compared its clock with that of the leader.
type ClockSample struct {
	// Server is the ID of the server that it is about: another leader has another clock.
	Server string

	// Ahead is by how much the clock of the client is ahead, negative when it is behind.
	Ahead time.Duration

	// RoundTrip is the time from the request to the answer. Ahead is wrong by half of it at most.
	RoundTrip time.Duration
}

// MeasureClock compares the local clock with that of another machine, which said that it was
// other at some time between sent and received. The local clock is ahead by the first result,
// which is wrong by half of the second at most.
func MeasureClock(sent, received, other time.Time) (ahead, roundTrip time.Duration) {
	wall := received.Round(0).Sub(sent.Round(0))
	ahead = sent.Round(0).Add(wall / 2).Sub(other)

	// The monotonic clock can stand still while the machine is suspended, and the other one can
	// be set meanwhile. Neither makes a precise result of a time that nobody knows.
	return ahead, max(received.Sub(sent), wall, -wall)
}

// DescribeClock names the difference of a clock for logs and events.
func DescribeClock(ahead time.Duration) string {
	switch ahead = ahead.Round(time.Millisecond); {
	case ahead < 0:
		return ahead.Abs().String() + " behind"
	case ahead > 0:
		return ahead.String() + " ahead"
	}
	return "none"
}

// LastClockEvent returns the last event about the clock of the node, nil when there is none.
func (n *Node) LastClockEvent() *NodeEvent {
	for i := len(n.Events) - 1; i >= 0; i-- {
		if n.Events[i].Subsystem == NodeEventSubsystemClock {
			return n.Events[i]
		}
	}
	return nil
}

// ClockDiffers tells whether the events of the node say that its clock differs.
func (n *Node) ClockDiffers() bool {
	event := n.LastClockEvent()
	return event != nil && event.Message == NodeClockEventDiffers
}
