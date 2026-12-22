// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
)

// Operations and metrics of the nomad-apm query form
// (taskgroup_<op>_<metric>) that the usage collector can serve.
const (
	usageQueryPrefix = "taskgroup_"

	usageOpAvg = "avg"
	usageOpMax = "max"
	usageOpSum = "sum"

	legacyMetricCPUAllocated = "cpu-allocated"
	legacyMetricMemAllocated = "memory-allocated"
	legacyMetricMem          = "memory"
)

// usageAPM is the built-in source of the Nomad metrics. It serves the checks
// whose source is the nomad-apm from the leader's usage collector, so the
// evaluation makes no ClientAllocations.Stats call. It understands the
// built-in metric names (norca.cpu, norca.memory, norca.cpu_mhz,
// norca.memory_mb, which use the average) and the nomad-apm query form
// taskgroup_<avg|max|sum>_<cpu-allocated|memory-allocated|memory> of the
// external autoscaler.
//
// A usageAPM is bound to the task group of its policy, which is used when
// the query does not name one.
type usageAPM struct {
	collector *usageCollector
	state     func() *state.StateStore
	target    targetKey
	now       func() time.Time

	// object is the custom object the policy scales; nil for a policy that
	// scales its task group.
	object *objectTarget

	// history reads the metrics store (Deps.UsageHistory); nil without one.
	history func(namespace, job, group, metric string, from, to time.Time) (avg, max float64, samples int, err error)

	// unbrokenSince tells since when the metrics store has the usage
	// (Deps.UsageUnbrokenSince).
	unbrokenSince func() time.Time

	// evalInterval is the evaluation interval of the policy, and
	// reportedTTLMax returns the longest time a reported value may stay
	// current, at the time of the query (a reload changes it): they give the
	// time to live of a reported value that asked for none. Zero, and no
	// function, take their defaults.
	evalInterval   time.Duration
	reportedTTLMax func() time.Duration

	// clientInterval is the time between two reports of a client; zero takes
	// the default.
	clientInterval time.Duration
}

// historyMetrics are the names of the collected values in the metrics
// store.
var historyMetrics = map[usageMetric]string{
	usageCPUPercent:    "norca.group.cpu",
	usageMemoryPercent: "norca.group.memory",
	usageCPUMHz:        "norca.group.cpu_mhz",
	usageMemoryMB:      "norca.group.memory_mb",
	usageCPUThrottled:  metricsstore.MetricCPUThrottled,
	usageMemoryCacheMB: metricsstore.MetricMemoryCacheMB,
}

// historyInstantRange is the range of the metrics store read for an
// instant query: the latest sample intervals.
const historyInstantRange = time.Minute

var _ plugins.Looker = (*usageAPM)(nil)

// usageQuery is a parsed usageAPM query.
type usageQuery struct {
	key    targetKey
	op     string
	metric usageMetric

	// kind says what the query reads; name is the application value of a
	// metricApp, and the name in the metrics store of a metricState or a
	// metricCounter.
	kind metricKind
	name string

	// scale converts the collected value into the unit of the query.
	scale float64
}

// historyName is the name of the queried value in the metrics store.
func (q *usageQuery) historyName() string {
	switch q.kind {
	case metricApp:
		return metricsstore.AppMetric(q.name)
	case metricState, metricCounter:
		return q.name
	}
	return historyMetrics[q.metric]
}

// Query returns one data point: the aggregate of the usage reported within
// the time range.
func (u *usageAPM) Query(q string, r sdk.TimeRange) (sdk.TimestampedMetrics, error) {
	query, err := u.parseQuery(q)
	if err != nil {
		return nil, err
	}

	if query.kind == metricState {
		value, err := u.stateValue(query, r)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", q, err)
		}
		return sdk.TimestampedMetrics{{Timestamp: r.To, Value: value}}, nil
	}

	agg, err := u.aggregate(query, r)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	if query.kind == metricCounter {
		return sdk.TimestampedMetrics{{Timestamp: r.To, Value: agg.sum}}, nil
	}

	var value float64
	switch query.op {
	case usageOpMax:
		value = agg.max
	case usageOpSum:
		n, err := u.averageAllocs(query.key, r)
		if err != nil {
			return nil, err
		}
		value = agg.avg * n
	default:
		value = agg.avg
	}

	return sdk.TimestampedMetrics{{Timestamp: r.To, Value: value * query.scale}}, nil
}

