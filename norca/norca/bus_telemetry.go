// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// telemetryStreamMaxAge is how long the stream keeps the usage reports:
	// a server that was down catches up on this much.
	telemetryStreamMaxAge = time.Hour

	// telemetryStreamWait is how often a server looks for the stream the
	// leader creates.
	telemetryStreamWait = 5 * time.Second

	// telemetryConsumerInactive removes the consumer of a server that is
	// gone.
	telemetryConsumerInactive = 2 * telemetryStreamMaxAge

	// telemetryAckWait is the wait for the acknowledgement of a report
	// before it is delivered again.
	telemetryAckWait = 30 * time.Second

	// telemetryMaxPerNode is how many reports of one node the stream keeps:
	// an hour of reports at the shortest interval, with room for reports
	// split into several messages. A node that publishes faster pushes out
	// its own reports, not those of the other nodes.
	telemetryMaxPerNode = 1024

	// telemetryForeignLogInterval is how often a server logs that reports
	// named groups their node does not run.
	telemetryForeignLogInterval = time.Minute

	// telemetryFreshness is how old a report may be beyond its window to
	// still reach the autoscaler, which takes it as current usage. Older
	// reports, read back after a restart, are skipped.
	telemetryFreshness = time.Minute
)

// keepTelemetryStream creates the stream of the task group usage reports of
// the clients and keeps its settings, e.g. the replicas.
func (s *Server) keepTelemetryStream(ctx context.Context, js jetstream.JetStream) error {
	check := time.NewTicker(busStreamCheckInterval)
	defer check.Stop()
	for {
		if err := s.ensureTelemetryStream(ctx, js); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-check.C:
		}
	}
}

// ensureTelemetryStream creates or updates the telemetry stream: file
// storage, so that the reports survive a restart of every server until they
// are read into the metrics stores, at most a sixteenth of max_storage, the
// oldest reports dropped first.
func (s *Server) ensureTelemetryStream(ctx context.Context, js jetstream.JetStream) error {
	return bus.EnsureStream(ctx, js, bus.TelemetryStreamName(s.config.Region),
		"Norca task group usage of region "+s.config.Region,
		bus.TelemetrySubjects(s.config.Region),
		bus.StreamSettings{
			Replicas:    s.busReplicas(),
			MaxAge:      telemetryStreamMaxAge,
			MaxBytes:    s.config.Bus.TelemetryMaxBytes(),
			MaxMsgSize:  structs.BusTelemetryMaxMsgSize,
			Storage:     jetstream.FileStorage,
			Compression: jetstream.S2Compression,

			MaxMsgsPerSubject: telemetryMaxPerNode,

			// The nodes publish their reports without waiting for an
			// acknowledgement (client/taskgroup_usage.go), and must not get
			// one: JetStream would send it to the reply subject the node
			// names, the JetStream API or a bucket of this account.
			NoAck: true,
		})
}

// consumeTelemetry reads the usage reports of the clients with the durable
// consumer norca-usage-<server id> of this server: every server gets every
// report, also those sent while it restarted (up to the age of the stream).
// A report is acknowledged once it is handled; a report whose acknowledgement
// was lost comes again, and the metrics store takes it once: it orders the
// messages by their stream sequence, within the stream it is told here (a
// stream that was created again starts its sequences over, and one that lost
// its last messages gives their sequences out again).
func (s *Server) consumeTelemetry(ctx context.Context, js jetstream.JetStream) error {
	name := bus.TelemetryStreamName(s.config.Region)
	var stream jetstream.Stream
	for {
		var err error
		stream, err = js.Stream(ctx, name)
		if err == nil {
			break
		}
		if !errors.Is(err, jetstream.ErrStreamNotFound) {
			return err
		}
		// The leader creates the stream.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(telemetryStreamWait):
		}
	}

	if s.metricsStore != nil {
		// The information is that of the lookup above: the stream has no
		// message after its last sequence that this server could have taken.
		info := stream.CachedInfo()
		s.metricsStore.StreamOpened(info.Created, info.State.LastSeq)
	}

	consumer, err := js.CreateOrUpdateConsumer(ctx, name, jetstream.ConsumerConfig{
		Durable:           "norca-usage-" + structs.BusSubjectToken(s.config.NodeID),
		AckPolicy:         jetstream.AckExplicitPolicy,
		AckWait:           telemetryAckWait,
		DeliverPolicy:     jetstream.DeliverAllPolicy,
		InactiveThreshold: telemetryConsumerInactive,
	})
	if err != nil {
		return err
	}
	// The consumer tells its errors here; one is enough to look at while
	// another waits (an error that ends the consumer also closes it).
	notes := make(chan error, 1)
	cc, err := consumer.Consume(func(m jetstream.Msg) {
		s.handleTelemetry(m)
	}, jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
		select {
		case notes <- err:
		default:
		}
	}))
	if err != nil {
		return err
	}
	defer cc.Stop()
	// While this server reads the stream, the reports it takes are kept by
	// it (Metrics.Report refuses them otherwise). It reads until the stream
	// or the consumer is gone, not until the consumer is silent for a while:
	// a report is not refused for a stream that is there.
	s.reportBus.streamRead.Store(true)
	defer s.reportBus.streamRead.Store(false)

	lookup := func() error {
		lookupCtx, cancel := context.WithTimeout(ctx, telemetryStreamWait)
		defer cancel()
		_, err := consumer.Info(lookupCtx)
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-notes:
			if telemetryReadEnded(err, lookup) {
				return err
			}
		case <-cc.Closed():
			return errors.New("the telemetry consumer stopped")
		}
	}
}

