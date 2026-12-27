// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/internal/tstorage"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The metrics the servers sample from their state and from the live usage
// of the nodes, apart from the task groups. Each is stored as <name>.avg and
// <name>.max with the same value, the last sampled in the interval; the
// node metrics (norca.node.*) come from the reports of the clients and have
// the mean and the largest measurement of the interval.
const (
	// The capacity of the ready nodes of a datacenter and node pool
	// (labels dc, pool, class), in percent of the capacity left after the
	// reserved resources: allocated by the running allocations, and actually
	// used as the clients report it.
	//
	// The label class is the node class. The series with class "" covers all
	// the nodes of the datacenter and pool, whatever their class, and is what
	// a query without a class gets; for every node class that is set there is
	// a series of its own with the nodes of that class only.
	MetricClusterCPUAllocated    = "norca.cluster.cpu_allocated"
	MetricClusterCPUUsed         = "norca.cluster.cpu_used"
	MetricClusterMemoryAllocated = "norca.cluster.memory_allocated"
	MetricClusterMemoryUsed      = "norca.cluster.memory_used"
	MetricClusterDiskAllocated   = "norca.cluster.disk_allocated"
	// MetricClusterNodesReady is the number of ready, eligible nodes of a
	// datacenter and node pool (and, with a class, of that node class).
	MetricClusterNodesReady = "norca.cluster.nodes_ready"

	// The nodes of a datacenter and node pool (labels dc, pool) that are
	// down, disconnected, ready and being drained, and ready but not
	// eligible for scheduling (draining ones included): beside nodes_ready,
	// ready + ineligible are the ready nodes.
	MetricNodesDown         = "norca.nodes.down"
	MetricNodesDisconnected = "norca.nodes.disconnected"
	MetricNodesDraining     = "norca.nodes.draining"
	MetricNodesIneligible   = "norca.nodes.ineligible"

	// The demand that cannot be placed for want of capacity (labels dc,
	// pool), from the blocked evaluations of the leader: the CPU (MHz) and
	// memory (MiB) of the unplaced allocations, the number of blocked
	// evaluations, and the unplaced allocations that need a node of their
	// own (distinct_hosts). The demand of a job that can use several
	// datacenters is counted in each of them.
	MetricClusterBlockedCPU             = "norca.cluster.blocked_cpu_mhz"
	MetricClusterBlockedMemory          = "norca.cluster.blocked_memory_mb"
	MetricClusterBlockedEvals           = "norca.cluster.blocked_evals"
	MetricClusterBlockedAllocsExclusive = "norca.cluster.blocked_allocs_exclusive"
	// MetricClusterBlockedUnverifiable counts the unplaced allocations whose
	// constraint cannot be checked ahead of time against a new node (a
	// distinct_property on a property other than the datacenter or the
	// pool): the work waits.
	MetricClusterBlockedUnverifiable = "norca.cluster.blocked_unverifiable"

	// MetricAutopilotHealthy (1 healthy, 0 not) and
	// MetricAutopilotFailureTolerance are the health of the servers; only
	// the leader has them.
	MetricAutopilotHealthy          = "norca.cluster.autopilot_healthy"
	MetricAutopilotFailureTolerance = "norca.cluster.autopilot_failure_tolerance"

	// The voters of the Raft configuration, the standby servers ready for a
	// promotion (healthy non-voters with the role standby), and the standby
	// promotions and demotions seen by the leader since it became the
	// leader; only the leader has them.
	MetricAutopilotVoters            = "norca.cluster.autopilot_voters"
	MetricAutopilotStandbysReady     = "norca.cluster.autopilot_standbys_ready"
	MetricAutopilotStandbyPromotions = "norca.cluster.autopilot_standby_promotions"
	MetricAutopilotStandbyDemotions  = "norca.cluster.autopilot_standby_demotions"

	// The clients and the servers whose clock differs from that of the
	// leader by more than one second, and the largest difference of one of
	// them in seconds; only the leader has them.
	MetricClockNodesDiffering      = "norca.cluster.clock_nodes_differing"
	MetricClockNodeDifferenceMax   = "norca.cluster.clock_node_difference_max_seconds"
	MetricClockServersDiffering    = "norca.cluster.clock_servers_differing"
	MetricClockServerDifferenceMax = "norca.cluster.clock_server_difference_max_seconds"

	// The resources of the namespaces of a quota (label quota) in the
	// region: allocated to their allocations (MHz, MiB), and actually used
	// as the clients report it.
	MetricQuotaCPUAllocated    = "norca.quota.cpu_mhz_allocated"
	MetricQuotaCPUUsed         = "norca.quota.cpu_mhz_used"
	MetricQuotaMemoryAllocated = "norca.quota.memory_mb_allocated"
	MetricQuotaMemoryUsed      = "norca.quota.memory_mb_used"
)

