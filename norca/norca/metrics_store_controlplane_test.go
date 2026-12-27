// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// gaugeValues maps the gauges by metric and label values ("metric/v1/v2",
// the labels in the order of the metric).
func gaugeValues(gauges []metricsstore.Gauge) map[string]float64 {
	out := map[string]float64{}
	for _, g := range gauges {
		key := g.Metric
		names, _ := metricsstore.GaugeLabels(g.Metric)
		for _, name := range names {
			key += "/" + g.Labels[name]
		}
		out[key] = g.Value
	}
	return out
}

// TestMetricsStore_ControlPlaneGauges checks the gauges of the scheduler and
// the control plane from the values a server read: the leader's own values
// on the leader only, the counters as their increase per sample.
func TestMetricsStore_ControlPlaneGauges(t *testing.T) {
	ci.Parallel(t)

	values := controlPlaneValues{
		leader: true,
		broker: &BrokerStats{TotalReady: 3, TotalUnacked: 2, TotalPending: 1, TotalWaiting: 4,
			DelayedEvals: map[string]*structs.Evaluation{"a": {}, "b": {}}},
		planQueueDepth: 5,
		blocked:        &BlockedStats{TotalBlocked: 6, TotalEscaped: 1, TotalQuotaLimit: 2},
		heartbeats:     7,
		clocks:         clockGauges{nodesDiffering: 4, nodeMax: 90 * time.Second, serversDiffering: 1, serverMax: 1500 * time.Millisecond},
		leasesActive:   8,
		secretsExpire:  2,
		secretsExpired: 1,
		rotationDue:    3,
		autoscaler:     autoscaler.Stats{Running: true, Queue: 1, Policies: 9, Suspended: 2},

		certificatesIssued: 10,
		admissionDenied:    4,
		backupsByObserver:  2,
		webhooks:           map[string][2]uint64{"policy": {20, 3}},
		store:              &metricsstore.Status{DiskBytes: 4096, Series: 120, DroppedReports: 5},
	}
	var counters counterSampler
	got := gaugeValues(controlPlaneGauges(values, &counters))
	must.Eq(t, map[string]float64{
		metricsstore.MetricSchedBrokerReady:                  3,
		metricsstore.MetricSchedBrokerUnacked:                2,
		metricsstore.MetricSchedBrokerPending:                1,
		metricsstore.MetricSchedBrokerWaiting:                4,
		metricsstore.MetricSchedBrokerDelayed:                2,
		metricsstore.MetricSchedPlanQueueDepth:               5,
		metricsstore.MetricSchedBlockedTotal:                 6,
		metricsstore.MetricSchedBlockedEscaped:               1,
		metricsstore.MetricSchedBlockedQuotaLimit:            2,
		metricsstore.MetricSchedHeartbeatsActive:             7,
		metricsstore.MetricClockNodesDiffering:               4,
		metricsstore.MetricClockNodeDifferenceMax:            90,
		metricsstore.MetricClockServersDiffering:             1,
		metricsstore.MetricClockServerDifferenceMax:          1.5,
		metricsstore.MetricSecretsLeasesActive:               8,
		metricsstore.MetricSecretsExpiring:                   2,
		metricsstore.MetricSecretsExpired:                    1,
		metricsstore.MetricSecretsRotationDue:                3,
		metricsstore.MetricAutoscalerQueue:                   1,
		metricsstore.MetricAutoscalerPolicies:                9,
		metricsstore.MetricAutoscalerSuspended:               2,
		metricsstore.MetricSecurityCertificatesIssued:        10,
		metricsstore.MetricSecurityAdmissionDenied:           4,
		metricsstore.MetricBackupTakenByObserver:             2,
		metricsstore.MetricSecurityWebhookCalls + "/policy":  20,
		metricsstore.MetricSecurityWebhookErrors + "/policy": 3,
		metricsstore.MetricStoreDiskBytes:                    4096,
		metricsstore.MetricStoreSeries:                       120,
		metricsstore.MetricStoreDroppedReports:               5,
	}, got)

	// The next sample has the increase of the counters since the last one.
	values.certificatesIssued = 13
	values.backupsByObserver = 3
	values.webhooks = map[string][2]uint64{"policy": {21, 3}}
	values.store = &metricsstore.Status{DiskBytes: 8192, Series: 122, DroppedReports: 5}
	got = gaugeValues(controlPlaneGauges(values, &counters))
	must.Eq(t, 3.0, got[metricsstore.MetricSecurityCertificatesIssued])
	must.Eq(t, 0.0, got[metricsstore.MetricSecurityAdmissionDenied])
	must.Eq(t, 1.0, got[metricsstore.MetricBackupTakenByObserver])
	must.Eq(t, 1.0, got[metricsstore.MetricSecurityWebhookCalls+"/policy"])
	must.Eq(t, 0.0, got[metricsstore.MetricSecurityWebhookErrors+"/policy"])
	must.Eq(t, 0.0, got[metricsstore.MetricStoreDroppedReports])
	must.Eq(t, 8192.0, got[metricsstore.MetricStoreDiskBytes])

	// A follower has its counters and its store, nothing of the leader; a
	// stopped autoscaler has no series.
	values.leader = false
	got = gaugeValues(controlPlaneGauges(values, &counters))
	for metric := range got {
		must.False(t, strings.HasPrefix(metric, "norca.sched.") || strings.HasPrefix(metric, "norca.secrets.") ||
			strings.HasPrefix(metric, "norca.autoscaler."), must.Sprint(metric))
	}
	must.MapContainsKey(t, got, metricsstore.MetricSecurityCertificatesIssued)
	must.MapContainsKey(t, got, metricsstore.MetricStoreSeries)
	values.leader = true
	values.autoscaler = autoscaler.Stats{}
	got = gaugeValues(controlPlaneGauges(values, &counters))
	must.MapNotContainsKey(t, got, metricsstore.MetricAutoscalerPolicies)
	must.MapContainsKey(t, got, metricsstore.MetricSchedBrokerReady)

	// A counter that went back (created again) counts from zero.
	must.Eq(t, 2.0, counters.increase("c", 2))
	must.Eq(t, 1.0, counters.increase("c", 1))
}