// telemetryReadEnded tells whether an error of the telemetry consumer means
// that this server no longer reads the stream and has to start over. The
// consumer or its connection being gone does. Any other error may pass: the
// consumer asks for its messages again by itself after a time without a
// heartbeat (the server that leads the consumer changed, as in a rolling
// restart), so it ends the reading only when lookup, which asks the bus for
// the consumer, answers that the consumer or its stream does not exist. A
// lookup that fails for another reason (no answer in time) proves nothing.
func telemetryReadEnded(err error, lookup func() error) bool {
	if errors.Is(err, jetstream.ErrConsumerDeleted) || errors.Is(err, jetstream.ErrConnectionClosed) {
		return true
	}
	found := lookup()
	return errors.Is(found, jetstream.ErrConsumerNotFound) || errors.Is(found, jetstream.ErrStreamNotFound)
}

// autoscalerUsageHistory reads the usage of a task group for the built-in
// autoscaler from the metrics store: no intervals when the store is disabled. A
// store that could not be opened is an error, so that a check with a long
// window does not decide on the last minutes.
func (s *Server) autoscalerUsageHistory(namespace, job, group, metric string, from, to time.Time) (float64, float64, int, error) {
	if s.metricsStore == nil {
		return 0, 0, 0, s.metricsStoreErr
	}
	if hasRuns(s.fsm.State(), namespace, job) {
		return 0, 0, 0, nil
	}
	key := metricsstore.GroupKey{Namespace: namespace, Job: job, Group: group}
	sum, err := s.metricsStore.SummarizeByAllocs(key, metric, from, to)
	if err != nil {
		return 0, 0, 0, err
	}
	return sum.Avg, sum.Max, sum.Samples, nil
}

// autoscalerGaugeHistory serves the source "norca" of the autoscaler: a
// cluster gauge over a range, the mean of the interval averages and the
// largest maximum.
func (s *Server) autoscalerGaugeHistory(metric string, labels map[string]string, from, to time.Time) (float64, float64, int, error) {
	if s.metricsStore == nil {
		return 0, 0, 0, s.metricsStoreErr
	}
	sum, err := s.metricsStore.SummarizeGauge(metric, labels, from, to)
	if err != nil {
		return 0, 0, 0, err
	}
	return sum.Avg, sum.Max, sum.Samples, nil
}

// autoscalerGaugePoints returns the interval averages of a gauge over a range, by the
// start of the interval in Unix seconds.
func (s *Server) autoscalerGaugePoints(metric string, labels map[string]string, from, to time.Time) (map[int64]float64, error) {
	if s.metricsStore == nil {
		return nil, s.metricsStoreErr
	}
	return s.metricsStore.GaugeIntervals(metric, labels, from, to)
}

