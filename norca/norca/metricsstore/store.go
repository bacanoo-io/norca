// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/internal/tstorage"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

const (
	// seriesFile keeps the task groups with series, which tstorage can't
	// list.
	seriesFile = "series.json"

	// maintenanceInterval is how often the disk cap is enforced and the
	// series are saved.
	maintenanceInterval = time.Minute
)

// GroupKey identifies a task group.
type GroupKey struct {
	Namespace string
	Job       string
	Group     string
}

// String names the task group in the log.
func (k GroupKey) String() string {
	return fmt.Sprintf("task group %q of job %q in namespace %q", k.Group, k.Job, k.Namespace)
}

func (k GroupKey) labels() []tstorage.Label {
	return []tstorage.Label{{Name: "ns", Value: k.Namespace}, {Name: "job", Value: k.Job}, {Name: "group", Value: k.Group}}
}

// database is one of the two tstorage databases of the store, with its own
// retention, disk cap, WAL and partitions.
type database struct {
	db tstorage.Storage

	// retention and maxDiskSize are the effective limits, which a reload
	// changes (nanoseconds, bytes).
	retention   atomic.Int64
	maxDiskSize atomic.Int64

	// retentionName and diskName are the settings of the limits, for the
	// messages.
	retentionName string
	diskName      string
}

// openDatabase opens a database in dir (in memory when empty); name tells the
// databases apart in the log and in the metrics.
func openDatabase(cfg *Config, name, dir string, logger hclog.Logger, retention time.Duration, maxDiskSize int64, retentionName, diskName string) (*database, error) {
	opts := []tstorage.Option{
		tstorage.WithTimestampPrecision(tstorage.Seconds),
		tstorage.WithPartitionDuration(cfg.PartitionDuration),
		tstorage.WithRetention(retention),
		tstorage.WithWALBufferedSize(cfg.WALBufferedSize),
		tstorage.WithLogger(logger.With("database", name)),
		tstorage.WithErrorCount(func(kind tstorage.ErrorKind) { countStorageError(name, kind) }),
	}
	if dir != "" {
		opts = append(opts, tstorage.WithDataPath(dir))
	}
	db, err := tstorage.NewStorage(opts...)
	if err != nil {
		return nil, err
	}
	d := &database{db: db, retentionName: retentionName, diskName: diskName}
	d.retention.Store(int64(retention))
	d.maxDiskSize.Store(maxDiskSize)
	return d, nil
}

// countStorageError counts an error that a database goes on after.
func countStorageError(database string, kind tstorage.ErrorKind) {
	labels := []metrics.Label{{Name: "database", Value: database}}
	switch kind {
	case tstorage.ErrorWAL:
		metrics.IncrCounterWithLabels([]string{"server", "metrics_store", "wal_errors"}, 1, labels)
	case tstorage.ErrorFlush:
		metrics.IncrCounterWithLabels([]string{"server", "metrics_store", "flush_errors"}, 1, labels)
	case tstorage.ErrorDamage:
		metrics.IncrCounterWithLabels([]string{"server", "metrics_store", "damaged_files"}, 1, labels)
	case tstorage.ErrorRemove:
		metrics.IncrCounterWithLabels([]string{"server", "metrics_store", "remove_errors"}, 1, labels)
	}
}

// insert writes rows sorted by time.
func (d *database) insert(rows []tstorage.Row) error {
	if len(rows) == 0 {
		return nil
	}
	return d.db.InsertRows(rows)
}

// status returns the state of the database; series is the number of its
// series.
func (d *database) status(series int) DatabaseStatus {
	st := d.db.Stats()
	out := DatabaseStatus{
		Partitions:     st.Partitions,
		DiskPartitions: st.DiskPartitions,
		DiskBytes:      st.DiskBytes,
		MaxDiskSize:    d.maxDiskSize.Load(),
		Series:         series,
		Retention:      time.Duration(d.retention.Load()),
	}
	if st.MinTimestamp > 0 {
		out.Oldest = time.Unix(st.MinTimestamp, 0).UTC()
	}
	if st.MaxTimestamp > 0 {
		out.Newest = time.Unix(st.MaxTimestamp, 0).UTC()
	}
	return out
}

