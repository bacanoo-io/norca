// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

const (
	// defaultMetricsHistory is the range of a history request without From.
	defaultMetricsHistory = time.Hour

	// defaultMetricsSummaryWindow is the window of a summary without one.
	defaultMetricsSummaryWindow = 30 * 24 * time.Hour
)

// MetricsStore is the RPC endpoint of the history of the task group usage
// and of the gauges the servers sample.
type MetricsStore struct {
	srv *Server
	ctx *RPCContext
}

func NewMetricsStoreEndpoint(srv *Server, ctx *RPCContext) *MetricsStore {
	return &MetricsStore{srv: srv, ctx: ctx}
}

// metricsStoreRequest is a request of the MetricsStore endpoint.
type metricsStoreRequest interface {
	structs.RPCInfo
	structs.RequestWithIdentity
}

// local authenticates a request answered by one server of the region: the
// one that receives it, or the one of serverID. It returns the ACL (nil:
// ACLs disabled) and done when the request was answered elsewhere.
func (m *MetricsStore) local(method, serverID string, args metricsStoreRequest, opts *structs.QueryOptions, reply any) (*acl.ACL, bool, error) {
	// The store is local to a server: never forwarded to the leader.
	opts.AllowStale = true

	authErr := m.srv.Authenticate(m.ctx, args)
	if done, err := m.srv.forward(method, args, args, reply); done {
		return nil, true, err
	}
	m.srv.MeasureRPCRate("metrics_store", structs.RateMetricRead, args)
	if authErr != nil {
		return nil, true, structs.ErrPermissionDenied
	}
	aclObj, err := m.srv.ResolveACL(args)
	if err != nil {
		return nil, true, err
	}
	if serverID != "" {
		target, err := m.srv.getServer(serverID)
		if err != nil {
			return nil, true, err
		}
		if target.Name != m.srv.LocalMember().Name {
			return nil, true, m.srv.forwardServer(target, method, args, reply)
		}
	}
	return aclObj, false, nil
}

// metricsStoreUnavailable returns the error for a request when the metrics
// store is enabled and could not be opened, nil when it is disabled. The reason
// names files of the server: it is in the log and in the status only.
func (s *Server) metricsStoreUnavailable() error {
	if s.metricsStoreErr == nil {
		return nil
	}
	return structs.NewErrRPCCodedf(http.StatusServiceUnavailable,
		"the metrics store of the server %s is not available, the log of the server tells why", s.LocalMember().Name)
}

