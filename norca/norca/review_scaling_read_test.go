// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	hclog "github.com/hashicorp/go-hclog"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// reviewGaugeServer returns a server with only a metrics store, which holds
// the ready nodes of dc/pool, one value an interval of 30 s from base on.
func reviewGaugeServer(t *testing.T, base time.Time, values []float64) *Server {
	t.Helper()
	cfg := metricsstore.DefaultConfig()
	cfg.Dir = t.TempDir()
	cfg.PartitionDuration = 2 * time.Hour
	cfg.Retention = 24 * time.Hour
	cfg.HostRetention = 24 * time.Hour
	store, err := metricsstore.Open(cfg, hclog.NewNullLogger())
	must.NoError(t, err)
	for i, v := range values {
		store.RecordGauges(base.Add(time.Duration(i)*30*time.Second), []metricsstore.Gauge{{
			Metric: metricsstore.MetricClusterNodesReady, Labels: map[string]string{"dc": "a", "pool": "p", "class": ""}, Value: v,
		}})
	}
	// Closing writes every interval.
	must.NoError(t, store.Close())
	store, err = metricsstore.Open(cfg, hclog.NewNullLogger())
	must.NoError(t, err)
	t.Cleanup(func() { must.NoError(t, store.Close()) })
	return &Server{metricsStore: store}
}

// The intervals of two series are the same moments, wherever the range begins.
func TestAutoscalerGaugePoints(t *testing.T) {
	ci.Parallel(t)
	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s := reviewGaugeServer(t, base, []float64{2, 4, 0, 6})
	points, err := s.autoscalerGaugePoints(metricsstore.MetricClusterNodesReady, reviewGaugeLabels, base.Add(7*time.Second), base.Add(97*time.Second))
	must.NoError(t, err)
	must.MapEq(t, map[int64]float64{base.Unix() + 30: 4, base.Unix() + 60: 0, base.Unix() + 90: 6}, points)
	_, err = s.autoscalerGaugePoints("norca.cluster.no_such_gauge", reviewGaugeLabels, base, base.Add(time.Minute))
	must.Error(t, err)
	points, err = (&Server{}).autoscalerGaugePoints(metricsstore.MetricClusterNodesReady, reviewGaugeLabels, base, base.Add(time.Minute))
	must.NoError(t, err)
	must.MapEmpty(t, points)
}

var reviewGaugeLabels = map[string]string{"dc": "a", "pool": "p", "class": ""}

// "avg is the mean of the sample intervals in the query window, max their
// largest maximum."
func TestReviewCluster_GaugeHistory(t *testing.T) {
	ci.Parallel(t)
	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s := reviewGaugeServer(t, base, []float64{2, 4, 0, 6})
	avg, mx, n, err := s.autoscalerGaugeHistory(metricsstore.MetricClusterNodesReady, reviewGaugeLabels, base, base.Add(2*time.Minute))
	must.NoError(t, err)
	// (2 + 4 + 0 + 6) / 4.
	must.Eq(t, 3.0, avg)
	must.Eq(t, 6.0, mx)
	must.Eq(t, 4, n)
	// 4 and 0.
	avg, mx, _, err = s.autoscalerGaugeHistory(metricsstore.MetricClusterNodesReady, reviewGaugeLabels, base.Add(30*time.Second), base.Add(90*time.Second))
	must.NoError(t, err)
	must.Eq(t, 2.0, avg)
	must.Eq(t, 4.0, mx)
	// Another pool has none.
	_, _, n, err = s.autoscalerGaugeHistory(metricsstore.MetricClusterNodesReady, map[string]string{"dc": "a", "pool": "q", "class": ""}, base, base.Add(2*time.Minute))
	must.NoError(t, err)
	must.Eq(t, 0, n)
}

// 4 hours are 480 intervals and the query has 360 steps of 40 s: every 120 s
// hold 4 intervals in 3 steps, 2 + 1 + 1. The values 0, 0, 100, 100 repeat:
// the mean of the intervals is 50. The mean of the steps is
// (0 + 100 + 100) / 3 = 66.7.
func TestReviewCluster_GaugeHistoryLongWindow(t *testing.T) {
	ci.Parallel(t)
	base := time.Now().Add(-5 * time.Hour).Truncate(2 * time.Minute)
	values := make([]float64, 480)
	for i := range values {
		if i%4 >= 2 {
			values[i] = 100
		}
	}
	s := reviewGaugeServer(t, base, values)
	avg, _, _, err := s.autoscalerGaugeHistory(metricsstore.MetricClusterNodesReady, reviewGaugeLabels, base, base.Add(4*time.Hour))
	must.NoError(t, err)
	must.InDelta(t, 50, avg, 1)
}

