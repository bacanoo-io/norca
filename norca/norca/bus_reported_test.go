// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

func TestReportTakenTime(t *testing.T) {
	ci.Parallel(t)

	stored := time.Unix(1_700_000_000, 0).UTC()
	tests := []struct {
		name     string
		at       time.Time
		received time.Time
		want     time.Time
	}{
		{"the clock of the server is behind: the time of the stream", stored.Add(-30 * time.Second), stored, stored},
		{"the same", stored, stored, stored},
		{"no time of the server stays none", time.Time{}, stored, time.Time{}},
		{"read long after (a restart): the time it was taken", stored.Add(-time.Second), stored.Add(time.Hour), stored},
		{"the clock of the server is ahead: not after it arrived", stored.Add(30 * time.Second), stored.Add(time.Second), stored.Add(time.Second)},
		{"the clock of the stream is ahead: not after it arrived", stored.Add(-40 * time.Second), stored.Add(-40 * time.Second), stored.Add(-40 * time.Second)},
		{"both clocks are ahead of this server", stored.Add(10 * time.Second), stored.Add(-20 * time.Second), stored.Add(-20 * time.Second)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.want, reportTakenTime(tt.at, stored, tt.received))
		})
	}
}

// A time without a heartbeat does not end the reading of the telemetry stream
// (the consumer asks again by itself); the consumer or the stream being gone
// does, also when it only shows as a missing heartbeat.
func TestTelemetryReadEnded(t *testing.T) {
	ci.Parallel(t)

	timeout := context.DeadlineExceeded
	tests := []struct {
		name   string
		err    error
		lookup error
		want   bool
	}{
		{"the consumer was deleted", jetstream.ErrConsumerDeleted, nil, true},
		{"the connection is closed", jetstream.ErrConnectionClosed, nil, true},
		{"no heartbeat, the consumer is there", jetstream.ErrNoHeartbeat, nil, false},
		{"no heartbeat, the bus does not answer", jetstream.ErrNoHeartbeat, timeout, false},
		{"no heartbeat, the consumer is gone", jetstream.ErrNoHeartbeat, jetstream.ErrConsumerNotFound, true},
		{"no heartbeat, the stream is gone", jetstream.ErrNoHeartbeat, jetstream.ErrStreamNotFound, true},
		{"the leader of the consumer changed", jetstream.ErrConsumerLeadershipChanged, nil, false},
		{"nobody answers, the stream is gone", nats.ErrNoResponders, jetstream.ErrStreamNotFound, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.want, telemetryReadEnded(tt.err, func() error { return tt.lookup }))
		})
	}
}