// The scheduler and the control plane (family 5). The values of the eval
// broker, the plan queue, the blocked evaluations, the heartbeats, the
// secrets watchers and the autoscaler exist only on the leader, which alone
// samples them. The jobs and the backups are read from the state by every
// server; the security counters and the store's own values are those of the
// server that samples them.
const (
	// The evaluations of the eval broker: ready for a scheduler, handed to
	// one and not acknowledged yet, pending behind another evaluation of the
	// same job, waiting for their wait time, and delayed until a time
	// (reschedules).
	MetricSchedBrokerReady   = "norca.sched.broker_ready"
	MetricSchedBrokerUnacked = "norca.sched.broker_unacked"
	MetricSchedBrokerPending = "norca.sched.broker_pending"
	MetricSchedBrokerWaiting = "norca.sched.broker_waiting"
	MetricSchedBrokerDelayed = "norca.sched.broker_delayed"
	// MetricSchedPlanQueueDepth is the number of plans waiting to be
	// applied.
	MetricSchedPlanQueueDepth = "norca.sched.plan_queue_depth"
	// The blocked evaluations: all of them, those that escaped the node
	// classes, and those blocked by a quota.
	MetricSchedBlockedTotal      = "norca.sched.blocked_total"
	MetricSchedBlockedEscaped    = "norca.sched.blocked_escaped"
	MetricSchedBlockedQuotaLimit = "norca.sched.blocked_quota_limit"
	// MetricSchedHeartbeatsActive is the number of nodes whose heartbeat
	// the leader tracks.
	MetricSchedHeartbeatsActive = "norca.sched.heartbeats_active"

	// The jobs of a namespace (label ns) by status.
	MetricJobsPending = "norca.jobs.pending"
	MetricJobsRunning = "norca.jobs.running"
	MetricJobsDead    = "norca.jobs.dead"

	// The secret store: the active leases, the secrets about to expire and
	// expired, and those whose rotation is due.
	MetricSecretsLeasesActive = "norca.secrets.leases_active"
	MetricSecretsExpiring     = "norca.secrets.expiring"
	MetricSecretsExpired      = "norca.secrets.expired"
	MetricSecretsRotationDue  = "norca.secrets.rotation_due"

	// The backups: the age of the newest usable backup in seconds (no
	// series before the first one), and the size of its state object in
	// bytes and its upload time in seconds on each destination (label
	// destination); the backups an observer took for the leader (backup
	// prefer_observer), as the increase in the sample interval on the
	// sampling server.
	MetricBackupLastSuccessAge  = "norca.backup.last_success_age_seconds"
	MetricBackupSize            = "norca.backup.size_bytes"
	MetricBackupDuration        = "norca.backup.duration_seconds"
	MetricBackupTakenByObserver = "norca.backup.taken_by_observer"

	// Security events, as the increase in the sample interval on the
	// sampling server: workload certificates issued by the mTLS
	// certificate authority, jobs and variables denied by admission
	// control, and the calls and failed calls of each admission webhook
	// (label webhook).
	MetricSecurityCertificatesIssued = "norca.security.certificates_issued"
	MetricSecurityAdmissionDenied    = "norca.security.admission_denied"
	MetricSecurityWebhookCalls       = "norca.security.webhook_calls"
	MetricSecurityWebhookErrors      = "norca.security.webhook_errors"

	// The built-in autoscaler: the policies waiting for an evaluation, the
	// policies, and the targets suspended for oscillating.
	MetricAutoscalerQueue     = "norca.autoscaler.queue"
	MetricAutoscalerPolicies  = "norca.autoscaler.policies"
	MetricAutoscalerSuspended = "norca.autoscaler.oscillation_suspended"

	// The metrics store of the sampling server: its disk use in bytes (of
	// the main and the hosts store together), its series, and the reports it
	// dropped in the interval.
	MetricStoreDiskBytes      = "norca.store.disk_bytes"
	MetricStoreSeries         = "norca.store.series"
	MetricStoreDroppedReports = "norca.store.dropped_reports"
)

// The internals of the sampling server (family 8). Every server samples its
// own values into its own store, so the series carry no server label: the
// history of a server is read from that server. Only the AppendEntries time
// has a label, the follower it was sent to.
const (
	// MetricServerRaftDBBytes is the space the Raft log store takes on disk
	// in bytes: the files of the Badger database, or the file of BoltDB
	// (raft_store).
	MetricServerRaftDBBytes = "norca.server.raft_db_bytes"
	// MetricServerRaftLastContact is the time since the server last heard
	// from the leader in seconds; 0 on the leader, no point on a server
	// that never heard from one.
	MetricServerRaftLastContact = "norca.server.raft_last_contact_seconds"
	// MetricServerRaftCommitLag is the commit index less the applied index:
	// the committed entries the server has not applied yet.
	MetricServerRaftCommitLag = "norca.server.raft_commit_lag"
	// MetricServerRaftFSMPending is the number of batches of entries waiting
	// for the state machine.
	MetricServerRaftFSMPending = "norca.server.raft_fsm_pending"
	// MetricServerRaftTerm is the current Raft term; a rise is an election.
	MetricServerRaftTerm = "norca.server.raft_term"
	// MetricServerRaftCommit is the mean time in seconds from the moment the
	// leader appends an entry until a quorum stores it (committed), over the
	// sample interval; only the leader has it, and no point in an interval
	// without a commit.
	MetricServerRaftCommit = "norca.server.raft_commit_seconds"
	// MetricServerRaftAppendEntries is the mean time in seconds of the
	// AppendEntries requests of the leader to a follower (label peer, the
	// Raft server ID of the follower) over the sample interval; only the
	// leader has it.
	MetricServerRaftAppendEntries = "norca.server.raft_append_entries_seconds"
	// The RPC requests the server handled in the sample interval, from the
	// network and in process, and those answered with an error or that
	// failed on the connection.
	MetricServerRPCRequests = "norca.server.rpc_requests"
	MetricServerRPCErrors   = "norca.server.rpc_errors"

	// The system bus of the server: the bytes and messages of the JetStream
	// streams it stores a replica of, and the other servers of the region
	// it has a route to.
	MetricBusJetStreamBytes    = "norca.bus.jetstream_bytes"
	MetricBusJetStreamMessages = "norca.bus.jetstream_messages"
	MetricBusRoutes            = "norca.bus.routes"
)