// allowGauge reports whether aclObj (nil: ACLs disabled) may read a series
// of a gauge metric with the labels: node read for the cluster and the nodes
// (by state, and the host statistics of each node), quota read for the
// quotas, operator read for the health of the servers, the scheduler,
// the secret store, the security events, the autoscaler, the metrics store,
// the internals of the server (Raft, RPC and the system bus) and the object
// counts, list-jobs in the namespace (label ns) for the jobs,
// backup read for the backups, read on the objects of the kind for the
// node groups, the load balancers and the certificates (in the namespace of
// label ns), csi-read-volume in the namespace (label ns) for the CSI volumes, and
// plugin read for the capacity of the CSI plugins, and read-job in the
// namespace (label ns) for the counts of the scaled targets. The values
// reported for an object need read on its kind (label kind) in the namespace
// of label ns, or in the namespace "*" for a cluster-scoped kind (empty ns).
func allowGauge(aclObj *acl.ACL, metric string, labels map[string]string) bool {
	if aclObj == nil {
		return true
	}
	switch {
	case strings.HasPrefix(metric, "norca.cluster.autopilot_"),
		strings.HasPrefix(metric, "norca.cluster.clock_server"):
		return aclObj.AllowOperatorRead()
	case strings.HasPrefix(metric, "norca.cluster."),
		strings.HasPrefix(metric, "norca.nodes."),
		strings.HasPrefix(metric, "norca.node."):
		return aclObj.AllowNodeRead()
	case strings.HasPrefix(metric, "norca.quota."):
		return aclObj.AllowQuotaRead()
	case strings.HasPrefix(metric, "norca.sched."),
		strings.HasPrefix(metric, "norca.secrets."),
		strings.HasPrefix(metric, "norca.security."),
		strings.HasPrefix(metric, "norca.autoscaler."),
		strings.HasPrefix(metric, "norca.store."),
		strings.HasPrefix(metric, "norca.server."),
		strings.HasPrefix(metric, "norca.bus."),
		strings.HasPrefix(metric, "norca.objects."):
		return aclObj.AllowOperatorRead()
	case strings.HasPrefix(metric, "norca.jobs."):
		return labels["ns"] != "" && aclObj.AllowNsOp(labels["ns"], acl.NamespaceCapabilityListJobs)
	case strings.HasPrefix(metric, metricsstore.ObjectReportedPrefix):
		// The objects of a cluster-scoped kind have no namespace and are read in
		// the namespace "*", like the node groups.
		ns := labels["ns"]
		if ns == "" {
			ns = acl.ObjectClusterNamespace
		}
		return labels["kind"] != "" && aclObj.AllowObjectOperation(ns, labels["kind"], acl.ObjectCapabilityRead)
	case strings.HasPrefix(metric, "norca.backup."):
		return aclObj.AllowBackupRead()
	case strings.HasPrefix(metric, "norca.nodegroup."):
		return aclObj.AllowObjectOperation(acl.ObjectClusterNamespace,
			structs.ObjectKindRef(structs.NodeScalingGroup, structs.NodeGroupKind), acl.ObjectCapabilityRead)
	case strings.HasPrefix(metric, "norca.lb."):
		return labels["ns"] != "" && aclObj.AllowObjectOperation(labels["ns"], loadBalancerKindRef, acl.ObjectCapabilityRead)
	case strings.HasPrefix(metric, "norca.certificate."):
		return labels["ns"] != "" && aclObj.AllowObjectOperation(labels["ns"], certificateKindRef, acl.ObjectCapabilityRead)
	case strings.HasPrefix(metric, "norca.volume."):
		return labels["ns"] != "" && aclObj.AllowNsOp(labels["ns"], acl.NamespaceCapabilityCSIReadVolume)
	case strings.HasPrefix(metric, "norca.csi."):
		return aclObj.AllowPluginRead()
	case strings.HasPrefix(metric, "norca.scaling."):
		if labels["ns"] == "" {
			return aclObj.IsManagement()
		}
		return aclObj.AllowNsOp(labels["ns"], acl.NamespaceCapabilityReadJob)
	}
	return false
}

// History returns the history of a metric: of a task group (read-job in the
// namespace of the request) or of a gauge (see allowGauge). Every server
// keeps every report, so the request is answered locally, by ServerID when
// set. The history of a run of a periodic or parameterized job is that of the
// job (see usageJobID), which the reply names.
func (m *MetricsStore) History(args *structs.MetricsHistoryRequest, reply *structs.MetricsHistoryResponse) error {
	aclObj, done, err := m.local(structs.MetricsStoreHistoryRPCMethod, args.ServerID, args, &args.QueryOptions, reply)
	if done {
		return err
	}
	defer metrics.MeasureSince([]string{"server", "metrics_store", "history"}, time.Now())

	if args.Metric == "" {
		args.Metric = metricsstore.MetricCPU
	}
	_, gauge := metricsstore.GaugeLabels(args.Metric)
	if gauge {
		if !allowGauge(aclObj, args.Metric, args.Labels) {
			return structs.ErrPermissionDenied
		}
	} else {
		if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
			return structs.ErrPermissionDenied
		}
		if args.JobID == "" || args.Group == "" {
			return structs.NewErrRPCCoded(http.StatusBadRequest, "job and group are required")
		}
	}

	reply.Metric = args.Metric
	reply.Points = []*structs.MetricsPoint{}
	store := m.srv.metricsStore
	if store == nil {
		return m.srv.metricsStoreUnavailable()
	}
	reply.Enabled = true
	reply.Retention = store.RetentionOf(args.Metric)

	to := args.To
	if to.IsZero() {
		to = time.Now()
	}
	from := args.From
	if from.IsZero() {
		from = to.Add(-defaultMetricsHistory)
	}
	var points []metricsstore.Point
	var step time.Duration
	if gauge {
		points, step, err = store.QueryGauge(args.Metric, args.Labels, from, to, args.MaxPoints)
	} else {
		reply.JobID = usageJobID(m.srv.State(), args.RequestNamespace(), args.JobID)
		key := metricsstore.GroupKey{Namespace: args.RequestNamespace(), Job: reply.JobID, Group: args.Group}
		points, step, err = store.Query(key, args.Metric, from, to, args.MaxPoints)
	}
	if err != nil {
		return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	}
	reply.Step = step
	for _, p := range points {
		reply.Points = append(reply.Points, &structs.MetricsPoint{Time: p.Time, Avg: p.Avg, Max: p.Max})
	}
	return nil
}