// aggregate returns the usage of the query's task group in the range: from
// the metrics store when the range reaches back beyond the collector's
// window (metrics_window) or the collector has no full window yet (after a
// leader change), otherwise, and when the store has no points, from the
// collector, which limits the range to its window. While the collector has no
// full window, a store without the usage of one is not asked either: what it has
// may be the reports of a few nodes. Later a gap in the reports is no reason to
// take the short window of the collector for a long range.
func (u *usageAPM) aggregate(query *usageQuery, r sdk.TimeRange) (usageAggregate, error) {
	now := u.now()
	if query.kind == metricReported {
		// A reported value lives for its time to live, in the collector only:
		// it is never read from the history of the metrics store.
		var ttlMax time.Duration
		if u.reportedTTLMax != nil {
			ttlMax = u.reportedTTLMax()
		}
		return u.collector.queryReported(now, query.key, query.name, u.evalInterval, ttlMax, r.From, r.To)
	}
	hasHistory := u.history != nil &&
		(u.collector.hasFullWindow(now) || u.historyCovers(now.Add(-u.collector.windowSize())))
	if hasHistory && r.From.Before(now.Add(-u.collector.windowSize())) {
		if agg, err := u.fromHistory(query, r); !errors.Is(err, errNoUsage) {
			return agg, err
		}
	}
	agg, err := u.collectorQuery(query, now, r)
	if errors.Is(err, ErrInsufficientData) && hasHistory {
		if hist, herr := u.fromHistory(query, r); herr == nil {
			return hist, nil
		}
	}
	return agg, err
}

// historyCovers reports whether the metrics store took the usage reports since
// from without a gap.
func (u *usageAPM) historyCovers(from time.Time) bool {
	if u.unbrokenSince == nil {
		return true
	}
	since := u.unbrokenSince()
	return !since.IsZero() && !since.After(from)
}

// collectorQuery reads the value of the query from the collector's rings.
func (u *usageAPM) collectorQuery(query *usageQuery, now time.Time, r sdk.TimeRange) (usageAggregate, error) {
	switch query.kind {
	case metricApp:
		return u.collector.queryApp(now, query.key, query.name, r.From, r.To)
	case metricCounter:
		kills, err := u.collector.queryKills(now, query.key, r.From, r.To)
		return usageAggregate{sum: kills}, err
	}
	return u.collector.query(now, query.key, query.metric, r.From, r.To)
}

// fromHistory reads the usage from the metrics store.
func (u *usageAPM) fromHistory(query *usageQuery, r sdk.TimeRange) (usageAggregate, error) {
	from := r.From
	if !from.Before(r.To) {
		from = r.To.Add(-historyInstantRange)
	}
	avg, mx, samples, err := u.history(query.key.namespace, query.key.job, query.key.group,
		query.historyName(), from, r.To)
	if err != nil {
		return usageAggregate{}, err
	}
	if samples == 0 {
		return usageAggregate{}, errNoUsage
	}
	// For a counter the store's average is the mean per interval: the total
	// of the range is that mean times the intervals.
	return usageAggregate{avg: avg, max: mx, sum: avg * float64(samples)}, nil
}

// stateValue returns the mean of a count over the range from the metrics
// store; when the store has no point, and for an instant query, the current
// value from the state.
func (u *usageAPM) stateValue(query *usageQuery, r sdk.TimeRange) (float64, error) {
	if u.history != nil && r.From.Before(r.To) {
		agg, err := u.fromHistory(query, r)
		if err == nil {
			return agg.avg, nil
		}
		if !errors.Is(err, errNoUsage) {
			return 0, err
		}
	}
	if query.name == metricsstore.MetricAllocsQueued {
		return u.queuedAllocs(query.key)
	}
	n, err := u.runningAllocs(query.key)
	return float64(n), err
}

// scopeOf says what population the value of a query belongs to. The usage
// of the policy's own task group is an average per allocation over the query
// window. A sum is a total, and the usage of another task group says nothing
// per instance of this one: both are used as they are.
func (u *usageAPM) scopeOf(q string) valueScope {
	query, err := u.parseQuery(q)
	if err != nil || query.op == usageOpSum || query.key != u.target ||
		query.kind == metricState || query.kind == metricCounter || query.kind == metricReported {
		return valueScopeUnknown
	}
	return valueScopeWindow
}