// The host statistics of a client node (family 7; labels node, dc, pool,
// class), from the usage reports of the clients: the mean of the
// measurements of the sample interval and the largest one. The node label is
// the node ID; dc, pool and class are those of the node in the state of the
// server, not what the report says.
const (
	// MetricNodeCPUUsed is the CPU time in user and system mode in percent
	// of the CPU of the node, MetricNodeCPUMHz the same in MHz (only when
	// the client knows the CPU of the node).
	MetricNodeCPUUsed = "norca.node.cpu_used"
	MetricNodeCPUMHz  = "norca.node.cpu_mhz"
	// The memory in use and of the node in MiB.
	MetricNodeMemoryUsedMB  = "norca.node.memory_used_mb"
	MetricNodeMemoryTotalMB = "norca.node.memory_total_mb"
	// The space in use and the size in MiB, and the inodes in use in
	// percent, of the file system of the allocation directory.
	MetricNodeDiskUsedMB        = "norca.node.disk_used_mb"
	MetricNodeDiskTotalMB       = "norca.node.disk_total_mb"
	MetricNodeInodesUsedPercent = "norca.node.inodes_used_percent"
)

// HostMetric reports whether a metric (with or without the .avg or .max of
// its series) is a host metric, kept in the hosts store with its own
// retention (host_retention) and disk cap (host_max_disk_size): the host
// statistics of the client nodes (norca.node.*), and the internals of the
// server (norca.server.*) and of its system bus (norca.bus.*). Every other
// metric is kept in the main store.
func HostMetric(name string) bool {
	return strings.HasPrefix(name, "norca.node.") ||
		strings.HasPrefix(name, "norca.server.") ||
		strings.HasPrefix(name, "norca.bus.")
}

// The custom objects and their operators (family 9), read from the state by
// every server.
const (
	// A node group (label group, the name of the NodeGroup object): the
	// replicas wanted (spec.replicas), ready (status.replicas), joining and
	// failed, the nodes being replaced and outdated in a rollout.
	MetricNodeGroupReplicas         = "norca.nodegroup.replicas"
	MetricNodeGroupReady            = "norca.nodegroup.ready"
	MetricNodeGroupJoining          = "norca.nodegroup.joining"
	MetricNodeGroupFailed           = "norca.nodegroup.failed"
	MetricNodeGroupRolloutReplacing = "norca.nodegroup.rollout_replacing"
	MetricNodeGroupRolloutOutdated  = "norca.nodegroup.rollout_outdated"
	// The capacity of the nodes of a node group (label group): its ready,
	// eligible nodes that name the group in their meta (norca.node_group),
	// and the allocated share of their CPU and memory, in percent. The
	// cluster gauges of the same names are by datacenter, node pool and
	// class, which several groups can share and which also count nodes no
	// group made; node scaling reads these for a group that has them. No
	// point for a group none of whose nodes is marked.
	MetricNodeGroupNodesReady      = "norca.nodegroup.nodes_ready"
	MetricNodeGroupCPUAllocated    = "norca.nodegroup.cpu_allocated"
	MetricNodeGroupMemoryAllocated = "norca.nodegroup.memory_allocated"
	// MetricNodeGroupCondition is 1 while a condition of the status of a
	// node group (labels group, type) is True, 0 otherwise.
	MetricNodeGroupCondition = "norca.nodegroup.condition"
	// MetricNodeGroupCertExpiresMinHours is the time in hours until the
	// earliest certificate expiry among the nodes of a node group (label
	// group) that are not down, from the node meta norca.cert_expires; 0 once
	// a certificate has expired. No point for a group without such nodes.
	MetricNodeGroupCertExpiresMinHours = "norca.nodegroup.cert_expires_min_hours"

	// A load balancer (labels ns, name): the healthy targets, and 1 while
	// its Ready condition is True.
	MetricLBTargets = "norca.lb.targets"
	MetricLBReady   = "norca.lb.ready"

	// A certificate (labels ns, name) the servers keep issued: 1 while its
	// Ready condition is True, and the hours until the end of the validity
	// of its current certificate (0 once it has expired; no point before
	// the first one is issued).
	MetricCertificateReady        = "norca.certificate.ready"
	MetricCertificateExpiresHours = "norca.certificate.expires_hours"

	// The custom objects of a kind (label kind, "group/Kind"), and those
	// whose Degraded condition is True.
	MetricObjectsCount    = "norca.objects.count"
	MetricObjectsDegraded = "norca.objects.degraded"

	// A CSI volume on a node (labels ns, volume, plugin, node), as its node
	// plugin reports it to NodeGetVolumeStats: bytes used, available and in
	// total, inodes used and free, and 1 while the plugin reports the volume
	// abnormal (plugins with the VOLUME_CONDITION capability).
	MetricVolumeUsedBytes      = "norca.volume.used_bytes"
	MetricVolumeAvailableBytes = "norca.volume.available_bytes"
	MetricVolumeCapacityBytes  = "norca.volume.capacity_bytes"
	MetricVolumeInodesUsed     = "norca.volume.inodes_used"
	MetricVolumeInodesFree     = "norca.volume.inodes_free"
	MetricVolumeAbnormal       = "norca.volume.abnormal"

	// The capacity of the storage of a CSI plugin (labels plugin, topology:
	// "" for the whole storage, else the sorted key=value segments), as a
	// controller with GET_CAPACITY reports it to the leader: bytes available,
	// and the largest and the smallest volume size when the plugin reports
	// them.
	MetricCSICapacityAvailable = "norca.csi.capacity_available_bytes"
	MetricCSIMaximumVolumeSize = "norca.csi.maximum_volume_size_bytes"
	MetricCSIMinimumVolumeSize = "norca.csi.minimum_volume_size_bytes"
)

