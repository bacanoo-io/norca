// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-metrics"
	"github.com/nats-io/nats.go/jetstream"
)

// isReportedSubject reports whether a subject of the telemetry stream carries
// the values an operator reported, not the usage report of a node.
func (s *Server) isReportedSubject(subject string) bool {
	return strings.HasPrefix(subject, structs.BusReportedSubjectPrefix(s.config.Region))
}

// handleReported stores the values an operator reported for a task group or a
// custom object, as the servers published them on the telemetry stream, in the
// metrics store and hands them to the autoscaler, which keeps them only on the
// leader. Every server takes every message. The values of a target no scaling
// policy scales, and a message that names no target, are dropped and counted.
func (s *Server) handleReported(m jetstream.Msg) {
	var msg structs.ReportedMetrics
	if err := json.Unmarshal(m.Data(), &msg); err != nil {
		s.logger.Debug("system bus: invalid message of reported values", "subject", m.Subject(), "error", err)
		_ = m.Term() // it would not get better by being delivered again
		return
	}
	// The message is handled by the time it is acknowledged.
	defer func() { _ = m.Ack() }()

	if !s.isScaledReportTarget(&msg) {
		return
	}

	published := time.Now()
	var sequence uint64
	if meta, err := m.Metadata(); err == nil {
		published = meta.Timestamp
		sequence = meta.Sequence.Stream
		msg.At = reportTakenTime(msg.At, published)
	}
	if s.metricsStore != nil && !s.metricsStore.IngestReported(&msg, published, sequence) {
		return // delivered again (a sequence at or before the position): the autoscaler has it too
	}
	// The metrics store keeps the values of any age; the autoscaler keeps the
	// current ones, for the time to live their message asks for.
	if s.autoscaler != nil {
		s.autoscaler.RecordReported(&msg)
	}
}

// reportTakenTime returns when a report counts as taken: the later of the time
// its server noted (at) and the time the stream stored its message (stored).
// A server publishes a report at once and keeps none for later
// (publishReported, connectReportBus), so the two are the same moment on two clocks, that of the server that took
// the report and that of the server that leads the stream. A report can not be
// older than either says, and the leader counts a time ahead of its own clock
// as now: one clock that runs behind does not make the reports look expired.
// A message without a time of its server keeps none.
func reportTakenTime(at, stored time.Time) time.Time {
	if at.IsZero() || !stored.After(at) {
		return at
	}
	return stored.UTC()
}

// isScaledReportTarget reports whether a scaling policy scales the target of a
// message of reported values. The values of a target no policy scales are
// dropped and counted (norca.server.bus.telemetry.unscaled_values); a message
// that names neither a task group nor a custom object, or both, is old or
// forged and counted as dropped_reported_objects.
func (s *Server) isScaledReportTarget(msg *structs.ReportedMetrics) bool {
	t := msg.Target
	switch {
	case t.Object != "":
		kindRef, name, err := structs.ParseObjectTarget(t.Object)
		if err != nil || t.Job != "" || t.Group != "" {
			metrics.IncrCounter([]string{"server", "bus", "telemetry", "dropped_reported_objects"}, 1)
			return false
		}
		if !s.isScaledObject(metricsstore.ObjectKey{Namespace: msg.Namespace, Kind: kindRef, Name: name}) {
			metrics.IncrCounter([]string{"server", "bus", "telemetry", "unscaled_values"}, float32(len(msg.Values)))
			return false
		}
		return true
	case t.Job == "" || t.Group == "":
		metrics.IncrCounter([]string{"server", "bus", "telemetry", "dropped_reported_objects"}, 1)
		return false
	}
	key := metricsstore.GroupKey{Namespace: msg.Namespace, Job: t.Job, Group: t.Group}
	if key.Namespace == "" {
		key.Namespace = structs.DefaultNamespace
	}
	if !s.isScaledGroup(key) {
		metrics.IncrCounter([]string{"server", "bus", "telemetry", "unscaled_values"}, float32(len(msg.Values)))
		return false
	}
	return true
}