// TestMetricsStore_JobAndBackupGauges checks the jobs of every namespace by
// status and the gauges of the newest usable backup.
func TestMetricsStore_JobAndBackupGauges(t *testing.T) {
	ci.Parallel(t)
	st := state.TestStateStore(t)

	must.NoError(t, st.UpsertNamespaces(900, []*structs.Namespace{{Name: "team"}, {Name: "empty"}}))
	// The state sets the status: a periodic job runs until it is stopped.
	for i, stop := range []bool{false, false, true} {
		job := mock.PeriodicJob()
		job.Namespace = "team"
		job.Stop = stop
		must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, uint64(1000+i), nil, job))
	}

	snap, err := st.Snapshot()
	must.NoError(t, err)
	gauges, err := jobStatusGauges(snap)
	must.NoError(t, err)
	got := gaugeValues(gauges)
	must.Eq(t, 2.0, got[metricsstore.MetricJobsRunning+"/team"])
	must.Eq(t, 1.0, got[metricsstore.MetricJobsDead+"/team"])
	must.Eq(t, 0.0, got[metricsstore.MetricJobsPending+"/team"])
	must.MapContainsKey(t, got, metricsstore.MetricJobsRunning+"/empty")
	must.Eq(t, 0.0, got[metricsstore.MetricJobsRunning+"/empty"])

	// No usable backup: no series.
	now := time.Now()
	gauges, err = backupGauges(snap, now)
	must.NoError(t, err)
	must.SliceEmpty(t, gauges)

	verified := func(name string, size int64, took time.Duration) *structs.BackupDestinationStatus {
		return &structs.BackupDestinationStatus{Name: name, Status: structs.BackupDestinationStatusVerified, Duration: took,
			Objects: map[string]*structs.BackupObject{structs.BackupObjectState: {Size: size}}}
	}
	must.NoError(t, st.UpsertBackups(structs.MsgTypeTestSetup, 1200, []*structs.BackupRecord{
		{ID: "old", Status: structs.BackupStatusComplete, CompletedAt: now.Add(-2 * time.Hour),
			Destinations: []*structs.BackupDestinationStatus{verified("s3", 100, time.Second)}},
		{ID: "new", Status: structs.BackupStatusPartial, CompletedAt: now.Add(-time.Hour),
			Destinations: []*structs.BackupDestinationStatus{
				verified("s3", 2048, 3*time.Second),
				{Name: "local", Status: structs.BackupDestinationStatusFailed},
			}},
		{ID: "failed", Status: structs.BackupStatusFailed, CompletedAt: now},
	}))
	snap, err = st.Snapshot()
	must.NoError(t, err)
	gauges, err = backupGauges(snap, now)
	must.NoError(t, err)
	must.Eq(t, map[string]float64{
		metricsstore.MetricBackupLastSuccessAge:   3600,
		metricsstore.MetricBackupSize + "/s3":     2048,
		metricsstore.MetricBackupDuration + "/s3": 3,
	}, gaugeValues(gauges))
}