// Store is the metrics store of a server. It keeps its points in two
// databases: the host metrics (see HostMetric) in the hosts store, with their
// own retention and disk cap, and every other metric in the main store. The
// index of the series, their limits (see shares.go) and the series file (in
// the directory of the main store) cover both.
type Store struct {
	logger hclog.Logger
	// cfg is the configuration the store was opened with; a reload changes
	// cfg.MaxSeries (under mu), and the retention and the disk cap of the
	// databases.
	cfg *Config

	main  *database
	hosts *database

	mu sync.Mutex
	// pending are the windows not written yet, by their start (Unix
	// seconds).
	pending map[int64]map[GroupKey]*window
	// series are the task groups with series, with their application value
	// names.
	series      map[GroupKey]*groupSeries
	seriesDirty bool
	// appNames is the number of the application value names of all groups,
	// two series each.
	appNames int
	// reportedNames is the same for the names of the reported values.
	reportedNames int
	// keepSamples is how long the samples of the written windows are kept
	// (KeepSamples), in seconds.
	keepSamples int64
	// written is the end of the windows written so far: a later report of
	// such a window is dropped rather than written twice.
	written int64
	// newest is the time of the newest report.
	newest int64
	// unbrokenSince is the time of the first usage report after the last gap
	// in the reports, lastReport that of the newest one and reportGap the
	// longest time without a report that is no gap (UnbrokenSince).
	unbrokenSince, lastReport, reportGap int64
	// streamID and streamSeq are the position in the stream of the reports,
	// saved with the series: the stream by the time it was created (Unix
	// nanoseconds, 0 when not told, see StreamOpened) and the sequence of the
	// newest message taken from it, at most that of the last message the
	// stream had when it was opened. A message of that stream at or before
	// the sequence is a redelivery.
	streamID  int64
	streamSeq uint64

	// gauges are the gauge series by gaugeKey, gaugePending their values
	// not written yet by window start.
	gauges       map[string]GaugeSeries
	gaugePending map[int64]map[string]gaugeValue
	// singleGauges is the number of gauge series stored as one series (see
	// SingleValueGauge); the others are two.
	singleGauges int
	// jobGauges are the keys of the gauge series that count as series of the
	// jobs (see ofJobsLocked).
	jobGauges map[string]struct{}

	// refusedJobs and refusedCluster are for the warnings about the series
	// that did not fit (warnRefused).
	refusedJobs, refusedCluster refusedSeries

	// objectNames holds the keys of the series of reported values of each
	// object (in gauges): their number is the object's names under the cap,
	// and a name to evict is looked for among them only.
	objectNames map[ObjectKey]map[string]struct{}

	// reportedLast is, by task group or object and name, when the newest
	// report of a reported value was taken and the time to live it asked
	// for. It is kept in memory only, and only for names in the index
	// (forget prunes it). A restarted server does not take the reports it
	// handled before again (the consumer is durable, and the store refuses
	// a message at or before its saved stream position), so it has no entry
	// for a name until the name is reported again, and a seed of such a
	// name falls back to the end of its window and no time to live.
	reportedLast map[reportedLastKey]ReportedLast

	// groupLast and gaugeLast are the start of the newest window with a
	// point of each task group and gauge series (Unix seconds): a series
	// without a point within the retention is forgotten (see forget).
	groupLast map[GroupKey]int64
	gaugeLast map[string]int64

	// live is the latest usage report of each node.
	live map[string]*nodeLive

	// scaled are the task groups a scaling policy scales, replaced as a
	// whole (SetScaledGroups).
	scaled atomic.Pointer[map[GroupKey]struct{}]

	forgottenSeries  atomic.Uint64
	droppedReports   atomic.Uint64
	droppedGroups    atomic.Uint64
	duplicateReports atomic.Uint64
	// droppedNames counts the application values beyond the names of a
	// group's cap, droppedScaledSeries the series of the scaled groups and
	// of the scaling gauges refused at max_series.
	droppedNames        atomic.Uint64
	droppedScaledSeries atomic.Uint64
	// droppedClusterSeries counts the series of the nodes and the cluster
	// refused at their own limit.
	droppedClusterSeries atomic.Uint64

	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

// maxReportWindow bounds the window of a usage report for the gaps between the
// reports.
const maxReportWindow = 5 * time.Minute

// Open opens the store of cfg, which must be enabled, and starts writing.
func Open(cfg *Config, logger hclog.Logger) (*Store, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, errors.New("the metrics store is disabled")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg = cfg.Copy()
	if cfg.HostDir == "" && cfg.Dir != "" {
		cfg.HostDir = cfg.Dir + "-hosts"
	}
	logger = logger.Named("metrics_store")
	main, err := openDatabase(cfg, "main", cfg.Dir, logger, cfg.Retention, cfg.MaxDiskSize, "retention", "max_disk_size")
	if err != nil {
		return nil, fmt.Errorf("opening the metrics store: %w", err)
	}
	hosts, err := openDatabase(cfg, "hosts", cfg.HostDir, logger, cfg.HostRetention, cfg.HostMaxDiskSize, "host_retention", "host_max_disk_size")
	if err != nil {
		_ = main.db.Close()
		return nil, fmt.Errorf("opening the hosts store of the metrics store: %w", err)
	}
	s := &Store{
		logger:       logger,
		cfg:          cfg,
		main:         main,
		hosts:        hosts,
		pending:      map[int64]map[GroupKey]*window{},
		series:       map[GroupKey]*groupSeries{},
		gauges:       map[string]GaugeSeries{},
		jobGauges:    map[string]struct{}{},
		gaugePending: map[int64]map[string]gaugeValue{},
		groupLast:    map[GroupKey]int64{},
		gaugeLast:    map[string]int64{},
		live:         map[string]*nodeLive{},
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
		keepSamples:  int64(defaultKeepSamples / time.Second),
	}
	if err := s.loadSeries(); err != nil {
		s.logger.Warn("the list of the task groups with series is lost; they appear again with their next report", "error", err)
	}
	s.setBack(time.Now())
	go s.run()
	return s, nil
}

// Ingest adds a usage report received at (the time it was published) to
// the window of its sample interval. Reports more than a partition older
// than the newest one are dropped: tstorage takes points only into its two
// newest partitions.
func (s *Store) Ingest(report *structs.TaskGroupUsageReport, at time.Time) {
	if report == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ingestLocked(report, at)
}

// IngestStream is Ingest for a report read from a stream in order, with its
// stream sequence, and tells whether the report was new. The stream delivers
// a report again when its acknowledgement was lost, also after a restart, and
// a report must count once: the windows average the reports and the live
// usage adds them up. The sequence orders the reports of one stream; a stream
// that was created again starts its sequences over and is told apart by
// StreamOpened.
func (s *Store) IngestStream(report *structs.TaskGroupUsageReport, at time.Time, seq uint64) bool {
	if report == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.takeStreamPositionLocked(seq) {
		return false
	}
	s.seriesDirty = true
	s.ingestLocked(report, at)
	return true
}

// StreamOpened tells the store which stream the messages of IngestStream and
// IngestReported are read from: the time the stream was created, and the
// sequence of its last message (lastSeq) as the reader found it; the reader
// calls it before it reads. A stream that was created again starts its
// sequences over: when created is not the time of the stream the position is
// in, the position starts over too, so the messages of the new stream are not
// taken for redeliveries. A position without a stream (a series file written
// before the stream was noted, or messages taken before the first call) is
// kept and counts as one in the stream told. The position is never past
// lastSeq: a stream can lose its last messages with its time unchanged (a
// server that lost the unsynced end of its file after a power loss, a stream
// restored from a backup) and gives their sequences to new messages.
func (s *Store) StreamOpened(created time.Time, lastSeq uint64) {
	id := created.UnixNano()
	s.mu.Lock()
	defer s.mu.Unlock()
	seq := min(s.streamSeq, lastSeq)
	if id != s.streamID && s.streamID != 0 {
		seq = 0
	}
	if id == s.streamID && seq == s.streamSeq {
		return
	}
	s.streamID, s.streamSeq = id, seq
	s.seriesDirty = true
}

// takeStreamPositionLocked moves the position in the stream to the message
// with the sequence seq, and returns true; for a message at or before the
// position (delivered again) it counts the duplicate and returns false. The
// order is that of the sequences, never of the publish times: the server that
// leads the stream stamps a message with its own clock, so after a change of
// that server a later message can carry an earlier time, and it is no
// redelivery. A message without a sequence (0, its metadata could not be
// read) is taken and leaves the position. The usage reports and the reported
// values are one stream, so they share the position; s.mu is held.
func (s *Store) takeStreamPositionLocked(seq uint64) bool {
	if seq == 0 {
		return true
	}
	if seq <= s.streamSeq {
		s.duplicateReports.Add(1)
		return false
	}
	s.streamSeq = seq
	return true
}

// groupForIngestLocked returns the index entry of a group a report adds to:
// the one there is (known), or a new one when the group fits under
// max_series (not stored until it has a point). count is the number of series
// of the jobs with the new group; ok is false when the group is refused; s.mu is held.
func (s *Store) groupForIngestLocked(key GroupKey) (gs *groupSeries, known bool, count int, ok bool) {
	gs, known = s.series[key]
	count = s.jobSeriesLocked()
	if known {
		return gs, true, count, true
	}
	scaled := s.Scaled(key)
	if !s.admitAtLocked(count, seriesPerGroup, scaled) {
		s.refusedLocked(scaled, key.String())
		return nil, false, count, false
	}
	return &groupSeries{}, false, count + seriesPerGroup, true
}

// ingestLocked adds a report to its window; s.mu is held.
func (s *Store) ingestLocked(report *structs.TaskGroupUsageReport, at time.Time) {
	interval := int64(s.cfg.SampleInterval / time.Second)
	ts := at.Unix()
	start := ts - ts%interval

	s.recordLiveLocked(report, at)
	if start+interval <= s.written || ts < s.newest-int64(s.cfg.PartitionDuration/time.Second) {
		s.droppedReports.Add(1)
		return
	}
	s.newest = max(s.newest, ts)
	if ts > s.lastReport+s.reportGap {
		s.unbrokenSince = ts
	}
	if ts >= s.lastReport {
		// A node reports once in each of its windows, with or without
		// allocations. Its window is what a client says: bounded.
		window := int64(min(report.Window, maxReportWindow) / time.Second)
		s.lastReport, s.reportGap = ts, max(interval, 2*window)
	}
	groups := s.pending[start]
	if groups == nil {
		groups = map[GroupKey]*window{}
		s.pending[start] = groups
	}
	for _, g := range report.Groups {
		// A group may carry application values only, or tasks killed before
		// their first sample (Samples is 0).
		if g == nil || (g.Samples <= 0 && len(g.App) == 0 && g.OOMKills <= 0) || g.JobID == "" || g.TaskGroup == "" {
			continue
		}
		ns := g.Namespace
		if ns == "" {
			ns = structs.DefaultNamespace
		}
		key := GroupKey{Namespace: ns, Job: g.JobID, Group: g.TaskGroup}
		gs, known, count, ok := s.groupForIngestLocked(key)
		if !ok {
			continue
		}
		w := groups[key]
		if w == nil {
			w = &window{}
		}
		// The usage is added only for a group that has some: a report with
		// application values only changes no series of the group.
		stored := g.Samples > 0
		if stored {
			w.addUsage(g)
		} else if g.OOMKills > 0 {
			w.addCount(metricIndex(MetricOOMKills), float64(g.OOMKills))
			stored = true
		}
		if s.ingestAppLocked(key, gs, w, start, g.App, count) {
			stored = true
		}
		if !stored {
			continue
		}
		if !known {
			s.series[key] = gs
			s.seriesDirty = true
		}
		groups[key] = w
		s.groupLast[key] = max(s.groupLast[key], start)
	}
}

// UnbrokenSince returns the time since when the store took the usage reports of
// the nodes without a gap up to now, across a restart of the server: the store
// knows the usage of a range only if it starts at or after it. After a gap (all
// servers were down, the store is new) the nodes report again one by one, and
// the first interval holds only some of them. It is the zero time when there
// was no report, or none for a while.
func (s *Store) UnbrokenSince(now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastReport == 0 || now.Unix() > s.lastReport+s.reportGap {
		return time.Time{}
	}
	return time.Unix(s.unbrokenSince, 0)
}

// AllocCounts are the allocations of a task group by status, and the task
// restarts of its allocations since the previous sample.
type AllocCounts struct {
	Running  int
	Queued   int
	Starting int
	Failed   int
	Lost     int
	Restarts int
}

// active reports whether the group has work: allocations running, queued or
// starting, or restarts. Failed and lost allocations alone do not make a
// series: the summaries of old jobs keep them.
func (c AllocCounts) active() bool {
	return c.Running > 0 || c.Queued > 0 || c.Starting > 0 || c.Restarts > 0
}

// RecordAllocs stores the allocations of the task groups sampled by the
// server at the time at. Task groups without series and without work (see
// AllocCounts.active) are left out.
func (s *Store) RecordAllocs(at time.Time, groups map[GroupKey]AllocCounts) {
	interval := int64(s.cfg.SampleInterval / time.Second)
	ts := at.Unix()
	start := ts - ts%interval
	running, queued := metricIndex(MetricAllocsRunning), metricIndex(MetricAllocsQueued)
	starting, failed, lost := metricIndex(MetricAllocsStarting), metricIndex(MetricAllocsFailed), metricIndex(MetricAllocsLost)
	restarts := metricIndex(MetricRestarts)

	s.mu.Lock()
	defer s.mu.Unlock()
	if start+interval <= s.written {
		return
	}
	s.newest = max(s.newest, ts)
	windows := s.pending[start]
	if windows == nil {
		windows = map[GroupKey]*window{}
		s.pending[start] = windows
	}
	for key, n := range groups {
		if _, ok := s.series[key]; !ok {
			if !n.active() {
				continue
			}
			scaled := s.Scaled(key)
			if !s.admitLocked(seriesPerGroup, scaled) {
				s.refusedLocked(scaled, key.String())
				continue
			}
			s.series[key] = &groupSeries{}
			s.seriesDirty = true
		}
		s.groupLast[key] = max(s.groupLast[key], start)
		w := windows[key]
		if w == nil {
			w = &window{}
			windows[key] = w
		}
		w.setState(running, float64(n.Running))
		w.setState(queued, float64(n.Queued))
		w.setState(starting, float64(n.Starting))
		w.setState(failed, float64(n.Failed))
		w.setState(lost, float64(n.Lost))
		w.addCount(restarts, float64(n.Restarts))
	}
}

// run writes the finished windows and enforces the disk cap until Close.
func (s *Store) run() {
	defer close(s.doneCh)
	tick := time.NewTicker(max(s.cfg.SampleInterval/3, time.Second))
	defer tick.Stop()
	maintain := time.NewTicker(maintenanceInterval)
	defer maintain.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-tick.C:
			now := time.Now()
			s.setBack(now)
			// A window is written one interval after it ended, so that late
			// reports still count.
			if err := s.flush(now.Add(-s.cfg.SampleInterval)); err != nil {
				s.logger.Warn("writing the usage failed", "error", err)
			}
		case <-maintain.C:
			s.maintain()
		}
	}
}