// gaugeLabels are the labels of the gauge metrics, by metric.
var gaugeLabels = map[string][]string{
	MetricClusterCPUAllocated:    {"dc", "pool", "class"},
	MetricClusterCPUUsed:         {"dc", "pool", "class"},
	MetricClusterMemoryAllocated: {"dc", "pool", "class"},
	MetricClusterMemoryUsed:      {"dc", "pool", "class"},
	MetricClusterDiskAllocated:   {"dc", "pool", "class"},
	MetricClusterNodesReady:      {"dc", "pool", "class"},
	MetricClusterBlockedCPU:      {"dc", "pool"},
	MetricClusterBlockedMemory:   {"dc", "pool"},
	MetricClusterBlockedEvals:    {"dc", "pool"},

	MetricClusterBlockedAllocsExclusive: {"dc", "pool"},
	MetricClusterBlockedUnverifiable:    {"dc", "pool"},
	MetricAutopilotHealthy:              {},
	MetricAutopilotFailureTolerance:     {},
	MetricAutopilotVoters:               {},
	MetricAutopilotStandbysReady:        {},
	MetricAutopilotStandbyPromotions:    {},
	MetricAutopilotStandbyDemotions:     {},
	MetricClockNodesDiffering:           {},
	MetricClockNodeDifferenceMax:        {},
	MetricClockServersDiffering:         {},
	MetricClockServerDifferenceMax:      {},
	MetricQuotaCPUAllocated:             {"quota"},
	MetricQuotaCPUUsed:                  {"quota"},
	MetricQuotaMemoryAllocated:          {"quota"},
	MetricQuotaMemoryUsed:               {"quota"},
	MetricNodesDown:                     {"dc", "pool"},
	MetricNodesDisconnected:             {"dc", "pool"},
	MetricNodesDraining:                 {"dc", "pool"},
	MetricNodesIneligible:               {"dc", "pool"},

	MetricNodeCPUUsed:           {"node", "dc", "pool", "class"},
	MetricNodeCPUMHz:            {"node", "dc", "pool", "class"},
	MetricNodeMemoryUsedMB:      {"node", "dc", "pool", "class"},
	MetricNodeMemoryTotalMB:     {"node", "dc", "pool", "class"},
	MetricNodeDiskUsedMB:        {"node", "dc", "pool", "class"},
	MetricNodeDiskTotalMB:       {"node", "dc", "pool", "class"},
	MetricNodeInodesUsedPercent: {"node", "dc", "pool", "class"},

	MetricSchedBrokerReady:           {},
	MetricSchedBrokerUnacked:         {},
	MetricSchedBrokerPending:         {},
	MetricSchedBrokerWaiting:         {},
	MetricSchedBrokerDelayed:         {},
	MetricSchedPlanQueueDepth:        {},
	MetricSchedBlockedTotal:          {},
	MetricSchedBlockedEscaped:        {},
	MetricSchedBlockedQuotaLimit:     {},
	MetricSchedHeartbeatsActive:      {},
	MetricJobsPending:                {"ns"},
	MetricJobsRunning:                {"ns"},
	MetricJobsDead:                   {"ns"},
	MetricSecretsLeasesActive:        {},
	MetricSecretsExpiring:            {},
	MetricSecretsExpired:             {},
	MetricSecretsRotationDue:         {},
	MetricBackupLastSuccessAge:       {},
	MetricBackupSize:                 {"destination"},
	MetricBackupDuration:             {"destination"},
	MetricBackupTakenByObserver:      {},
	MetricSecurityCertificatesIssued: {},
	MetricSecurityAdmissionDenied:    {},
	MetricSecurityWebhookCalls:       {"webhook"},
	MetricSecurityWebhookErrors:      {"webhook"},
	MetricAutoscalerQueue:            {},
	MetricAutoscalerPolicies:         {},
	MetricAutoscalerSuspended:        {},
	MetricStoreDiskBytes:             {},
	MetricStoreSeries:                {},
	MetricStoreDroppedReports:        {},

	MetricServerRaftDBBytes:       {},
	MetricServerRaftLastContact:   {},
	MetricServerRaftCommitLag:     {},
	MetricServerRaftFSMPending:    {},
	MetricServerRaftTerm:          {},
	MetricServerRaftCommit:        {},
	MetricServerRaftAppendEntries: {"peer"},
	MetricServerRPCRequests:       {},
	MetricServerRPCErrors:         {},
	MetricBusJetStreamBytes:       {},
	MetricBusJetStreamMessages:    {},
	MetricBusRoutes:               {},

	MetricNodeGroupReplicas:            {"group"},
	MetricNodeGroupReady:               {"group"},
	MetricNodeGroupJoining:             {"group"},
	MetricNodeGroupFailed:              {"group"},
	MetricNodeGroupRolloutReplacing:    {"group"},
	MetricNodeGroupRolloutOutdated:     {"group"},
	MetricNodeGroupNodesReady:          {"group"},
	MetricNodeGroupCPUAllocated:        {"group"},
	MetricNodeGroupMemoryAllocated:     {"group"},
	MetricNodeGroupCondition:           {"group", "type"},
	MetricNodeGroupCertExpiresMinHours: {"group"},
	MetricLBTargets:                    {"ns", "name"},
	MetricLBReady:                      {"ns", "name"},
	MetricCertificateReady:             {"ns", "name"},
	MetricCertificateExpiresHours:      {"ns", "name"},
	MetricObjectsCount:                 {"kind"},
	MetricObjectsDegraded:              {"kind"},

	MetricVolumeUsedBytes:      {"ns", "volume", "plugin", "node"},
	MetricVolumeAvailableBytes: {"ns", "volume", "plugin", "node"},
	MetricVolumeCapacityBytes:  {"ns", "volume", "plugin", "node"},
	MetricVolumeInodesUsed:     {"ns", "volume", "plugin", "node"},
	MetricVolumeInodesFree:     {"ns", "volume", "plugin", "node"},
	MetricVolumeAbnormal:       {"ns", "volume", "plugin", "node"},

	MetricCSICapacityAvailable: {"plugin", "topology"},
	MetricCSIMaximumVolumeSize: {"plugin", "topology"},
	MetricCSIMinimumVolumeSize: {"plugin", "topology"},

	MetricScalingDesired:  scalingTargetLabels,
	MetricScalingRunning:  scalingTargetLabels,
	MetricScalingObserved: scalingTargetLabels,
	MetricScalingHeld:     append(slices.Clone(scalingTargetLabels), "reason"),
}