// TestMetricsStore_ObjectGauges checks the object counts by kind, the node
// groups and the load balancers.
func TestMetricsStore_ObjectGauges(t *testing.T) {
	ci.Parallel(t)
	st := state.TestStateStore(t)

	for i, kind := range []*structs.ObjectKind{
		{Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Schema: `{"type":"object"}`},
		{Group: "norca.io", Kind: "LoadBalancer", Schema: `{"type":"object"}`, Namespaced: true},
		{Group: "db.example.com", Kind: "Cluster", Schema: `{"type":"object"}`, Namespaced: true},
	} {
		must.NoError(t, st.UpsertObjectKind(structs.MsgTypeTestSetup, uint64(1000+i), kind))
	}
	conditions := func(pairs ...string) []any {
		var out []any
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, map[string]any{"type": pairs[i], "status": pairs[i+1]})
		}
		return out
	}
	for i, obj := range []*structs.CustomObject{
		{Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "workers",
			Spec: map[string]any{"replicas": float64(4)},
			Status: map[string]any{"replicas": float64(3), "joining": int64(1), "failed": 0,
				"rollout":    map[string]any{"replacing": []any{map[string]any{"node": "n1"}}, "outdated": []any{"n1", "n2"}},
				"conditions": conditions("RollBlocked", "True", "ProviderAvailable", "False")}},
		{Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "new"},
		{Group: "norca.io", Kind: "LoadBalancer", Namespace: "default", Name: "web",
			Status: map[string]any{"targets": []any{"10.0.0.1:80", "10.0.0.2:80"}, "conditions": conditions("Ready", "True")}},
		{Group: "db.example.com", Kind: "Cluster", Namespace: "default", Name: "a",
			Status: map[string]any{"conditions": conditions("Degraded", "True")}},
		{Group: "db.example.com", Kind: "Cluster", Namespace: "default", Name: "b"},
	} {
		obj.ID = obj.Name
		must.NoError(t, st.UpsertCustomObject(structs.MsgTypeTestSetup, uint64(1100+i), obj, 0))
	}

	snap, err := st.Snapshot()
	must.NoError(t, err)
	gauges, err := objectGauges(snap)
	must.NoError(t, err)
	must.Eq(t, map[string]float64{
		metricsstore.MetricObjectsCount + "/norca.io/NodeGroup":              2,
		metricsstore.MetricObjectsDegraded + "/norca.io/NodeGroup":           0,
		metricsstore.MetricObjectsCount + "/norca.io/LoadBalancer":           1,
		metricsstore.MetricObjectsDegraded + "/norca.io/LoadBalancer":        0,
		metricsstore.MetricObjectsCount + "/db.example.com/Cluster":          2,
		metricsstore.MetricObjectsDegraded + "/db.example.com/Cluster":       1,
		metricsstore.MetricNodeGroupReplicas + "/workers":                    4,
		metricsstore.MetricNodeGroupReady + "/workers":                       3,
		metricsstore.MetricNodeGroupJoining + "/workers":                     1,
		metricsstore.MetricNodeGroupFailed + "/workers":                      0,
		metricsstore.MetricNodeGroupRolloutReplacing + "/workers":            1,
		metricsstore.MetricNodeGroupRolloutOutdated + "/workers":             2,
		metricsstore.MetricNodeGroupCondition + "/workers/RollBlocked":       1,
		metricsstore.MetricNodeGroupCondition + "/workers/ProviderAvailable": 0,
		metricsstore.MetricNodeGroupReady + "/new":                           0,
		metricsstore.MetricNodeGroupJoining + "/new":                         0,
		metricsstore.MetricNodeGroupFailed + "/new":                          0,
		metricsstore.MetricNodeGroupRolloutReplacing + "/new":                0,
		metricsstore.MetricNodeGroupRolloutOutdated + "/new":                 0,
		metricsstore.MetricLBTargets + "/default/web":                        2,
		metricsstore.MetricLBReady + "/default/web":                          1,
	}, gaugeValues(gauges))
}

