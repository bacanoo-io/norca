// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-metrics"
	"github.com/nats-io/nats.go/jetstream"
)

// reportedDefaultEvalIntervals is how many evaluation intervals the values of
// a message that asks for no time to live stay current.
const reportedDefaultEvalIntervals = 3

// isReportedSubject reports whether a subject of the telemetry stream carries
// the values an operator reported, not the usage report of a node.
func (s *Server) isReportedSubject(subject string) bool {
	return strings.HasPrefix(subject, structs.BusReportedSubjectPrefix(s.config.Region))
}

// handleReported stores the values an operator reported for a task group, as
// the servers published them on the telemetry stream, in the metrics store
// and hands them to the autoscaler, which keeps them only on the leader. Every
// server takes every message. The values of a group no scaling policy scales,
// and a message that does not name a task group, are dropped and counted.
func (s *Server) handleReported(m jetstream.Msg) {
	var msg structs.ReportedMetrics
	if err := json.Unmarshal(m.Data(), &msg); err != nil {
		s.logger.Debug("system bus: invalid message of reported values", "subject", m.Subject(), "error", err)
		_ = m.Term() // it would not get better by being delivered again
		return
	}
	// The message is handled by the time it is acknowledged.
	defer func() { _ = m.Ack() }()

	if msg.Target.Object != "" || msg.Target.Job == "" || msg.Target.Group == "" {
		// The servers publish task groups only; a message of another shape is
		// old or forged.
		metrics.IncrCounter([]string{"server", "bus", "telemetry", "dropped_reported_objects"}, 1)
		return
	}
	key := metricsstore.GroupKey{Namespace: msg.Namespace, Job: msg.Target.Job, Group: msg.Target.Group}
	if key.Namespace == "" {
		key.Namespace = structs.DefaultNamespace
	}
	if !s.isScaledGroup(key) {
		metrics.IncrCounter([]string{"server", "bus", "telemetry", "unscaled_values"}, float32(len(msg.Values)))
		return
	}

	published := time.Now()
	var sequence uint64
	if meta, err := m.Metadata(); err == nil {
		published = meta.Timestamp
		sequence = meta.Sequence.Stream
	}
	if s.metricsStore != nil && !s.metricsStore.IngestReported(&msg, published, sequence) {
		return // delivered again: the autoscaler has it too
	}
	if s.autoscaler == nil || !reportedCurrent(&msg, time.Now(), s.autoscaler.Config()) {
		return
	}
	s.autoscaler.RecordReported(&msg)
}

// reportedCurrent reports whether the values of a message are still current
// at now: its time has not passed beyond its time to live. The metrics store
// keeps the values of any age; the autoscaler gets only the current ones.
func reportedCurrent(msg *structs.ReportedMetrics, now time.Time, cfg *autoscaler.Config) bool {
	if msg.At.IsZero() {
		return false
	}
	return now.Before(msg.At.Add(reportedTTL(msg, cfg)))
}

// reportedTTL is how long the values of a message stay current: the time to
// live the message asks for, else three evaluation intervals, at most
// autoscaler.reported_ttl_max.
func reportedTTL(msg *structs.ReportedMetrics, cfg *autoscaler.Config) time.Duration {
	if msg.TTL > 0 {
		return msg.TTL
	}
	interval, ttlMax := autoscaler.DefaultEvaluationInterval, autoscaler.DefaultReportedTTLMax
	if cfg != nil {
		if cfg.DefaultEvaluationInterval > 0 {
			interval = cfg.DefaultEvaluationInterval
		}
		if cfg.ReportedTTLMax > 0 {
			ttlMax = cfg.ReportedTTLMax
		}
	}
	return min(reportedDefaultEvalIntervals*interval, ttlMax)
}