// scalingTargetLabels are the labels of the scaling metrics that count.
var scalingTargetLabels = []string{"ns", "job", "group", "policy", "kind", "name"}

// GaugeMetrics are the gauge metrics, sorted.
var GaugeMetrics = slices.Sorted(maps.Keys(gaugeLabels))

// GaugeLabels returns the labels of a gauge metric, false if it is none.
func GaugeLabels(metric string) ([]string, bool) {
	return gaugeLabelNames(metric)
}

// Gauge is one sampled value of a gauge metric.
type Gauge struct {
	Metric string
	Labels map[string]string
	Value  float64
}

// GaugeSeries identifies a series of a gauge metric.
type GaugeSeries struct {
	Metric string
	Labels map[string]string
}

// key is the identity of a gauge series: the metric and its labels in the
// order of gaugeLabels.
func gaugeKey(metric string, labels map[string]string) string {
	var b strings.Builder
	b.WriteString(metric)
	for _, name := range gaugeLabelsOf(metric) {
		b.WriteString("\x00")
		b.WriteString(labels[name])
	}
	return b.String()
}

// gaugeTSLabels are the tstorage labels of a gauge series.
func gaugeTSLabels(metric string, labels map[string]string) []tstorage.Label {
	out := make([]tstorage.Label, 0, len(gaugeLabelsOf(metric)))
	for _, name := range gaugeLabelsOf(metric) {
		out = append(out, tstorage.Label{Name: name, Value: labels[name]})
	}
	return out
}

// gaugeValue is the value of a gauge series in one sample interval: the
// weighted sum and the weight of the average, and the maximum.
type gaugeValue struct {
	sum, weight, max float64
}

// gaugeWindowLocked returns the pending values of the sample interval of ts
// and its start, nil when the interval is written already; s.mu is held.
func (s *Store) gaugeWindowLocked(ts int64) (map[string]gaugeValue, int64) {
	interval := int64(s.cfg.SampleInterval / time.Second)
	start := ts - ts%interval
	if start+interval <= s.written {
		return nil, 0
	}
	s.newest = max(s.newest, ts)
	pending := s.gaugePending[start]
	if pending == nil {
		pending = map[string]gaugeValue{}
		s.gaugePending[start] = pending
	}
	return pending, start
}

// gaugeSeriesLocked returns the key of the series of a gauge metric with the
// labels, adds the series if it is new, and notes a point in the window that
// starts at start; false for an unknown metric or a new series that does not
// fit into its share (see admitGaugeLocked).
// s.mu is held.
func (s *Store) gaugeSeriesLocked(metric string, labels map[string]string, start int64) (string, bool) {
	names, ok := gaugeLabelNames(metric)
	if !ok {
		return "", false
	}
	key := gaugeKey(metric, labels)
	if _, ok := s.gauges[key]; !ok {
		ofJobs := s.ofJobsLocked(metric, labels)
		if !s.admitGaugeLocked(metric, labels, ofJobs) {
			return "", false
		}
		own := make(map[string]string, len(names))
		for _, name := range names {
			own[name] = labels[name]
		}
		s.addGaugeLocked(key, GaugeSeries{Metric: metric, Labels: own}, ofJobs)
		s.seriesDirty = true
	}
	s.gaugeLast[key] = max(s.gaugeLast[key], start)
	return key, true
}