// QueryMultiple returns the single stream of Query.
func (u *usageAPM) QueryMultiple(q string, r sdk.TimeRange) ([]sdk.TimestampedMetrics, error) {
	m, err := u.Query(q, r)
	if err != nil {
		return nil, err
	}
	return []sdk.TimestampedMetrics{m}, nil
}

// SplitGroupSuffix splits the /<group>/<job>@<namespace> suffix of the
// canonical form off a metric name or a nomad-apm query. It returns the
// expression before the suffix and the task group the suffix names; suffixed
// is false, and key empty, when the query has no suffix. A slash that does
// not make a complete suffix is an error. The namespace is what follows the
// last at sign, so a job name may contain one.
func SplitGroupSuffix(q string) (expr string, key metricsstore.GroupKey, suffixed bool, err error) {
	parts := strings.SplitN(q, "/", 3)
	switch len(parts) {
	case 1:
		return q, metricsstore.GroupKey{}, false, nil
	case 3:
		idx := strings.LastIndex(parts[2], "@")
		if idx > 0 && idx < len(parts[2])-1 && parts[1] != "" {
			return parts[0], metricsstore.GroupKey{
				Namespace: parts[2][idx+1:], Job: parts[2][:idx], Group: parts[1],
			}, true, nil
		}
	}
	return "", metricsstore.GroupKey{}, false,
		fmt.Errorf("expected <query>/<group>/<job>@<namespace>, received %s", q)
}

// parseQuery parses a built-in metric name or a nomad-apm query, with or
// without the /<group>/<job>@<namespace> suffix of the canonical form.
func (u *usageAPM) parseQuery(q string) (*usageQuery, error) {
	query := &usageQuery{key: u.target, op: usageOpAvg, scale: 1}
	expr, key, suffixed, err := SplitGroupSuffix(q)
	if err != nil {
		return nil, err
	}
	if suffixed {
		query.key = targetKey{namespace: key.Namespace, job: key.Job, group: key.Group}
	}
	expr = strings.TrimPrefix(expr, usageQueryPrefix)

	// The names of the built-in, group and application metrics are read
	// before the legacy <op>_<metric> split: a name may hold an underscore.
	if ref, ok := parseMetricName(expr); ok {
		query.kind, query.metric, query.name = ref.kind, ref.usage, ref.name
		// In the policy of a custom object reported.<name> is the value of the
		// object, group.reported.<name> that of the task group. The canonical
		// form names the policy's own group in a suffix, which does not take
		// the value away from the object; another group's suffix does.
		if ref.kind == metricReported && u.object != nil &&
			strings.HasPrefix(expr, reportedMetricPrefix) && query.key == u.target {
			query.key = u.objectKey()
		}
		return query, nil
	}

	op, metric, ok := strings.Cut(expr, "_")
	if !ok {
		return nil, fmt.Errorf("unsupported metric %q, allowed are %s or taskgroup_<op>_<metric>",
			expr, strings.Join(CheckMetricForms(), ", "))
	}

	switch op {
	case usageOpAvg, usageOpMax, usageOpSum:
		query.op = op
	default:
		return nil, fmt.Errorf("invalid operation %q, allowed values are %s, %s or %s",
			op, usageOpAvg, usageOpMax, usageOpSum)
	}

	switch metric {
	case legacyMetricCPUAllocated:
		query.metric = usageCPUPercent
	case legacyMetricMemAllocated:
		query.metric = usageMemoryPercent
	case legacyMetricMem:
		// The nomad-apm reports memory in bytes.
		query.metric = usageMemoryMB
		query.scale = 1024 * 1024
	default:
		return nil, fmt.Errorf("invalid metric %q, allowed values are %s, %s or %s",
			metric, legacyMetricCPUAllocated, legacyMetricMemAllocated, legacyMetricMem)
	}
	return query, nil
}

// averageAllocs returns the average number of allocations of a task group that
// ran in the range, which its usage was measured on; of an instant query those that
// ran at that moment. When that is not known (averageRunning, or the allocations
// were removed from the state) it is the number that runs now.
func (u *usageAPM) averageAllocs(key targetKey, r sdk.TimeRange) (float64, error) {
	allocs, err := u.allocs(key)
	if err != nil {
		return 0, err
	}
	from := r.From
	if !from.Before(r.To) {
		from = r.To.Add(-time.Nanosecond)
	}
	if avg, ok := averageRunning(allocs, from, r.To); ok && avg > 0 {
		return avg, nil
	}
	return float64(countRunning(allocs)), nil
}