// Series lists the task groups with series in the namespaces the token may
// read jobs of, and the gauge series it may read.
func (m *MetricsStore) Series(args *structs.MetricsSeriesRequest, reply *structs.MetricsSeriesResponse) error {
	aclObj, done, err := m.local(structs.MetricsStoreSeriesRPCMethod, args.ServerID, args, &args.QueryOptions, reply)
	if done {
		return err
	}
	reply.Groups = []*structs.MetricsGroup{}
	reply.Gauges = []*structs.MetricsGaugeSeries{}
	store := m.srv.metricsStore
	if store == nil {
		return m.srv.metricsStoreUnavailable()
	}
	reply.Enabled = true
	reply.Retention = store.Retention()
	reply.HostRetention = store.HostRetention()
	for _, g := range store.GroupSeries() {
		if aclObj == nil || aclObj.AllowNsOp(g.Key.Namespace, acl.NamespaceCapabilityReadJob) {
			reply.Groups = append(reply.Groups, &structs.MetricsGroup{
				Namespace: g.Key.Namespace, JobID: g.Key.Job, Group: g.Key.Group,
				App: g.App, Reported: g.Reported, Scaled: store.Scaled(g.Key),
			})
		}
	}
	for _, g := range store.Gauges() {
		if allowGauge(aclObj, g.Metric, g.Labels) {
			reply.Gauges = append(reply.Gauges, &structs.MetricsGaugeSeries{Metric: g.Metric, Labels: g.Labels})
		}
	}
	return nil
}

// summaryMetrics are the metrics of a summary.
var summaryMetrics = []string{
	metricsstore.MetricCPU, metricsstore.MetricCPUMHz, metricsstore.MetricCPUThrottled,
	metricsstore.MetricMemory, metricsstore.MetricMemoryMB, metricsstore.MetricMemoryCacheMB,
}