// RecordGauges stores values sampled by the server at the time at: the last
// value of an interval counts. Unknown metrics are ignored; new series
// beyond their share are left out.
func (s *Store) RecordGauges(at time.Time, gauges []Gauge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, start := s.gaugeWindowLocked(at.Unix())
	if pending == nil {
		return
	}
	for _, g := range gauges {
		if key, ok := s.gaugeSeriesLocked(g.Metric, g.Labels, start); ok {
			pending[key] = gaugeValue{sum: g.Value, weight: 1, max: g.Value}
		}
	}
}

// RecordNodeHost adds the usage of a node from a usage report published at
// the time at to the window of its sample interval: the measurements of the
// reports of an interval are averaged, and the largest one is the maximum.
// labels are those of the node metrics (node, dc, pool, class). A value the
// client does not know (a total of zero) is left out.
func (s *Store) RecordNodeHost(labels map[string]string, host *structs.NodeHostUsage, at time.Time) {
	if host == nil || host.Samples <= 0 || labels["node"] == "" {
		return
	}
	type value struct {
		metric string
		v      structs.TaskGroupUsageValue
	}
	total := func(v float64) structs.TaskGroupUsageValue { return structs.TaskGroupUsageValue{Avg: v, Max: v} }
	values := []value{{MetricNodeCPUUsed, host.CPUPercent}}
	if host.CPUTotalMHz > 0 {
		values = append(values, value{MetricNodeCPUMHz, host.CPUMHz})
	}
	if host.MemoryTotalMB > 0 {
		values = append(values,
			value{MetricNodeMemoryUsedMB, host.MemoryUsedMB},
			value{MetricNodeMemoryTotalMB, total(host.MemoryTotalMB)})
	}
	if host.DiskTotalMB > 0 {
		values = append(values,
			value{MetricNodeDiskUsedMB, host.DiskUsedMB},
			value{MetricNodeDiskTotalMB, total(host.DiskTotalMB)},
			value{MetricNodeInodesUsedPercent, host.InodesUsedPercent})
	}
	ts := at.Unix()
	weight := float64(min(host.Samples, MaxAppSamples))

	s.mu.Lock()
	defer s.mu.Unlock()
	// Like the task groups: a report more than a partition older than the
	// newest is not stored.
	if ts < s.newest-int64(s.cfg.PartitionDuration/time.Second) {
		return
	}
	pending, start := s.gaugeWindowLocked(ts)
	if pending == nil {
		return
	}
	for _, v := range values {
		// The numbers are what a client says. One that is not finite could not
		// be read by anybody.
		if !v.v.IsUsage() || math.IsInf(v.v.Avg*weight, 0) {
			continue
		}
		key, ok := s.gaugeSeriesLocked(v.metric, labels, start)
		if !ok {
			continue
		}
		cur := pending[key]
		if math.IsInf(cur.sum+v.v.Avg*weight, 0) {
			continue
		}
		if cur.weight == 0 || v.v.Max > cur.max {
			cur.max = v.v.Max
		}
		cur.sum += v.v.Avg * weight
		cur.weight += weight
		pending[key] = cur
	}
}

// gaugeRowsLocked returns the rows of the gauge windows that ended by limit
// and drops them; s.mu is held.
func (s *Store) gaugeRowsLocked(limit, interval int64) []tstorage.Row {
	var rows []tstorage.Row
	for start, values := range s.gaugePending {
		if start+interval > limit {
			continue
		}
		for key, v := range values {
			series, ok := s.gauges[key]
			if !ok || v.weight <= 0 {
				continue
			}
			labels := gaugeTSLabels(series.Metric, series.Labels)
			if SingleValueGauge(series.Metric) {
				rows = append(rows, tstorage.Row{Metric: series.Metric, Labels: labels, DataPoint: tstorage.DataPoint{Timestamp: start, Value: v.sum / v.weight}})
				continue
			}
			rows = append(rows,
				tstorage.Row{Metric: series.Metric + ".avg", Labels: labels, DataPoint: tstorage.DataPoint{Timestamp: start, Value: v.sum / v.weight}},
				tstorage.Row{Metric: series.Metric + ".max", Labels: labels, DataPoint: tstorage.DataPoint{Timestamp: start, Value: v.max}})
		}
		delete(s.gaugePending, start)
	}
	return rows
}

// Gauges returns the gauge series, sorted by metric and labels.
func (s *Store) Gauges() []GaugeSeries {
	s.mu.Lock()
	keys := slices.Sorted(maps.Keys(s.gauges))
	out := make([]GaugeSeries, 0, len(keys))
	for _, k := range keys {
		out = append(out, s.gauges[k])
	}
	s.mu.Unlock()
	return out
}

// QueryGauge returns the points of a gauge series like Query.
func (s *Store) QueryGauge(metric string, labels map[string]string, from, to time.Time, maxPoints int) ([]Point, time.Duration, error) {
	if _, ok := gaugeLabelNames(metric); !ok {
		return nil, 0, errUnknownMetric(metric)
	}
	return s.query(metric, gaugeTSLabels(metric, labels), false, SingleValueGauge(metric), from, to, maxPoints)
}