// flush writes the windows that ended before until. A window leaves pending
// once its points are in the database, so a reader that looks at pending first
// finds it in one of them; written keeps later reports out of it meanwhile.
func (s *Store) flush(until time.Time) error {
	interval := int64(s.cfg.SampleInterval / time.Second)
	limit := until.Unix()

	s.mu.Lock()
	var rows []tstorage.Row
	var done []int64
	for start, groups := range s.pending {
		if start+interval > limit {
			continue
		}
		done = append(done, start)
		for key, w := range groups {
			s.noteSamplesLocked(key, start, w)
			labels := key.labels()
			for i, d := range groupMetricDefs {
				avg, mx, ok := w.value(i)
				if !ok {
					continue
				}
				rows = append(rows,
					tstorage.Row{Metric: d.name + ".avg", Labels: labels,
						DataPoint: tstorage.DataPoint{Timestamp: start, Value: avg}},
					tstorage.Row{Metric: d.name + ".max", Labels: labels,
						DataPoint: tstorage.DataPoint{Timestamp: start, Value: mx}})
			}
			for name := range w.app {
				avg, mx, ok := w.appValue(name)
				if !ok {
					continue
				}
				rows = append(rows,
					tstorage.Row{Metric: AppMetric(name) + ".avg", Labels: labels,
						DataPoint: tstorage.DataPoint{Timestamp: start, Value: avg}},
					tstorage.Row{Metric: AppMetric(name) + ".max", Labels: labels,
						DataPoint: tstorage.DataPoint{Timestamp: start, Value: mx}})
			}
			for name, a := range w.reported {
				if a.weight == 0 {
					continue
				}
				rows = append(rows,
					tstorage.Row{Metric: ReportedMetric(name) + ".avg", Labels: labels,
						DataPoint: tstorage.DataPoint{Timestamp: start, Value: a.sum / a.weight}},
					tstorage.Row{Metric: ReportedMetric(name) + ".max", Labels: labels,
						DataPoint: tstorage.DataPoint{Timestamp: start, Value: a.max}})
			}
		}
	}
	rows = append(rows, s.gaugeRowsLocked(limit, interval)...)
	if aligned := limit - limit%interval; aligned > s.written {
		s.written = aligned
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, start := range done {
			delete(s.pending, start)
		}
	}()

	if len(rows) == 0 {
		return nil
	}
	// A record of the write-ahead log has the rows of one time.
	slices.SortStableFunc(rows, func(a, b tstorage.Row) int { return cmp.Compare(a.Timestamp, b.Timestamp) })
	var mainRows, hostRows []tstorage.Row
	for _, r := range rows {
		if HostMetric(r.Metric) {
			hostRows = append(hostRows, r)
		} else {
			mainRows = append(mainRows, r)
		}
	}
	return errors.Join(s.main.insert(mainRows), s.hosts.insert(hostRows))
}

