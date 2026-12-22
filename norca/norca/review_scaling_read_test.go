// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"os"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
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
	reviewRed(t, "SR8-027", "over more than 3 hours the mean of a cluster gauge is that of uneven steps")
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

// "ACL required: namespace:read-scaling-policy." A token of one namespace
// reads the policy of another one, whose ID it knows, by naming its own
// namespace. The status of the same policy is refused.
func TestReviewScalingRead_PolicyOfAnotherNamespace(t *testing.T) {
	ci.Parallel(t)
	reviewRed(t, "SR8-025", "the read of a policy checks the rights on the namespace of the request, not on that of the policy")
	s, _, cleanup := TestACLServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	p := mock.ScalingPolicy()
	p.Target[structs.ScalingTargetNamespace] = "other"
	must.NoError(t, s.fsm.State().UpsertScalingPolicies(1000, []*structs.ScalingPolicy{p}))
	token := mock.CreatePolicyAndToken(t, s.fsm.State(), 1001, "own",
		mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityReadScalingPolicy}))
	get := &structs.ScalingPolicySpecificRequest{ID: p.ID, QueryOptions: structs.QueryOptions{
		Region: "global", Namespace: structs.DefaultNamespace, AuthToken: token.SecretID}}

	var status structs.ScalingPolicyStatusResponse
	must.Error(t, msgpackrpc.CallWithCodec(codec, "Scaling.GetPolicyStatus", get, &status))
	var resp structs.SingleScalingPolicyResponse
	if err := msgpackrpc.CallWithCodec(codec, "Scaling.GetPolicy", get, &resp); err == nil {
		must.Nil(t, resp.Policy)
	}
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
		if ns == structs.AllNamespacesSentinel {
			reviewRed(t, "SR8-026", "the list of all namespaces ignores the job filter")
		}
		var resp structs.ScalingPolicyListResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Scaling.ListPolicies", &structs.ScalingPolicyListRequest{
			Job: a.Target[structs.ScalingTargetJob], QueryOptions: structs.QueryOptions{Region: "global", Namespace: ns}}, &resp))
		must.Len(t, 1, resp.Policies, must.Sprintf("namespace %q", ns))
		must.Eq(t, a.ID, resp.Policies[0].ID)
	}
}

// reviewRed skips a test that shows an open finding of the scheduler review.
// NORCA_REVIEW_RED=1 runs it.
func reviewRed(t *testing.T, id, line string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skipf("open finding %s: %s", id, line)
	}
}