// runningAllocs counts the running allocations of a task group.
func (u *usageAPM) runningAllocs(key targetKey) (int, error) {
	allocs, err := u.allocs(key)
	return countRunning(allocs), err
}

func countRunning(allocs []*structs.Allocation) int {
	n := 0
	for _, a := range allocs {
		if a.ClientStatus == structs.AllocClientStatusRunning {
			n++
		}
	}
	return n
}

// allocs returns the allocations of a task group.
func (u *usageAPM) allocs(key targetKey) ([]*structs.Allocation, error) {
	store := u.state()
	if store == nil {
		return nil, fmt.Errorf("state store not available")
	}
	allocs, err := store.AllocsByJob(nil, key.namespace, key.job, false)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(allocs, func(a *structs.Allocation) bool { return a.TaskGroup != key.group }), nil
}

// queuedAllocs counts the instances of a task group that wait for a
// placement, from the summary of its job.
func (u *usageAPM) queuedAllocs(key targetKey) (float64, error) {
	store := u.state()
	if store == nil {
		return 0, fmt.Errorf("state store not available")
	}
	summary, err := store.JobSummaryByID(nil, key.namespace, key.job)
	if err != nil {
		return 0, err
	}
	if summary == nil {
		return 0, fmt.Errorf("job %q not found", key.job)
	}
	return float64(summary.Summary[key.group].Queued), nil
}

// usageLooker returns the usage APM bound to the policy's task group, and to
// the custom object it scales (nil when it scales its group). It is used
// instead of the plugin host's nomad-apm for checks whose source is a
// nomad-apm, so evaluations read the client pushed usage.
func (r *runner) usageLooker(policy *sdk.ScalingPolicy, object *objectTarget) *usageAPM {
	key := targetKey{}
	if policy.Target != nil {
		key = targetKey{
			namespace: policy.Target.Config[sdk.TargetConfigKeyNamespace],
			job:       policy.Target.Config[sdk.TargetConfigKeyJob],
			group:     policy.Target.Config[sdk.TargetConfigKeyTaskGroup],
		}
	}
	if key.namespace == "" {
		key.namespace = structs.DefaultNamespace
	}
	return &usageAPM{
		collector:      r.usage,
		state:          r.deps.State,
		target:         key,
		object:         object,
		now:            r.now,
		history:        r.deps.UsageHistory,
		unbrokenSince:  r.deps.UsageUnbrokenSince,
		evalInterval:   policy.EvaluationInterval,
		reportedTTLMax: r.liveReportedTTLMax,
		clientInterval: r.cfg.ClientMetricsInterval,
	}
}

// liveReportedTTLMax returns the longest time a reported value may stay
// current: that of the configuration in effect when the autoscaler gave the
// runner a way to read it, otherwise that of the configuration of the run.
func (r *runner) liveReportedTTLMax() time.Duration {
	if r.reportedTTLMax != nil {
		return r.reportedTTLMax()
	}
	return r.cfg.ReportedTTLMax
}

// objectKey returns the key the values reported for the custom object of the
// policy are kept under; the zero key for a policy that scales its group.
func (u *usageAPM) objectKey() targetKey {
	if u.object == nil {
		return targetKey{}
	}
	var store *state.StateStore
	if u.state != nil {
		store = u.state()
	}
	return objectReportKey(nil, store, u.object)
}

// objectReportKey returns the key the values reported for a custom object are
// kept under: the kind reference in job, the name in group, and the namespace
// of the object, which is empty for an object of a cluster-scoped kind. The
// kind is read from store (nil: not known, the namespace of the target
// stays), and added to ws.
func objectReportKey(ws memdb.WatchSet, store *state.StateStore, o *objectTarget) targetKey {
	key := targetKey{kind: targetKindObject, namespace: o.namespace, job: structs.ObjectKindRef(o.group, o.kind), group: o.name}
	if store == nil {
		return key
	}
	if kind, err := store.ObjectKindByName(ws, o.group, o.kind); err == nil && kind != nil && !kind.Namespaced {
		key.namespace = ""
	}
	return key
}