// db returns the database that keeps a metric (with or without the .avg or
// .max of its series).
func (s *Store) db(metric string) *database {
	if HostMetric(metric) {
		return s.hosts
	}
	return s.main
}

// maintain removes the oldest partitions above the disk cap of each
// database, forgets the series without a point within the retention, warns of
// the series that did not fit and saves the series.
func (s *Store) maintain() {
	if n := s.forget(time.Now()); n > 0 {
		s.logger.Debug("forgot the series without a point within the retention", "series", n)
	}
	s.warnRefused(time.Now())
	s.enforceDiskCap(s.main)
	s.enforceDiskCap(s.hosts)
	if err := s.saveSeries(); err != nil {
		s.logger.Warn("saving the list of the task groups with series failed", "error", err)
	}
}

// enforceDiskCap removes the oldest partitions of a database while it is
// above its disk cap.
func (s *Store) enforceDiskCap(d *database) {
	maxDisk := d.maxDiskSize.Load()
	if maxDisk <= 0 {
		return
	}
	for d.db.Stats().DiskBytes > maxDisk {
		removed, err := d.db.RemoveOldestDiskPartition()
		if err != nil {
			s.logger.Warn("failed to remove the oldest partition above the disk limit", "setting", d.diskName, "error", err)
			return
		}
		if !removed {
			return
		}
		s.logger.Info("removed the oldest partition above the disk limit", "setting", d.diskName, "limit", maxDisk)
	}
}