// TestMetricsStore_NodeGroupCertGauges checks the hours until the earliest
// node certificate expiry of every node group: the earliest of the nodes
// that are not down, 0 once expired, and no point for a group without such
// nodes or for a group that is not in the state.
func TestMetricsStore_NodeGroupCertGauges(t *testing.T) {
	ci.Parallel(t)
	st := state.TestStateStore(t)
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)

	must.NoError(t, st.UpsertObjectKind(structs.MsgTypeTestSetup, 1000,
		&structs.ObjectKind{Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Schema: `{"type":"object"}`}))
	snap, err := st.Snapshot()
	must.NoError(t, err)
	gauges, err := nodeGroupCertGauges(snap, now)
	must.NoError(t, err)
	must.SliceEmpty(t, gauges)

	for i, name := range []string{"workers", "expired", "joined", "empty"} {
		obj := &structs.CustomObject{Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: name, ID: name}
		must.NoError(t, st.UpsertCustomObject(structs.MsgTypeTestSetup, uint64(1100+i), obj, 0))
	}
	for i, n := range []struct {
		group, expires, status string
	}{
		{"workers", now.Add(30 * time.Hour).Format(time.RFC3339), structs.NodeStatusReady},
		{"workers", now.Add(12 * time.Hour).Format(time.RFC3339), structs.NodeStatusReady},
		// A down node and an unreadable expiry do not count.
		{"workers", now.Add(time.Hour).Format(time.RFC3339), structs.NodeStatusDown},
		{"workers", "soon", structs.NodeStatusReady},
		{"expired", now.Add(-2 * time.Hour).Format(time.RFC3339), structs.NodeStatusReady},
		{"expired", now.Add(5 * time.Hour).Format(time.RFC3339), structs.NodeStatusDisconnected},
		// A node with a certificate it renews itself has no expiry.
		{"joined", "", structs.NodeStatusReady},
		// A group that is not in the state gets no series.
		{"unknown", now.Add(time.Hour).Format(time.RFC3339), structs.NodeStatusReady},
	} {
		node := mock.Node()
		node.Status = n.status
		node.Meta[structs.NodeMetaNodeGroup] = n.group
		if n.expires != "" {
			node.Meta[structs.NodeMetaCertExpires] = n.expires
		}
		must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, uint64(1200+i), node))
	}

	snap, err = st.Snapshot()
	must.NoError(t, err)
	gauges, err = nodeGroupCertGauges(snap, now)
	must.NoError(t, err)
	must.Eq(t, map[string]float64{
		metricsstore.MetricNodeGroupCertExpiresMinHours + "/workers": 12,
		metricsstore.MetricNodeGroupCertExpiresMinHours + "/expired": 0,
	}, gaugeValues(gauges))
}