// seedAutoscalerUsage fills the usage window of the built-in autoscaler of a
// new leader from its metrics store, so that the built-in metrics need not
// wait one window after a leader change.
func (s *Server) seedAutoscalerUsage() {
	if s.autoscaler == nil || s.metricsStore == nil {
		return
	}
	// The interval in which the window starts belongs to it: a leader is
	// elected at any time, not at the start of an interval.
	interval := s.metricsStore.Status().SampleInterval
	from := time.Now().Add(-s.autoscaler.MetricsWindow() - interval)
	windows, err := s.metricsStore.UsageSince(from)
	if err != nil {
		s.logger.Warn("metrics store: reading the usage for the autoscaler failed", "error", err)
		return
	}
	store := s.fsm.State()
	windows = slices.DeleteFunc(windows, func(w metricsstore.UsageWindow) bool {
		return hasRuns(store, w.Usage.Namespace, w.Usage.JobID)
	})
	// The values reported for objects are gauge series of their own.
	objects, err := s.metricsStore.ObjectReportedSince(from)
	if err != nil {
		s.logger.Warn("metrics store: reading the values reported for objects for the autoscaler failed", "error", err)
	}
	seeds := usageSeeds(windows, objects, interval)
	if n := s.autoscaler.SeedUsage(seeds, s.metricsStore.UnbrokenSince(time.Now())); n > 0 {
		s.logger.Info("autoscaler: usage window filled from the metrics store", "intervals", n)
	}
}

// usageSeeds turns the windows of the metrics store, each interval long, into
// the seeds of the autoscaler's usage window.
func usageSeeds(windows []metricsstore.UsageWindow, objects []metricsstore.ObjectWindow, interval time.Duration) []autoscaler.UsageSeed {
	seeds := make([]autoscaler.UsageSeed, 0, len(windows)+len(objects))
	for _, w := range windows {
		seeds = append(seeds, autoscaler.UsageSeed{At: w.Start, End: w.Start.Add(interval), Usage: w.Usage,
			Reported: w.Reported, ReportedLast: w.ReportedLast})
	}
	for _, w := range objects {
		seeds = append(seeds, autoscaler.UsageSeed{At: w.Start, End: w.Start.Add(interval), Objects: w.Values,
			ObjectsLast: w.Last})
	}
	return seeds
}

// allocCounts returns the allocations of every task group by status, from
// the job summaries, and the task restarts since the previous call. Those of
// the runs of a job are added up.
func (s *Server) allocCounts() (map[metricsstore.GroupKey]metricsstore.AllocCounts, error) {
	snap, err := s.fsm.State().Snapshot()
	if err != nil {
		return nil, err
	}
	iter, err := snap.JobSummaries(nil)
	if err != nil {
		return nil, err
	}
	out := map[metricsstore.GroupKey]metricsstore.AllocCounts{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		summary := raw.(*structs.JobSummary)
		job := usageJobID(&snap.StateStore, summary.Namespace, summary.JobID)
		for group, tg := range summary.Summary {
			key := metricsstore.GroupKey{Namespace: summary.Namespace, Job: job, Group: group}
			out[key] = addAllocCounts(out[key], metricsstore.AllocCounts{
				Running:  tg.Running,
				Queued:   tg.Queued,
				Starting: tg.Starting,
				Failed:   tg.Failed,
				Lost:     tg.Lost,
			})
		}
	}
	restarts, err := s.metricsRestartsLast.increase(snap)
	if err != nil {
		return nil, err
	}
	for key, n := range restarts {
		out[key] = addAllocCounts(out[key], metricsstore.AllocCounts{Restarts: n})
	}
	return out, nil
}

// recordNodeHost stores the usage of the node of a report, with the
// datacenter, node pool and node class of the node in the state: a report
// can not claim another pool. A node the state does not know is left out.
func (s *Server) recordNodeHost(report *structs.TaskGroupUsageReport, at time.Time) {
	node, err := s.fsm.State().NodeByID(nil, report.NodeID)
	if err != nil || node == nil {
		return
	}
	s.metricsStore.RecordNodeHost(map[string]string{
		"node":  node.ID,
		"dc":    node.Datacenter,
		"pool":  node.NodePool,
		"class": node.NodeClass,
	}, report.Host, at)
}