// forget removes the task groups and the gauge series without a point within
// the retention of their database before now from the index of the series,
// and returns how many series that are (as counted toward the limits): a host
// series is forgotten after host_retention, any other after retention. They
// no longer count toward a limit nor appear in the list of series; a
// forgotten series that gets a point again starts again. Their points stay
// until their partition expires. A series with a point in a window not
// written yet is kept: the index and the windows change under s.mu only, so a
// point that comes meanwhile either keeps the series or starts it again.
func (s *Store) forget(now time.Time) int {
	cutoff := now.Add(-s.Retention()).Unix()
	hostCutoff := now.Add(-s.HostRetention()).Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setBackLast(now)
	n := 0
	for key, gs := range s.series {
		// An application value name leaves the group without a point within
		// the retention, like a group.
		for name, last := range gs.app {
			if last >= cutoff || s.appPendingLocked(key, name) {
				continue
			}
			delete(gs.app, name)
			s.appNames--
			n += 2
		}
		for name, last := range gs.reported {
			if last >= cutoff || s.reportedPendingLocked(key, name) {
				continue
			}
			delete(gs.reported, name)
			s.reportedNames--
			n += 2
		}
		last, ok := s.groupLast[key]
		if !ok {
			s.groupLast[key] = now.Unix() // not known: a full retention from now
			continue
		}
		if last >= cutoff || s.groupPendingLocked(key) {
			continue
		}
		s.appNames -= len(gs.app)
		s.reportedNames -= len(gs.reported)
		n += 2 * (len(gs.app) + len(gs.reported))
		delete(s.series, key)
		delete(s.groupLast, key)
		n += seriesPerGroup
	}
	for key, g := range s.gauges {
		last, ok := s.gaugeLast[key]
		if !ok {
			s.gaugeLast[key] = now.Unix()
			continue
		}
		limit := cutoff
		if HostMetric(g.Metric) {
			limit = hostCutoff
		}
		if last >= limit || s.gaugePendingLocked(key) {
			continue
		}
		s.dropGaugeLocked(key)
		n += gaugeSeriesCount(g.Metric)
	}
	s.pruneReportedLastLocked()
	if n > 0 {
		s.seriesDirty = true
		s.forgottenSeries.Add(uint64(n))
	}
	return n
}

// groupPendingLocked reports whether a task group has a window not written
// yet; s.mu is held.
func (s *Store) groupPendingLocked(key GroupKey) bool {
	for _, groups := range s.pending {
		if _, ok := groups[key]; ok {
			return true
		}
	}
	return false
}

// gaugePendingLocked reports whether a gauge series has a window not written
// yet; s.mu is held.
func (s *Store) gaugePendingLocked(key string) bool {
	for _, values := range s.gaugePending {
		if _, ok := values[key]; ok {
			return true
		}
	}
	return false
}

// Close writes the pending windows and closes the store.
func (s *Store) Close() error {
	var err error
	s.stopOnce.Do(func() {
		close(s.stopCh)
		<-s.doneCh
		s.setBack(time.Now())
		err = errors.Join(
			s.flush(time.Unix(1<<62, 0)),
			s.saveSeries(),
			s.main.db.Close(),
			s.hosts.db.Close(),
		)
	})
	return err
}

// SetRetention changes the retention of the main store at run time. A
// shorter retention removes the partitions now past it at once; a longer one
// keeps what is still on disk longer, and what was removed does not come
// back.
func (s *Store) SetRetention(retention time.Duration) error {
	return s.setRetention(s.main, retention)
}

// SetHostRetention changes the retention of the hosts store at run time,
// like SetRetention.
func (s *Store) SetHostRetention(retention time.Duration) error {
	return s.setRetention(s.hosts, retention)
}

func (s *Store) setRetention(d *database, retention time.Duration) error {
	if err := checkRetention(d.retentionName, retention); err != nil {
		return err
	}
	select {
	case <-s.stopCh:
		return errors.New("the metrics store is closed")
	default:
	}
	if err := d.db.SetRetention(retention); err != nil {
		return fmt.Errorf("setting the %s of the metrics store: %w", d.retentionName, err)
	}
	d.retention.Store(int64(retention))
	return nil
}

// Retention returns the retention of the main store in effect.
func (s *Store) Retention() time.Duration {
	return time.Duration(s.main.retention.Load())
}

// HostRetention returns the retention of the hosts store in effect.
func (s *Store) HostRetention() time.Duration {
	return time.Duration(s.hosts.retention.Load())
}

// RetentionOf returns the retention in effect of the database that keeps a
// metric: HostRetention for a host metric, Retention for any other.
func (s *Store) RetentionOf(metric string) time.Duration {
	return time.Duration(s.db(metric).retention.Load())
}

// Reload applies a reloaded configuration. The retention, host_retention,
// max_disk_size, host_max_disk_size and max_series apply at once: the disk
// caps at the next maintenance (within a minute), max_series to new series
// only. partition_duration,
// sample_interval and wal_buffered_size shape the files and the sampling and
// need a restart: a change of them is logged and ignored.
func (s *Store) Reload(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	var restart []string
	if cfg.PartitionDuration != s.cfg.PartitionDuration {
		restart = append(restart, "partition_duration")
	}
	if cfg.SampleInterval != s.cfg.SampleInterval {
		restart = append(restart, "sample_interval")
	}
	if cfg.WALBufferedSize != s.cfg.WALBufferedSize {
		restart = append(restart, "wal_buffered_size")
	}
	if len(restart) > 0 {
		s.logger.Warn("changed metrics_store settings apply only after a restart", "settings", restart,
			"partition_duration", s.cfg.PartitionDuration, "sample_interval", s.cfg.SampleInterval)
	}

	for _, l := range []struct {
		d           *database
		retention   time.Duration
		maxDiskSize int64
	}{
		{s.main, cfg.Retention, cfg.MaxDiskSize},
		{s.hosts, cfg.HostRetention, cfg.HostMaxDiskSize},
	} {
		if old := time.Duration(l.d.retention.Load()); old != l.retention {
			if err := s.setRetention(l.d, l.retention); err != nil {
				return err
			}
			s.logger.Info("metrics store setting changed", "setting", l.d.retentionName, "from", FormatRetention(old), "to", FormatRetention(l.retention))
		}
		if old := l.d.maxDiskSize.Swap(l.maxDiskSize); old != l.maxDiskSize {
			s.logger.Info("metrics store setting changed", "setting", l.d.diskName, "from", old, "to", l.maxDiskSize)
		}
	}
	s.mu.Lock()
	old := s.cfg.MaxSeries
	s.cfg.MaxSeries = cfg.MaxSeries
	s.mu.Unlock()
	if old != cfg.MaxSeries {
		s.logger.Info("metrics store setting changed", "setting", "max_series", "from", old, "to", cfg.MaxSeries)
	}
	return nil
}