// Summary returns the usage of a task group over a window against the
// resources an allocation of the current job version has, for right-sizing.
// It needs read-job in the namespace of the request. For a run of a periodic or
// parameterized job it is the usage of all the runs, like History.
func (m *MetricsStore) Summary(args *structs.MetricsSummaryRequest, reply *structs.MetricsSummaryResponse) error {
	aclObj, done, err := m.local(structs.MetricsStoreSummaryRPCMethod, args.ServerID, args, &args.QueryOptions, reply)
	if done {
		return err
	}
	if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}
	if args.JobID == "" || args.Group == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "job and group are required")
	}
	window := args.Window
	if window <= 0 {
		window = defaultMetricsSummaryWindow
	}
	reply.Window = window
	reply.Metrics = map[string]*structs.MetricsSummary{}

	reply.JobID = usageJobID(m.srv.State(), args.RequestNamespace(), args.JobID)
	job, err := m.srv.State().JobByID(nil, args.RequestNamespace(), args.JobID)
	if err == nil && job == nil { // a run that is gone
		job, err = m.srv.State().JobByID(nil, args.RequestNamespace(), reply.JobID)
	}
	if err != nil {
		return err
	}
	var tg *structs.TaskGroup
	if job != nil {
		tg = job.LookupTaskGroup(args.Group)
	}
	if tg != nil {
		for _, task := range tg.Tasks {
			if task.Resources != nil {
				reply.AllocatedCPUMHz += int64(task.Resources.CPU)
				reply.AllocatedMemoryMB += int64(task.Resources.MemoryMB)
			}
		}
	}

	store := m.srv.metricsStore
	if store == nil {
		return m.srv.metricsStoreUnavailable()
	}
	reply.Enabled = true
	now := time.Now()
	key := metricsstore.GroupKey{Namespace: args.RequestNamespace(), Job: reply.JobID, Group: args.Group}
	for _, metric := range summaryMetrics {
		sum, err := store.Summarize(key, metric, now.Add(-window), now)
		if err != nil {
			return err
		}
		reply.Metrics[metric] = &structs.MetricsSummary{Avg: sum.Avg, P95: sum.P95, Max: sum.Max, Samples: sum.Samples}
	}
	return nil
}

// MetricsStoreStatus returns the state of the metrics store of a server. It
// needs operator read.
func (op *Operator) MetricsStoreStatus(args *structs.MetricsStoreStatusRequest, reply *structs.MetricsStoreStatusResponse) error {
	// The status is local to a server: never forwarded to the leader.
	args.AllowStale = true

	authErr := op.srv.Authenticate(op.ctx, args)
	if done, err := op.srv.forward(structs.MetricsStoreStatusRPCMethod, args, args, reply); done {
		return err
	}
	op.srv.MeasureRPCRate("operator", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	if aclObj, err := op.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowOperatorRead() {
		return structs.ErrPermissionDenied
	}

	if args.ServerID != "" {
		target, err := op.srv.getServer(args.ServerID)
		if err != nil {
			return err
		}
		if target.Name != op.srv.LocalMember().Name {
			return op.srv.forwardServer(target, structs.MetricsStoreStatusRPCMethod, args, reply)
		}
	}

	status := &structs.MetricsStoreStatus{Server: op.srv.LocalMember().Name}
	reply.Status = status
	store := op.srv.metricsStore
	if store == nil {
		if err := op.srv.metricsStoreErr; err != nil {
			status.Error = err.Error()
		}
		return nil
	}
	st := store.Status()
	status.Enabled = true
	status.Partitions = st.Partitions
	status.DiskPartitions = st.DiskPartitions
	status.DiskBytes = st.DiskBytes
	status.MaxDiskSize = st.MaxDiskSize
	status.Series = st.Series
	status.MaxSeries = st.MaxSeries
	status.ClusterSeries = st.ClusterSeries
	status.MaxClusterSeries = st.MaxClusterSeries
	status.Oldest = st.Oldest
	status.Newest = st.Newest
	status.DroppedReports = st.DroppedReports
	status.DuplicateReports = st.DuplicateReports
	status.DroppedGroups = st.DroppedGroups
	status.DroppedNames = st.DroppedNames
	status.DroppedScaledSeries = st.DroppedScaledSeries
	status.DroppedClusterSeries = st.DroppedClusterSeries
	status.ForgottenSeries = st.ForgottenSeries
	status.Retention = st.Retention
	status.SampleInterval = st.SampleInterval
	h := st.Hosts
	status.Hosts = &structs.MetricsStoreDatabaseStatus{
		Partitions:     h.Partitions,
		DiskPartitions: h.DiskPartitions,
		DiskBytes:      h.DiskBytes,
		MaxDiskSize:    h.MaxDiskSize,
		Series:         h.Series,
		Oldest:         h.Oldest,
		Newest:         h.Newest,
		Retention:      h.Retention,
	}
	return nil
}