// GaugeIntervals returns the stored interval averages of a gauge series between from
// and to, by the start of the interval in Unix seconds. Unlike the steps of QueryGauge
// they are the same moments for every series, whatever from is.
func (s *Store) GaugeIntervals(metric string, labels map[string]string, from, to time.Time) (map[int64]float64, error) {
	if _, ok := gaugeLabelNames(metric); !ok {
		return nil, errUnknownMetric(metric)
	}
	if !from.Before(to) {
		return nil, errors.New("from must be before to")
	}
	name := metric + ".avg"
	if SingleValueGauge(metric) {
		name = metric
	}
	points, err := s.selectPoints(name, gaugeTSLabels(metric, labels), from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	out := make(map[int64]float64, len(points))
	for _, p := range points {
		out[p.Timestamp] = p.Value
	}
	return out, nil
}

// SummarizeGauge returns the summary of a gauge series between from and to from
// the stored points: each interval counts once, whatever the length of the range
// is. QueryGauge gives at most MaxPoints steps, which hold different numbers of
// intervals in a long range.
func (s *Store) SummarizeGauge(metric string, labels map[string]string, from, to time.Time) (*Summary, error) {
	if _, ok := gaugeLabelNames(metric); !ok {
		return nil, errUnknownMetric(metric)
	}
	if !from.Before(to) {
		return nil, errors.New("from must be before to")
	}
	tsLabels := gaugeTSLabels(metric, labels)
	avgName, maxName := metric+".avg", metric+".max"
	if SingleValueGauge(metric) {
		avgName, maxName = metric, metric
	}
	avg, err := s.selectPoints(avgName, tsLabels, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	mx, err := s.selectPoints(maxName, tsLabels, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	return summaryOf(avg, mx), nil
}

// ObjectReportedPrefix starts the metric name of a value an operator reported
// for a custom object. Unlike the gauges above the name carries the name of
// the value after the prefix; the labels are the namespace of the object
// ("" for a cluster-scoped kind), its kind ("group/Kind") and its name. Like
// the other gauges it is stored as the two series .avg and .max.
const ObjectReportedPrefix = "norca.object.reported."

// objectReportedLabels are the labels of the reported values of an object.
var objectReportedLabels = []string{"ns", "kind", "name"}

// ObjectReportedMetric returns the metric name of a value reported for an
// object.
func ObjectReportedMetric(name string) string {
	return ObjectReportedPrefix + name
}

// isObjectReported reports whether metric is the reported value of an object
// with a valid value name.
func isObjectReported(metric string) bool {
	name, ok := strings.CutPrefix(metric, ObjectReportedPrefix)
	return ok && structs.ValidAppMetricName(name)
}

// gaugeLabelNames returns the labels of a gauge metric in their order: those
// of its entry, or those of a value reported for an object.
func gaugeLabelNames(metric string) ([]string, bool) {
	if labels, ok := gaugeLabels[metric]; ok {
		return labels, true
	}
	if isObjectReported(metric) {
		return objectReportedLabels, true
	}
	return nil, false
}

// objectReportedLocked adds the values reported for an object to the window
// of the sample interval of at, as gauge series: the values of the same name
// in one interval are averaged and their maximum kept. A new name at the cap
// of the object takes the place of a name the object stopped reporting
// (evictStaleObjectNameLocked). A name that is not valid, a value that is not
// a number, a name beyond the cap of the object and a series beyond
// max_series are left out; s.mu is held.
func (s *Store) objectReportedLocked(msg *structs.ReportedMetrics, at time.Time) {
	kindRef, name, err := structs.ParseObjectTarget(msg.Target.Object)
	if err != nil || len(msg.Values) == 0 {
		return
	}
	ts := at.Unix()
	if ts < s.newest-int64(s.cfg.PartitionDuration/time.Second) {
		s.droppedReports.Add(1)
		return
	}
	pending, start := s.gaugeWindowLocked(ts)
	if pending == nil {
		s.droppedReports.Add(1)
		return
	}
	labels := map[string]string{"ns": msg.Namespace, "kind": kindRef, "name": name}
	for _, value := range slices.Sorted(maps.Keys(msg.Values)) {
		v := msg.Values[value]
		if !structs.ValidAppMetricName(value) || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		metric := ObjectReportedMetric(value)
		// A value that would make the sum of its window not finite is left
		// out, as for the values of a group.
		if g, ok := pending[gaugeKey(metric, labels)]; ok && math.IsInf(g.sum+v, 0) {
			continue
		}
		if _, known := s.gauges[gaugeKey(metric, labels)]; !known && len(s.objectNames[objectKeyOf(labels)]) >= structs.MaxAppMetricsPerGroup {
			if !s.evictStaleObjectNameLocked(objectKeyOf(labels)) {
				s.droppedNames.Add(1)
				continue
			}
		}
		key, ok := s.gaugeSeriesLocked(metric, labels, start)
		if !ok {
			continue
		}
		g := pending[key]
		if g.weight == 0 {
			g.max = v
		}
		g.sum += v
		g.weight++
		g.max = max(g.max, v)
		pending[key] = g
		s.noteReportedLocked(reportedLastKey{object: objectKeyOf(labels), name: value}, msg)
	}
}

// gaugeLabelsOf is gaugeLabelNames for a metric known to be a gauge.
func gaugeLabelsOf(metric string) []string {
	labels, _ := gaugeLabelNames(metric)
	return labels
}

// ObjectWindow is the values reported for custom objects in one sample
// interval, by object and name.
type ObjectWindow struct {
	Start  time.Time
	Values map[ObjectKey]map[string]structs.TaskGroupUsageValue

	// Last are, by object and name of Values, when the newest report of the
	// value the store took was taken and the time to live it asked for, like
	// UsageWindow.ReportedLast.
	Last map[ObjectKey]map[string]ReportedLast
}

// ObjectReportedSince returns the values reported for objects since from, by
// sample interval: the windows not written yet and the stored points. It
// seeds the built-in autoscaler of a new leader.
func (s *Store) ObjectReportedSince(from time.Time) ([]ObjectWindow, error) {
	found := map[int64]map[ObjectKey]map[string]structs.TaskGroupUsageValue{}
	set := func(start int64, series GaugeSeries, set func(*structs.TaskGroupUsageValue)) {
		name, _ := strings.CutPrefix(series.Metric, ObjectReportedPrefix)
		key := objectKeyOf(series.Labels)
		objects := found[start]
		if objects == nil {
			objects = map[ObjectKey]map[string]structs.TaskGroupUsageValue{}
			found[start] = objects
		}
		values := objects[key]
		if values == nil {
			values = map[string]structs.TaskGroupUsageValue{}
			objects[key] = values
		}
		v := values[name]
		set(&v)
		values[name] = v
	}

	// The windows not written yet.
	var stored []GaugeSeries
	s.mu.Lock()
	for start, values := range s.gaugePending {
		if start < from.Unix() {
			continue
		}
		for key, v := range values {
			series, ok := s.gauges[key]
			if !ok || v.weight <= 0 || !isObjectReported(series.Metric) {
				continue
			}
			avg, mx := v.sum/v.weight, v.max
			set(start, series, func(t *structs.TaskGroupUsageValue) { t.Avg, t.Max = avg, mx })
		}
	}
	for _, series := range s.gauges {
		if isObjectReported(series.Metric) {
			stored = append(stored, series)
		}
	}
	s.mu.Unlock()

	end := time.Now().Add(s.cfg.SampleInterval).Unix()
	for _, series := range stored {
		labels := gaugeTSLabels(series.Metric, series.Labels)
		avg, err := s.selectPoints(series.Metric+".avg", labels, from.Unix(), end)
		if err != nil {
			return nil, err
		}
		mx, err := s.selectPoints(series.Metric+".max", labels, from.Unix(), end)
		if err != nil {
			return nil, err
		}
		for _, p := range avg {
			set(p.Timestamp, series, func(t *structs.TaskGroupUsageValue) { t.Avg = p.Value })
		}
		for _, p := range mx {
			set(p.Timestamp, series, func(t *structs.TaskGroupUsageValue) { t.Max = p.Value })
		}
	}

	out := make([]ObjectWindow, 0, len(found))
	s.mu.Lock()
	for start, values := range found {
		var last map[ObjectKey]map[string]ReportedLast
		for key, names := range values {
			if l := s.reportedLastLocked(reportedLastKey{object: key}, names); l != nil {
				if last == nil {
					last = map[ObjectKey]map[string]ReportedLast{}
				}
				last[key] = l
			}
		}
		out = append(out, ObjectWindow{Start: time.Unix(start, 0), Values: values, Last: last})
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b ObjectWindow) int { return a.Start.Compare(b.Start) })
	return out, nil
}

// objectKeyOf returns the object the labels of a series of reported values
// name.
func objectKeyOf(labels map[string]string) ObjectKey {
	return ObjectKey{Namespace: labels["ns"], Kind: labels["kind"], Name: labels["name"]}
}

// indexObjectNameLocked adds the series of key, g, to the series of its object
// (add) or removes it, when it is a series of a reported value of an object;
// s.mu is held.
func (s *Store) indexObjectNameLocked(key string, g GaugeSeries, add bool) {
	if !isObjectReported(g.Metric) {
		return
	}
	object := objectKeyOf(g.Labels)
	if !add {
		delete(s.objectNames[object], key)
		if len(s.objectNames[object]) == 0 {
			delete(s.objectNames, object)
		}
		return
	}
	if s.objectNames == nil {
		s.objectNames = map[ObjectKey]map[string]struct{}{}
	}
	if s.objectNames[object] == nil {
		s.objectNames[object] = map[string]struct{}{}
	}
	s.objectNames[object][key] = struct{}{}
}

// evictStaleObjectNameLocked frees the place of the reported value the object
// no longer reports, by the rule of a task group's names (staleNameLocked). It
// returns whether a place was freed; s.mu is held. The series leaves the count
// as forget would, and its points stay until their partition expires. A series
// whose newest window is not known is kept, as forget keeps it.
func (s *Store) evictStaleObjectNameLocked(object ObjectKey) bool {
	names := func(yield func(string, int64) bool) {
		for key := range s.objectNames[object] {
			last, ok := s.gaugeLast[key]
			if !ok {
				continue
			}
			if !yield(key, last) {
				return
			}
		}
	}
	key, ok := s.staleNameLocked(names)
	if !ok {
		return false
	}
	s.dropGaugeLocked(key)
	s.seriesDirty = true
	return true
}
