// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Config keys of a target that scopes a cluster check. A policy that scales
// the nodes of a pool in a datacenter names them, so its checks need not.
const (
	TargetConfigKeyPool       = "Pool"
	TargetConfigKeyDatacenter = "Datacenter"
	TargetConfigKeyNodeClass  = "Class"
)

// clusterQueryWindow is the range read for an instant query: the cluster
// gauges are sampled every interval of the metrics store, so a shorter range
// can be empty.
const clusterQueryWindow = 2 * time.Minute

// clusterAPM is the built-in source "norca" of the capacity of the cluster:
// the gauges the servers sample from their state, norca.cluster.cpu_allocated
// and the others, per datacenter, node pool and node class. A check names the
// gauge without the prefix and may select the series:
//
//	query = "cluster.cpu_allocated"
//	query = "cluster.nodes_ready?dc=dc-a&pool=workers&class=gpu&op=max"
//
// dc, pool and class default to the target of the policy (Datacenter, Pool
// and Class), and an empty class is the series of all the nodes of the
// datacenter and pool. The value is the mean of the sample intervals in the
// range, or their largest maximum with op=max.
type clusterAPM struct {
	// target is the scope of the policy's target; explicit selectors in the
	// query win over it.
	target map[string]string

	// history reads a gauge over a range (Deps.GaugeHistory).
	history func(metric string, labels map[string]string, from, to time.Time) (avg, max float64, samples int, err error)

	// onNodesNow lays a share of the nodes on those that are ready now, nil for a
	// policy that does not scale the nodes (runner.shareOnNodesNow).
	onNodesNow func(query *clusterQuery, value float64, from, to time.Time) float64
}

var _ plugins.Looker = (*clusterAPM)(nil)

// clusterQuery is a parsed query of the source.
type clusterQuery struct {
	metric string
	labels map[string]string
	max    bool
}

// isShare says whether the gauge is a share of the resources of the nodes, in percent.
func (q *clusterQuery) isShare() bool {
	switch q.metric {
	case metricsstore.MetricClusterCPUAllocated, metricsstore.MetricClusterCPUUsed,
		metricsstore.MetricClusterMemoryAllocated, metricsstore.MetricClusterMemoryUsed,
		metricsstore.MetricClusterDiskAllocated:
		return true
	}
	return false
}

func (c *clusterAPM) parseQuery(q string) (*clusterQuery, error) {
	name, rawSelectors, _ := strings.Cut(strings.TrimSpace(q), "?")
	name = strings.TrimPrefix(name, "norca.")
	metric := "norca." + name
	if !strings.HasPrefix(name, "cluster.") {
		return nil, fmt.Errorf("%q is not a cluster metric (use cluster.<name>, for example cluster.cpu_allocated)", q)
	}
	names, ok := metricsstore.GaugeLabels(metric)
	if !ok {
		return nil, fmt.Errorf("unknown cluster metric %q", metric)
	}
	selectors, err := url.ParseQuery(rawSelectors)
	if err != nil {
		return nil, fmt.Errorf("invalid selectors in %q: %w", q, err)
	}

	res := &clusterQuery{metric: metric, labels: map[string]string{}}
	defaults := map[string]string{
		"dc":    c.target[TargetConfigKeyDatacenter],
		"pool":  c.target[TargetConfigKeyPool],
		"class": c.target[TargetConfigKeyNodeClass],
	}
	for _, label := range names {
		res.labels[label] = defaults[label]
		if v, ok := selectors[label]; ok {
			res.labels[label] = v[0]
		}
		delete(selectors, label)
	}
	switch op := selectors.Get("op"); op {
	case "", "avg":
	case "max":
		res.max = true
	default:
		return nil, fmt.Errorf("unknown op %q in %q (use avg or max)", op, q)
	}
	selectors.Del("op")
	if len(selectors) > 0 {
		for k := range selectors {
			return nil, fmt.Errorf("unknown selector %q in %q (use dc, pool, class or op)", k, q)
		}
	}
	return res, nil
}