// UsageWindow is the usage of a task group in one sample interval, as the
// store keeps it. Its samples are those the interval had, or one when the store
// does not know them (KeepSamples).
type UsageWindow struct {
	Start time.Time
	Usage *structs.TaskGroupUsage

	// Reported are the values reported for the group in the interval, by
	// name.
	Reported map[string]structs.TaskGroupUsageValue

	// ReportedLast are, by name of Reported, when the newest report of the
	// value the store took was taken and the time to live it asked for: the
	// newest of every interval, not of this one. A name the store took no
	// report of since it started is not in it.
	ReportedLast map[string]ReportedLast
}

// usageMetrics are the values of a UsageWindow.
var usageMetrics = []struct {
	name  string
	value func(*structs.TaskGroupUsage) *structs.TaskGroupUsageValue
}{
	{MetricCPU, func(g *structs.TaskGroupUsage) *structs.TaskGroupUsageValue { return &g.CPUPercent }},
	{MetricCPUMHz, func(g *structs.TaskGroupUsage) *structs.TaskGroupUsageValue { return &g.CPUMHz }},
	{MetricMemory, func(g *structs.TaskGroupUsage) *structs.TaskGroupUsageValue { return &g.MemoryPercent }},
	{MetricMemoryMB, func(g *structs.TaskGroupUsage) *structs.TaskGroupUsageValue { return &g.MemoryMB }},
	{MetricCPUThrottled, func(g *structs.TaskGroupUsage) *structs.TaskGroupUsageValue { return &g.CPUThrottledPercent }},
	{MetricMemoryCacheMB, func(g *structs.TaskGroupUsage) *structs.TaskGroupUsageValue { return &g.MemoryCacheMB }},
}

// UsageSince returns the CPU and memory usage and the application values of
// every task group since from, by sample interval: the stored points and the
// windows not written yet. A window with application values only is returned
// with no samples of usage. It seeds the built-in autoscaler of a new leader.
func (s *Store) UsageSince(from time.Time) ([]UsageWindow, error) {
	type wkey struct {
		group GroupKey
		start int64
	}
	found := map[wkey]*structs.TaskGroupUsage{}
	// get returns the usage of a window. A window with usage counts at least
	// one sample; one with application values only has none, like the report
	// that carried them.
	get := func(k GroupKey, start int64, withUsage bool) *structs.TaskGroupUsage {
		g := found[wkey{k, start}]
		if g == nil {
			g = &structs.TaskGroupUsage{Namespace: k.Namespace, JobID: k.Job, TaskGroup: k.Group}
			found[wkey{k, start}] = g
		}
		if withUsage {
			g.Samples = max(g.Samples, 1)
		}
		return g
	}
	setApp := func(k GroupKey, start int64, name string, set func(*structs.AppUsageValue)) {
		g := get(k, start, false)
		if g.App == nil {
			g.App = map[string]structs.AppUsageValue{}
		}
		v := g.App[name]
		v.Samples = max(v.Samples, 1)
		set(&v)
		g.App[name] = v
	}
	reported := map[wkey]map[string]structs.TaskGroupUsageValue{}
	setReported := func(k GroupKey, start int64, name string, set func(*structs.TaskGroupUsageValue)) {
		get(k, start, false)
		values := reported[wkey{k, start}]
		if values == nil {
			values = map[string]structs.TaskGroupUsageValue{}
			reported[wkey{k, start}] = values
		}
		v := values[name]
		set(&v)
		values[name] = v
	}

	// The windows not written yet.
	s.mu.Lock()
	for start, groups := range s.pending {
		if start < from.Unix() {
			continue
		}
		for k, w := range groups {
			hasCPU := w.has[metricIndex(MetricCPU)]
			kills, _, _ := w.value(metricIndex(MetricOOMKills))
			if !hasCPU && len(w.app) == 0 && len(w.reported) == 0 && kills == 0 {
				continue // only allocations
			}
			if hasCPU {
				g := get(k, start, true)
				for _, m := range usageMetrics {
					avg, mx, _ := w.value(metricIndex(m.name))
					*m.value(g) = structs.TaskGroupUsageValue{Avg: avg, Max: mx}
				}
			}
			if kills > 0 {
				get(k, start, false).OOMKills = int(math.Round(kills))
			}
			for name := range w.app {
				if avg, mx, ok := w.appValue(name); ok {
					setApp(k, start, name, func(v *structs.AppUsageValue) { v.Avg, v.Max = avg, mx })
				}
			}
			samplesOf(start, w).set(get(k, start, false))
			for name, a := range w.reported {
				if a.weight > 0 {
					avg, mx := a.sum/a.weight, a.max
					setReported(k, start, name, func(v *structs.TaskGroupUsageValue) { v.Avg, v.Max = avg, mx })
				}
			}
		}
	}
	s.mu.Unlock()

	end := time.Now().Add(s.cfg.SampleInterval).Unix()
	for _, gs := range s.GroupSeries() {
		k := gs.Key
		labels := k.labels()
		for _, m := range usageMetrics {
			avg, err := s.selectPoints(m.name+".avg", labels, from.Unix(), end)
			if err != nil {
				return nil, err
			}
			mx, err := s.selectPoints(m.name+".max", labels, from.Unix(), end)
			if err != nil {
				return nil, err
			}
			for _, p := range avg {
				m.value(get(k, p.Timestamp, true)).Avg = p.Value
			}
			for _, p := range mx {
				m.value(get(k, p.Timestamp, true)).Max = p.Value
			}
		}
		// The kills of an interval go to the window of the usage. Tasks killed
		// before their first sample make a window without usage.
		kills, err := s.selectPoints(MetricOOMKills+".avg", labels, from.Unix(), end)
		if err != nil {
			return nil, err
		}
		for _, p := range kills {
			if n := int(math.Round(p.Value)); n > 0 {
				get(k, p.Timestamp, false).OOMKills = n
			}
		}
		for _, name := range gs.App {
			avg, err := s.selectPoints(AppMetric(name)+".avg", labels, from.Unix(), end)
			if err != nil {
				return nil, err
			}
			mx, err := s.selectPoints(AppMetric(name)+".max", labels, from.Unix(), end)
			if err != nil {
				return nil, err
			}
			for _, p := range avg {
				setApp(k, p.Timestamp, name, func(v *structs.AppUsageValue) { v.Avg = p.Value })
			}
			for _, p := range mx {
				setApp(k, p.Timestamp, name, func(v *structs.AppUsageValue) { v.Max = p.Value })
			}
		}
		for _, name := range gs.Reported {
			avg, err := s.selectPoints(ReportedMetric(name)+".avg", labels, from.Unix(), end)
			if err != nil {
				return nil, err
			}
			mx, err := s.selectPoints(ReportedMetric(name)+".max", labels, from.Unix(), end)
			if err != nil {
				return nil, err
			}
			for _, p := range avg {
				setReported(k, p.Timestamp, name, func(v *structs.TaskGroupUsageValue) { v.Avg = p.Value })
			}
			for _, p := range mx {
				setReported(k, p.Timestamp, name, func(v *structs.TaskGroupUsageValue) { v.Max = p.Value })
			}
		}
	}

	out := make([]UsageWindow, 0, len(found))
	s.mu.Lock()
	for k, g := range found {
		if gs := s.series[k.group]; gs != nil {
			if i := slices.IndexFunc(gs.samples, func(n windowSamples) bool { return n.start == k.start }); i >= 0 {
				gs.samples[i].set(g)
			}
		}
		out = append(out, UsageWindow{Start: time.Unix(k.start, 0), Usage: g, Reported: reported[k],
			ReportedLast: s.reportedLastLocked(reportedLastKey{group: k.group}, reported[k])})
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b UsageWindow) int { return a.Start.Compare(b.Start) })
	return out, nil
}