// keepOwnTaskGroups leaves in a report, published at the time published, only
// the task groups that its node can have run in the window of the report, as
// the state of this server has them, each once, with no more allocations and
// samples than these allocations can have (limitGroupUsage), and with no more
// CPU and memory than the node has (limitGroupValues). The node ID of a
// report is checked against its subject; without this a node could still
// report the usage of any job, move its autoscaler and fill the metrics store
// with series of groups that do not exist. What is left out is counted
// (norca.server.bus.telemetry.foreign_groups) and logged once a minute.
func (s *Server) keepOwnTaskGroups(report *structs.TaskGroupUsageReport, published time.Time) {
	window := s.usageWindow(report)
	samples := usageSamples(window)
	if report.Host != nil {
		report.Host.Samples = min(report.Host.Samples, samples)
	}
	if len(report.Groups) == 0 {
		return
	}
	store := s.fsm.State()
	node, err := store.NodeByID(nil, report.NodeID)
	if err != nil || node == nil || node.NodeResources == nil {
		report.Groups = nil
		return
	}
	allocs, err := store.AllocsByNode(nil, report.NodeID)
	if err != nil {
		report.Groups = nil
		return
	}
	type groupKey struct{ namespace, job, group string }
	own := make(map[groupKey]*groupOnNode, len(allocs))
	since := published.Add(-window)
	for _, alloc := range allocs {
		if ranSince(alloc, since) {
			key := groupKey{alloc.Namespace, alloc.JobID, alloc.TaskGroup}
			if own[key] == nil {
				own[key] = &groupOnNode{}
			}
			own[key].add(alloc)
		}
	}
	kept := report.Groups[:0]
	for _, g := range report.Groups {
		if g == nil {
			continue
		}
		key := groupKey{g.Namespace, g.JobID, g.TaskGroup}
		n, ok := own[key]
		if !ok {
			continue
		}
		delete(own, key) // a client names a group once
		limitGroupUsage(g, n.allocs, samples)
		limitGroupValues(g, n, node.NodeResources)
		kept = append(kept, g)
	}
	foreign := len(report.Groups) - len(kept)
	report.Groups = kept
	if foreign == 0 {
		return
	}
	metrics.IncrCounter([]string{"server", "bus", "telemetry", "foreign_groups"}, float32(foreign))
	total := s.busTelemetryForeign.Add(uint64(foreign))
	now := time.Now().UnixNano()
	if last := s.busTelemetryForeignLogged.Load(); now-last > int64(telemetryForeignLogInterval) &&
		s.busTelemetryForeignLogged.CompareAndSwap(last, now) {
		s.logger.Warn("system bus: a usage report named task groups its node did not run; they are left out",
			"node_id", report.NodeID, "groups", foreign, "total", total)
	}
}

// publishedTime returns when a message of the bus was published, by the clock
// of the server that leads its stream (stored), but not after this server got
// it (received): when that clock is ahead, the times of this server count.
func publishedTime(stored, received time.Time) time.Time {
	if stored.After(received) {
		return received
	}
	return stored
}

// handleTelemetry stores a usage report of the bus in the metrics store and
// hands it to the autoscaler, which keeps it only on the leader. The node of
// the report must be the node of the subject, the only subject the node may
// publish on. A message on the subject of the servers for reported values
// (structs.BusReportedSubject) is handled by handleReported instead.
func (s *Server) handleTelemetry(m jetstream.Msg) {
	if s.isReportedSubject(m.Subject()) {
		s.handleReported(m)
		return
	}
	var report structs.TaskGroupUsageReport
	if err := json.Unmarshal(m.Data(), &report); err != nil {
		s.logger.Debug("system bus: invalid task group usage report", "subject", m.Subject(), "error", err)
		_ = m.Term() // it would not get better by being delivered again
		return
	}
	nodeID := m.Subject()[strings.LastIndex(m.Subject(), ".")+1:]
	if report.NodeID == "" || structs.BusSubjectToken(report.NodeID) != nodeID {
		s.logger.Debug("system bus: ignoring a task group usage report of another node", "subject", m.Subject())
		_ = m.Term()
		return
	}
	// The report is handled by the time it is acknowledged.
	defer func() { _ = m.Ack() }()
	published := time.Now()
	var sequence uint64
	if meta, err := m.Metadata(); err == nil {
		published = publishedTime(meta.Timestamp, published)
		sequence = meta.Sequence.Stream
	}
	s.keepOwnTaskGroups(&report, published)
	s.keepScaledAppMetrics(&report)

	if s.metricsStore != nil {
		if !s.metricsStore.IngestStream(usageOfRuns(s.fsm.State(), &report), published, sequence) {
			return // delivered again: the autoscaler has it too
		}
		if report.Host != nil {
			s.recordNodeHost(&report, published)
		}
	}
	// The volume usage is in memory: taken again when delivered again.
	s.recordVolumeUsage(&report, published)
	if s.autoscaler == nil || time.Since(published) > report.Window+telemetryFreshness {
		return
	}
	s.autoscaler.RecordUsage(&report)
}