// The ID of a policy does not name its namespace: the rights are needed in the
// namespace of the policy, whatever namespace the request names. Without them
// the policy does not exist for the caller.
func TestScalingEndpoint_GetPolicy_OtherNamespace(t *testing.T) {
	ci.Parallel(t)
	s, root, cleanup := TestACLServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	p, own := mock.ScalingPolicy(), mock.ScalingPolicy()
	p.Target[structs.ScalingTargetNamespace] = "other"
	must.NoError(t, s.fsm.State().UpsertScalingPolicies(1000, []*structs.ScalingPolicy{own}))
	must.NoError(t, s.fsm.State().UpsertScalingPolicies(1001, []*structs.ScalingPolicy{p}))

	read := []string{acl.NamespaceCapabilityReadScalingPolicy}
	jobs := []string{acl.NamespaceCapabilityListJobs, acl.NamespaceCapabilityReadJob}
	token := func(index uint64, name, rules string) string {
		return mock.CreatePolicyAndToken(t, s.fsm.State(), index, name, rules).SecretID
	}
	onlyDefault := token(1010, "own", mock.NamespacePolicy(structs.DefaultNamespace, "", read))
	onlyOther := token(1020, "other", mock.NamespacePolicy("other", "", read))
	both := token(1030, "both", mock.NamespacePolicy(structs.DefaultNamespace, "", read)+mock.NamespacePolicy("other", "", jobs))
	// Half of the rights that stand for read-scaling-policy.
	half := token(1040, "half", mock.NamespacePolicy(structs.DefaultNamespace, "", read)+
		mock.NamespacePolicy("other", "", []string{acl.NamespaceCapabilityReadJob}))

	for _, tt := range []struct {
		name, token, namespace string
		found, denied          bool
	}{
		{name: "rights in the namespace of the request only", token: onlyDefault, namespace: "default"},
		{name: "rights in another namespace, all namespaces", token: onlyDefault, namespace: "*"},
		{name: "rights in another namespace, that of the policy", token: onlyDefault, namespace: "other", denied: true},
		{name: "half of the rights", token: half, namespace: "default"},
		{name: "rights in the namespace of the policy", token: onlyOther, namespace: "other", found: true},
		{name: "rights in the namespace of the policy, all namespaces", token: onlyOther, namespace: "*", found: true},
		{name: "rights in the namespace of the policy, another request", token: onlyOther, namespace: "default", denied: true},
		{name: "rights in both", token: both, namespace: "default", found: true},
		{name: "management", token: root.SecretID, namespace: "default", found: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			get := &structs.ScalingPolicySpecificRequest{ID: p.ID, QueryOptions: structs.QueryOptions{
				Region: "global", Namespace: tt.namespace, AuthToken: tt.token}}
			var resp structs.SingleScalingPolicyResponse
			err := msgpackrpc.CallWithCodec(codec, "Scaling.GetPolicy", get, &resp)
			if tt.denied {
				must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
				return
			}
			must.NoError(t, err)
			// The index of the table: that of the policy would tell of it.
			must.Eq(t, uint64(1001), resp.Index)
			if !tt.found {
				must.Nil(t, resp.Policy)
				return
			}
			must.NotNil(t, resp.Policy)
			must.Eq(t, p.ID, resp.Policy.ID)
		})
	}

	// A token without the rights cannot tell the policy from a missing one.
	missing := &structs.ScalingPolicySpecificRequest{ID: uuid.Generate(), QueryOptions: structs.QueryOptions{
		Region: "global", Namespace: "default", AuthToken: onlyDefault}}
	var resp structs.SingleScalingPolicyResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Scaling.GetPolicy", missing, &resp))
	must.Nil(t, resp.Policy)
	must.Eq(t, uint64(1001), resp.Index)
}

// "job: the job ID to filter policies by", "type: the type to filter by". The
// filter holds in one namespace; with all of them (namespace=*, as the command
// sends it for -namespace '*' -job) it must too.
func TestReviewScalingRead_ListFilters(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	a, b := mock.ScalingPolicy(), mock.ScalingPolicy()
	must.NoError(t, s.fsm.State().UpsertScalingPolicies(1000, []*structs.ScalingPolicy{a, b}))

	for _, ns := range []string{structs.DefaultNamespace, structs.AllNamespacesSentinel} {
		list := func(job, typ, prefix string) []string {
			var resp structs.ScalingPolicyListResponse
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Scaling.ListPolicies", &structs.ScalingPolicyListRequest{
				Job: job, Type: typ, QueryOptions: structs.QueryOptions{Region: "global", Namespace: ns, Prefix: prefix}}, &resp))
			var ids []string
			for _, p := range resp.Policies {
				ids = append(ids, p.ID)
			}
			return ids
		}
		jobA, note := a.Target[structs.ScalingTargetJob], must.Sprintf("namespace %q", ns)
		must.Eq(t, []string{a.ID}, list(jobA, "", ""), note)
		must.Eq(t, []string{a.ID}, list(jobA, a.Type, a.ID[:4]), note)
		must.SliceEmpty(t, list(jobA, "", b.ID[:4]), note)
		must.SliceEmpty(t, list("", "vertical", a.ID[:4]), note)
		must.SliceLen(t, 2, list("", a.Type, ""), note)
	}
}