// SetScaledGroups replaces the set of the task groups a scaling policy
// scales. The store keeps its own copy.
func (s *Store) SetScaledGroups(set map[GroupKey]struct{}) {
	c := maps.Clone(set)
	if c == nil {
		c = map[GroupKey]struct{}{}
	}
	s.scaled.Store(&c)
}

// Scaled reports whether a scaling policy scales the task group.
func (s *Store) Scaled(key GroupKey) bool {
	set := s.scaled.Load()
	if set == nil {
		return false
	}
	_, ok := (*set)[key]
	return ok
}

// Groups returns the task groups with series, sorted.
func (s *Store) Groups() []GroupKey {
	s.mu.Lock()
	out := make([]GroupKey, 0, len(s.series))
	for k := range s.series {
		out = append(out, k)
	}
	s.mu.Unlock()
	slices.SortFunc(out, compareKeys)
	return out
}

func (s *Store) loadSeries() error {
	if s.cfg.Dir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(s.cfg.Dir, seriesFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var saved savedSeries
	if err := json.Unmarshal(b, &saved); err != nil {
		return err
	}
	s.streamID, s.streamSeq, s.written = saved.StreamID, saved.StreamSeq, saved.Written
	s.unbrokenSince, s.lastReport, s.reportGap = saved.UnbrokenSince, saved.LastReport, saved.ReportGap
	// A series without the time of its newest point (a file of an older
	// version) gets a full retention from now.
	now := time.Now().Unix()
	lastOr := func(id string) int64 {
		if last, ok := saved.Last[id]; ok {
			return last
		}
		return now
	}
	for _, k := range saved.Groups {
		gs := &groupSeries{}
		s.series[k] = gs
		s.groupLast[k] = lastOr(groupLastID(k))
		// A name that is not valid or beyond the cap of the group is left
		// out; a file without names loads none.
		loadNames(&gs.app, &s.appNames, saved.App[groupLastID(k)])
		loadNames(&gs.reported, &s.reportedNames, saved.Reported[groupLastID(k)])
	}
	for _, g := range saved.Gauges {
		if _, ok := gaugeLabelNames(g.Metric); ok {
			key := gaugeKey(g.Metric, g.Labels)
			if _, dup := s.gauges[key]; !dup {
				s.addGaugeLocked(key, g, false)
			}
			s.gaugeLast[key] = lastOr(key)
		}
	}
	// What a series counts toward depends on the others.
	for key, g := range s.gauges {
		if s.ofJobsLocked(g.Metric, g.Labels) {
			s.jobGauges[key] = struct{}{}
		}
	}
	return nil
}

// loadNames adds the names of a saved group to its index, counting them: a
// name that is not valid or beyond the cap of the group is left out.
func loadNames(index *map[string]int64, count *int, saved map[string]int64) {
	for _, name := range slices.Sorted(maps.Keys(saved)) {
		if len(*index) >= structs.MaxAppMetricsPerGroup {
			break
		}
		if !structs.ValidAppMetricName(name) {
			continue
		}
		if *index == nil {
			*index = map[string]int64{}
		}
		(*index)[name] = saved[name]
		*count++
	}
}

// groupLastID is the key of a task group in savedSeries.Last; the keys of
// the gauge series (gaugeKey) start with the metric name instead.
func groupLastID(k GroupKey) string {
	return "\x00" + k.Namespace + "\x00" + k.Job + "\x00" + k.Group
}

// lastLocked returns the times of the newest points by savedSeries.Last
// key; s.mu is held.
func (s *Store) lastLocked() map[string]int64 {
	out := make(map[string]int64, len(s.groupLast)+len(s.gaugeLast))
	for k, v := range s.groupLast {
		out[groupLastID(k)] = v
	}
	for k, v := range s.gaugeLast {
		out[k] = v
	}
	return out
}

// savedSeries is the content of the series file.
type savedSeries struct {
	Groups []GroupKey
	Gauges []GaugeSeries

	// StreamID and StreamSeq are the position in the stream of the reports
	// (the time the stream was created in Unix nanoseconds, and the sequence
	// of the newest message taken), Written the end of the windows written: a
	// window is written once, also across a restart.
	StreamID  int64
	StreamSeq uint64
	Written   int64

	// UnbrokenSince, LastReport and ReportGap are the fields of the store with
	// these names (Unix seconds, and seconds).
	UnbrokenSince int64 `json:",omitempty"`
	LastReport    int64 `json:",omitempty"`
	ReportGap     int64 `json:",omitempty"`

	// Last is the start of the newest window with a point of each series
	// (Unix seconds), by groupLastID for the task groups and gaugeKey for the
	// gauges.
	Last map[string]int64 `json:",omitempty"`

	// App are the application value names of the task groups, with the start
	// of the newest window with a point of each (Unix seconds), by
	// groupLastID.
	App map[string]map[string]int64 `json:",omitempty"`

	// Reported are the names of the reported values, the same way.
	Reported map[string]map[string]int64 `json:",omitempty"`
}

// saveSeries writes the series when they changed, atomically.
func (s *Store) saveSeries() error {
	if s.cfg.Dir == "" {
		return nil
	}
	s.mu.Lock()
	if !s.seriesDirty {
		s.mu.Unlock()
		return nil
	}
	s.seriesDirty = false
	streamID, streamSeq := s.streamID, s.streamSeq
	unbrokenSince, lastReport, reportGap := s.unbrokenSince, s.lastReport, s.reportGap
	last := s.lastLocked()
	app := map[string]map[string]int64{}
	reported := map[string]map[string]int64{}
	for k, gs := range s.series {
		if len(gs.app) > 0 {
			app[groupLastID(k)] = maps.Clone(gs.app)
		}
		if len(gs.reported) > 0 {
			reported[groupLastID(k)] = maps.Clone(gs.reported)
		}
	}
	// Close flushes with a limit in the far future: what is written ends
	// with the window of the newest report.
	interval := int64(s.cfg.SampleInterval / time.Second)
	written := min(s.written, s.newest-s.newest%interval+interval)
	s.mu.Unlock()

	b, err := json.Marshal(savedSeries{Groups: s.Groups(), Gauges: s.Gauges(),
		StreamID: streamID, StreamSeq: streamSeq, Written: written, Last: last, App: app, Reported: reported,
		UnbrokenSince: unbrokenSince, LastReport: lastReport, ReportGap: reportGap})
	if err != nil {
		return err
	}
	path := filepath.Join(s.cfg.Dir, seriesFile)
	tmp := path + ".tmp"
	// clean room bugfix: this was `if err := os.WriteFile(...); err == nil`,
	// whose err shadowed the one below, so a failed write or rename returned
	// nil and left the series marked as saved.
	err = os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		s.mu.Lock()
		s.seriesDirty = true
		s.mu.Unlock()
	}
	return err
}