// TestMetricsStore_CertificateGauges checks the gauges of a certificate.
func TestMetricsStore_CertificateGauges(t *testing.T) {
	ci.Parallel(t)

	now := time.Unix(1_800_000_000, 0).UTC()
	object := func(name string, status map[string]any) *structs.CustomObject {
		return &structs.CustomObject{Group: structs.OperatorsGroup, Kind: structs.CertificateKind,
			Namespace: "team", Name: name, Status: status}
	}
	ready := map[string]any{"type": "Ready", "status": "True"}
	var gauges []metricsstore.Gauge
	for _, obj := range []*structs.CustomObject{
		object("issued", map[string]any{"notAfter": now.Add(36 * time.Hour).Format(time.RFC3339), "conditions": []any{ready}}),
		object("expired", map[string]any{"notAfter": now.Add(-time.Hour).Format(time.RFC3339)}),
		object("waiting", nil),
	} {
		gauges = append(gauges, certificateGauges(obj, objectConditions(obj.Status), now)...)
	}
	must.Eq(t, map[string]float64{
		metricsstore.MetricCertificateReady + "/team/issued":         1,
		metricsstore.MetricCertificateExpiresHours + "/team/issued":  36,
		metricsstore.MetricCertificateReady + "/team/expired":        0,
		metricsstore.MetricCertificateExpiresHours + "/team/expired": 0,
		metricsstore.MetricCertificateReady + "/team/waiting":        0,
	}, gaugeValues(gauges))
}