// Query returns one data point: the value of the gauge over the range.
func (c *clusterAPM) Query(q string, r sdk.TimeRange) (sdk.TimestampedMetrics, error) {
	query, err := c.parseQuery(q)
	if err != nil {
		return nil, err
	}
	if c.history == nil {
		return nil, fmt.Errorf("%s: the metrics store is not available", q)
	}
	from, to := r.From, r.To
	if to.IsZero() || !to.After(from) || to.Sub(from) < clusterQueryWindow {
		// An instant query reads the latest intervals.
		from = to.Add(-clusterQueryWindow)
	}
	avg, max, samples, err := c.history(query.metric, query.labels, from, to)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	if samples == 0 {
		return nil, fmt.Errorf("%s: %w for %s (is the metrics store enabled, and is there a ready node there?)",
			q, errNoSamples, describeSeries(query))
	}
	value := avg
	if query.max {
		value = max
	}
	if c.onNodesNow != nil && query.isShare() {
		value = c.onNodesNow(query, value, from, to)
	}
	return sdk.TimestampedMetrics{{Timestamp: r.To, Value: value}}, nil
}

func (c *clusterAPM) QueryMultiple(q string, r sdk.TimeRange) ([]sdk.TimestampedMetrics, error) {
	m, err := c.Query(q, r)
	if err != nil {
		return nil, err
	}
	return []sdk.TimestampedMetrics{m}, nil
}

func describeSeries(q *clusterQuery) string {
	return fmt.Sprintf("%s dc=%q pool=%q class=%q", q.metric, q.labels["dc"], q.labels["pool"], q.labels["class"])
}

// clusterLooker returns the cluster source bound to the scope of the policy's
// target.
func (r *runner) clusterLooker(policy *sdk.ScalingPolicy) plugins.Looker {
	scope := map[string]string{}
	if policy.Target != nil {
		for _, key := range []string{TargetConfigKeyPool, TargetConfigKeyDatacenter, TargetConfigKeyNodeClass} {
			scope[key] = policy.Target.Config[key]
		}
	}
	apm := &clusterAPM{target: scope, history: r.deps.GaugeHistory}
	if strings.HasPrefix(policy.ID, nodeGroupPolicyPrefix) {
		apm.onNodesNow = r.shareOnNodesNow
	}
	return apm
}

// shareOnNodesNow returns what the value of a gauge over a range would be had the nodes that are
// ready now been there all the time. The nodes that joined in the range take their part of the same
// work, and the group got them for it: taken as it is, the value asks for them once more. Each sample
// counts with its own nodes, as the mean of the shares times the mean of the nodes is more than the
// work while nodes join. For nodes that went away, and where the samples can't be read, the value
// stays as it is.
func (r *runner) shareOnNodesNow(query *clusterQuery, value float64, from, to time.Time) float64 {
	if r.deps.GaugePoints == nil {
		return value
	}
	shares, ok := r.gaugePoints(query.metric, query.labels, from, to)
	if !ok {
		return value
	}
	counts, ok := r.gaugePoints(metricsstore.MetricClusterNodesReady, query.labels, from, to)
	if !ok {
		return value
	}
	now, err := r.readyInSeries(query.labels)
	if err != nil || now == 0 {
		return value
	}
	var before, after float64 // the sum of the samples, or the largest with op=max
	for at, share := range shares {
		count, ok := counts[at]
		if !ok {
			continue
		}
		laid := share * min(count/now, 1)
		if query.max {
			before, after = max(before, share), max(after, laid)
		} else {
			before, after = before+share, after+laid
		}
	}
	if before <= 0 {
		return value
	}
	return value * after / before
}

// readyInSeries returns how many nodes the cluster gauges with the labels are of now.
func (r *runner) readyInSeries(labels map[string]string) (float64, error) {
	iter, err := r.deps.State().Nodes(nil)
	if err != nil {
		return 0, err
	}
	n := 0
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node)
		if node.Status == structs.NodeStatusReady && node.SchedulingEligibility == structs.NodeSchedulingEligible &&
			node.Datacenter == labels["dc"] && node.NodePool == labels["pool"] &&
			(labels["class"] == "" || node.NodeClass == labels["class"]) {
			n++
		}
	}
	return float64(n), nil
}