// DatabaseStatus is the state of one of the databases of the store.
type DatabaseStatus struct {
	Partitions     int
	DiskPartitions int
	DiskBytes      int64
	MaxDiskSize    int64
	// Series is the number of the series of the database.
	Series int
	// Oldest and Newest are the times of the oldest and the newest point.
	Oldest    time.Time
	Newest    time.Time
	Retention time.Duration
}

// Status is the state of the store: the fields of the main store, and the
// hosts store in Hosts.
type Status struct {
	Partitions     int
	DiskPartitions int
	DiskBytes      int64
	MaxDiskSize    int64
	// Series is the number of the series of the jobs, which MaxSeries
	// limits. ClusterSeries is that of the nodes and the cluster, in both
	// databases, which have a fixed limit of their own, MaxClusterSeries (0
	// for none, like MaxSeries).
	Series           int
	MaxSeries        int
	ClusterSeries    int
	MaxClusterSeries int
	// Oldest and Newest are the times of the oldest and the newest point.
	Oldest time.Time
	Newest time.Time
	// DroppedReports counts the reports too old to store or late for a
	// window already written, DroppedGroups the
	// task groups left out at max_series.
	DroppedReports uint64
	DroppedGroups  uint64
	// DroppedNames counts the application values left out because their
	// group has the most names already, DroppedScaledSeries the series of the
	// scaled groups (their usage and application values) and of the scaling
	// gauges left out at max_series. The other groups and gauges are left
	// out 5 percent of max_series earlier, and counted in DroppedGroups.
	DroppedNames        uint64
	DroppedScaledSeries uint64
	// DroppedClusterSeries counts the series of the nodes and the cluster
	// left out at MaxClusterSeries.
	DroppedClusterSeries uint64
	// DuplicateReports counts the reports a stream delivered again.
	DuplicateReports uint64
	// ForgottenSeries counts the series removed from the index for having no
	// point within the retention (as counted toward the limits).
	ForgottenSeries uint64
	Retention       time.Duration
	SampleInterval  time.Duration

	// Hosts is the state of the hosts store.
	Hosts DatabaseStatus
}

// Status returns the state of the store.
func (s *Store) Status() *Status {
	s.mu.Lock()
	series, clusterSeries := s.jobSeriesLocked(), s.clusterSeriesLocked()
	hostSeries := 0
	for _, g := range s.gauges {
		if HostMetric(g.Metric) {
			hostSeries += 2
		}
	}
	maxSeries, maxClusterSeries := s.cfg.MaxSeries, clusterSeriesLimit
	if maxSeries <= 0 {
		maxClusterSeries = 0
	}
	s.mu.Unlock()
	main := s.main.status(series + clusterSeries - hostSeries)
	return &Status{
		Partitions:           main.Partitions,
		DiskPartitions:       main.DiskPartitions,
		DiskBytes:            main.DiskBytes,
		MaxDiskSize:          main.MaxDiskSize,
		Series:               series,
		MaxSeries:            maxSeries,
		ClusterSeries:        clusterSeries,
		MaxClusterSeries:     maxClusterSeries,
		Oldest:               main.Oldest,
		Newest:               main.Newest,
		DroppedReports:       s.droppedReports.Load(),
		DroppedGroups:        s.droppedGroups.Load(),
		DroppedNames:         s.droppedNames.Load(),
		DroppedScaledSeries:  s.droppedScaledSeries.Load(),
		DroppedClusterSeries: s.droppedClusterSeries.Load(),
		DuplicateReports:     s.duplicateReports.Load(),
		ForgottenSeries:      s.forgottenSeries.Load(),
		Retention:            main.Retention,
		SampleInterval:       s.cfg.SampleInterval,
		Hosts:                s.hosts.status(hostSeries),
	}
}

// ObjectKey identifies a custom object: its namespace ("" for an object of a
// cluster-scoped kind), its kind ("group/Kind") and its name.
type ObjectKey struct {
	Namespace string
	Kind      string
	Name      string
}