// TestMetricsStore_ControlPlaneACL checks the ACL of the series of the
// scheduler, the control plane and the objects.
func TestMetricsStore_ControlPlaneACL(t *testing.T) {
	ci.Parallel(t)

	aclFor := func(rules string) *acl.ACL {
		p, err := acl.Parse(rules)
		must.NoError(t, err)
		a, err := acl.NewACL(false, []*acl.Policy{p})
		must.NoError(t, err)
		return a
	}
	operator := aclFor(`operator { policy = "read" }`)
	nodes := aclFor(`node { policy = "read" }`)
	jobs := aclFor(`namespace "team" { policy = "read" }`)
	backups := aclFor(`backup { policy = "read" }`)
	objects := aclFor(`
namespace "*" { object "norca.io/NodeGroup" { policy = "read" } }
namespace "web" { object "norca.io/LoadBalancer" { policy = "read" } }`)
	certificates := aclFor(`namespace "team" { object "norca.io/Certificate" { policy = "read" } }`)

	for _, tc := range []struct {
		metric string
		labels map[string]string
		allow  []*acl.ACL
	}{
		{metricsstore.MetricSchedBrokerReady, nil, []*acl.ACL{operator}},
		{metricsstore.MetricSecretsExpired, nil, []*acl.ACL{operator}},
		{metricsstore.MetricSecurityAdmissionDenied, nil, []*acl.ACL{operator}},
		{metricsstore.MetricAutoscalerQueue, nil, []*acl.ACL{operator}},
		{metricsstore.MetricStoreSeries, nil, []*acl.ACL{operator}},
		{metricsstore.MetricServerRaftDBBytes, nil, []*acl.ACL{operator}},
		{metricsstore.MetricServerRaftCommitLag, nil, []*acl.ACL{operator}},
		{metricsstore.MetricServerRaftCommit, nil, []*acl.ACL{operator}},
		{metricsstore.MetricServerRaftAppendEntries, map[string]string{"peer": "server-2"}, []*acl.ACL{operator}},
		{metricsstore.MetricServerRPCRequests, nil, []*acl.ACL{operator}},
		{metricsstore.MetricServerRPCErrors, nil, []*acl.ACL{operator}},
		{metricsstore.MetricNodeGroupCertExpiresMinHours, map[string]string{"group": "g"}, []*acl.ACL{objects}},
		{metricsstore.MetricCertificateReady, map[string]string{"ns": "team", "name": "web-tls"}, []*acl.ACL{certificates}},
		{metricsstore.MetricCertificateExpiresHours, map[string]string{"ns": "other", "name": "web-tls"}, nil},
		{metricsstore.MetricClockNodesDiffering, nil, []*acl.ACL{nodes}},
		{metricsstore.MetricClockServersDiffering, nil, []*acl.ACL{operator}},
		{metricsstore.MetricClockServerDifferenceMax, nil, []*acl.ACL{operator}},
		{metricsstore.MetricBusJetStreamBytes, nil, []*acl.ACL{operator}},
		{metricsstore.MetricBusRoutes, nil, []*acl.ACL{operator}},
		{metricsstore.MetricObjectsCount, map[string]string{"kind": "norca.io/NodeGroup"}, []*acl.ACL{operator}},
		{metricsstore.MetricJobsRunning, map[string]string{"ns": "team"}, []*acl.ACL{jobs}},
		{metricsstore.MetricJobsRunning, map[string]string{"ns": "other"}, nil},
		{metricsstore.MetricBackupSize, map[string]string{"destination": "s3"}, []*acl.ACL{backups}},
		{metricsstore.MetricNodeGroupCondition, map[string]string{"group": "g", "type": "RollBlocked"}, []*acl.ACL{objects}},
		{metricsstore.MetricLBTargets, map[string]string{"ns": "web", "name": "lb"}, []*acl.ACL{objects}},
		{metricsstore.MetricLBTargets, map[string]string{"ns": "other", "name": "lb"}, nil},
	} {
		for _, a := range []*acl.ACL{operator, nodes, jobs, backups, objects, certificates} {
			want := false
			for _, b := range tc.allow {
				want = want || a == b
			}
			must.Eq(t, want, allowGauge(a, tc.metric, tc.labels), must.Sprintf("%s %v", tc.metric, tc.labels))
		}
		must.True(t, allowGauge(nil, tc.metric, tc.labels))
		must.True(t, allowGauge(acl.ManagementACL, tc.metric, tc.labels))
	}
}

// TestMetricsStore_SampleControlPlane checks that the leader samples the
// scheduler, its counters and its store with the other gauges.
func TestMetricsStore_SampleControlPlane(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	s.metricsCounters.certificatesIssued.Add(1)
	gauges, err := s.sampleGauges(time.Now())
	must.NoError(t, err)
	got := gaugeValues(gauges)
	must.MapContainsKey(t, got, metricsstore.MetricSchedBrokerReady)
	must.MapContainsKey(t, got, metricsstore.MetricSchedPlanQueueDepth)
	must.MapContainsKey(t, got, metricsstore.MetricSchedHeartbeatsActive)
	must.MapContainsKey(t, got, metricsstore.MetricStoreSeries)
	must.MapContainsKey(t, got, metricsstore.MetricJobsRunning+"/default")
	must.MapContainsKey(t, got, metricsstore.MetricSecurityCertificatesIssued)
}

// TestServer_Reload_MetricsStore checks that a reload changes the retention
// and the disk cap of the metrics store without a restart, and keeps the
// partition duration.
func TestServer_Reload_MetricsStore(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	must.Eq(t, 2*time.Hour, s.metricsStore.Status().Retention)

	cfg := s.GetConfig()
	cfg.MetricsStore = cfg.MetricsStore.Copy()
	cfg.MetricsStore.Retention = 7 * 24 * time.Hour
	cfg.MetricsStore.MaxDiskSize = 64 << 20
	cfg.MetricsStore.HostRetention = 2 * 24 * time.Hour
	cfg.MetricsStore.HostMaxDiskSize = 16 << 20
	cfg.MetricsStore.PartitionDuration = 2 * time.Hour // needs a restart
	must.NoError(t, s.Reload(cfg))
	st := s.metricsStore.Status()
	must.Eq(t, 7*24*time.Hour, st.Retention)
	must.Eq(t, int64(64<<20), st.MaxDiskSize)
	must.Eq(t, 2*24*time.Hour, st.Hosts.Retention)
	must.Eq(t, int64(16<<20), st.Hosts.MaxDiskSize)

	// An invalid retention is refused and changes nothing.
	cfg.MetricsStore = cfg.MetricsStore.Copy()
	cfg.MetricsStore.Retention = 31 * 24 * time.Hour
	must.ErrorContains(t, s.Reload(cfg), "retention")
	must.Eq(t, 7*24*time.Hour, s.metricsStore.Status().Retention)
	cfg.MetricsStore = cfg.MetricsStore.Copy()
	cfg.MetricsStore.Retention = 7 * 24 * time.Hour
	cfg.MetricsStore.HostRetention = 30 * time.Minute
	must.ErrorContains(t, s.Reload(cfg), "host_retention")
	must.Eq(t, 2*24*time.Hour, s.metricsStore.HostRetention())

	// Turning the store off needs a restart.
	cfg.MetricsStore = cfg.MetricsStore.Copy()
	cfg.MetricsStore.Retention = time.Hour
	cfg.MetricsStore.PartitionDuration = time.Hour
	cfg.MetricsStore.Enabled = false
	must.NoError(t, s.Reload(cfg))
	must.Eq(t, 7*24*time.Hour, s.metricsStore.Status().Retention)
}

// The values reported for an object are read with read on its kind; for a
// cluster-scoped kind (no namespace label) that is read in the namespace "*",
// like the node groups. The other series without a namespace stay for
// management tokens.
func TestMetricsStore_ObjectReportedClusterScopedACL(t *testing.T) {
	ci.Parallel(t)

	aclFor := func(rules string) *acl.ACL {
		p, err := acl.Parse(rules)
		must.NoError(t, err)
		a, err := acl.NewACL(false, []*acl.Policy{p})
		must.NoError(t, err)
		return a
	}
	const kind = "db.example.com/Region"
	cluster := aclFor(`namespace "*" { object "` + kind + `" { policy = "read" } }`)
	inTeam := aclFor(`namespace "team" { object "` + kind + `" { policy = "read" } }`)
	otherKind := aclFor(`namespace "*" { object "db.example.com/Other" { policy = "read" } }`)
	jobs := aclFor(`namespace "team" { policy = "read" }`)
	metric := metricsstore.ObjectReportedMetric("lag")

	clusterSeries := map[string]string{"ns": "", "kind": kind, "name": "eu"}
	must.True(t, allowGauge(cluster, metric, clusterSeries))
	must.False(t, allowGauge(inTeam, metric, clusterSeries))
	must.False(t, allowGauge(otherKind, metric, clusterSeries))
	must.False(t, allowGauge(jobs, metric, clusterSeries))
	must.True(t, allowGauge(acl.ManagementACL, metric, clusterSeries))
	must.True(t, allowGauge(nil, metric, clusterSeries))
	// A series without a kind is read by nobody but management.
	must.False(t, allowGauge(cluster, metric, map[string]string{"ns": "", "name": "eu"}))

	// A namespaced series is read in its namespace.
	must.True(t, allowGauge(inTeam, metric, map[string]string{"ns": "team", "kind": kind, "name": "eu"}))
	// A rule for the namespace "*" covers every namespace.
	must.True(t, allowGauge(cluster, metric, map[string]string{"ns": "team", "kind": kind, "name": "eu"}))

	// The other series without a namespace are for management tokens.
	must.False(t, allowGauge(cluster, metricsstore.MetricScalingDesired, map[string]string{"kind": "group"}))
	must.True(t, allowGauge(acl.ManagementACL, metricsstore.MetricScalingDesired, map[string]string{"kind": "group"}))
}
