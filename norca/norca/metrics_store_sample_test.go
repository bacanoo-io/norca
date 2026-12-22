// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// scalingValues indexes the scaling gauges by metric and reason.
func scalingValues(gauges []metricsstore.Gauge) map[string]metricsstore.Gauge {
	out := map[string]metricsstore.Gauge{}
	for _, g := range gauges {
		key := g.Metric
		if g.Metric == metricsstore.MetricScalingHeld {
			key += "/" + g.Labels["reason"]
		}
		out[key] = g
	}
	return out
}

func TestScalingGauges(t *testing.T) {
	ci.Parallel(t)

	held := autoscaler.ScalingSample{
		PolicyID: "p1", Namespace: "default", Job: "shop", Group: "web",
		TargetRead: true, Desired: 4, Running: 3, Observed: pointer.Of(3.5), HoldReason: autoscaler.HoldCooldown,
	}

	// Held before the target was read: the hold only, the counts are unknown.
	early := autoscaler.ScalingSample{PolicyID: "p2", Namespace: "default", Job: "shop", Group: "web", HoldReason: autoscaler.HoldSchedule}
	earlyGauges, _ := scalingGauges([]autoscaler.ScalingSample{early}, nil)
	must.Len(t, 1, earlyGauges)
	must.Eq(t, metricsstore.MetricScalingHeld, earlyGauges[0].Metric)
	must.Eq(t, 1.0, earlyGauges[0].Value)

	// A held target: the counts, and the hold.
	gauges, prev := scalingGauges([]autoscaler.ScalingSample{held}, nil)
	got := scalingValues(gauges)
	must.Len(t, 4, gauges)
	must.Eq(t, 4.0, got[metricsstore.MetricScalingDesired].Value)
	must.Eq(t, 3.0, got[metricsstore.MetricScalingRunning].Value)
	must.Eq(t, 3.5, got[metricsstore.MetricScalingObserved].Value)
	must.Eq(t, 1.0, got[metricsstore.MetricScalingHeld+"/cooldown"].Value)
	must.Eq(t, map[string]string{
		"ns": "default", "job": "shop", "group": "web", "policy": "p1", "kind": "", "name": "",
	}, got[metricsstore.MetricScalingDesired].Labels)
	must.Eq(t, "cooldown", got[metricsstore.MetricScalingHeld+"/cooldown"].Labels["reason"])
	must.Eq(t, map[string][]string{"p1": {"cooldown"}}, prev)

	// The next sample after the hold ended: the hold is 0.
	free := held
	free.HoldReason = ""
	gauges, prev = scalingGauges([]autoscaler.ScalingSample{free}, prev)
	got = scalingValues(gauges)
	must.Len(t, 4, gauges)
	must.Eq(t, 0.0, got[metricsstore.MetricScalingHeld+"/cooldown"].Value)
	must.SliceEmpty(t, mapKeys(prev))

	// The one after: no hold gauge.
	gauges, prev = scalingGauges([]autoscaler.ScalingSample{free}, prev)
	must.Len(t, 3, gauges)
	_, ok := scalingValues(gauges)[metricsstore.MetricScalingHeld+"/cooldown"]
	must.False(t, ok)

	// A change of the reason ends the old hold and starts the new one.
	prev = map[string][]string{"p1": {"cooldown"}}
	other := held
	other.HoldReason = autoscaler.HoldGate
	gauges, prev = scalingGauges([]autoscaler.ScalingSample{other}, prev)
	got = scalingValues(gauges)
	must.Eq(t, 0.0, got[metricsstore.MetricScalingHeld+"/cooldown"].Value)
	must.Eq(t, 1.0, got[metricsstore.MetricScalingHeld+"/gate"].Value)
	must.Eq(t, map[string][]string{"p1": {"gate"}}, prev)

	// Observed only when known.
	unknown := free
	unknown.Observed = nil
	gauges, _ = scalingGauges([]autoscaler.ScalingSample{unknown}, nil)
	_, ok = scalingValues(gauges)[metricsstore.MetricScalingObserved]
	must.False(t, ok)
	must.Len(t, 2, gauges)

	// A custom object target carries its kind and name.
	object := free
	object.Kind, object.Name = "db.example.com/PostgresCluster", "billing"
	gauges, _ = scalingGauges([]autoscaler.ScalingSample{object}, nil)
	labels := scalingValues(gauges)[metricsstore.MetricScalingDesired].Labels
	must.Eq(t, "db.example.com/PostgresCluster", labels["kind"])
	must.Eq(t, "billing", labels["name"])

	// A policy that is gone leaves no hold to end.
	gauges, prev = scalingGauges(nil, map[string][]string{"p1": {"cooldown"}})
	must.SliceEmpty(t, gauges)
	must.MapEmpty(t, prev)
}

// A stopped allocation holds its room until its client reports the end, for the
// scheduler and in the gauges of the cluster and the node group.
func TestSampleCapacity_StoppedAllocation(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	node := mock.Node()
	must.NoError(t, s.State().UpsertNode(structs.MsgTypeTestSetup, 100, node))

	for i, tc := range []struct {
		desired, client string
		counts          bool
	}{
		{structs.AllocDesiredStatusRun, structs.AllocClientStatusRunning, true},
		{structs.AllocDesiredStatusStop, structs.AllocClientStatusRunning, true},
		{structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete, false},
		{structs.AllocDesiredStatusRun, structs.AllocClientStatusFailed, false},
	} {
		alloc := mock.Alloc()
		alloc.NodeID, alloc.DesiredStatus, alloc.ClientStatus = node.ID, tc.desired, tc.client
		must.NoError(t, s.State().UpsertAllocs(structs.MsgTypeTestSetup, uint64(200+2*i), []*structs.Allocation{alloc}))
		snap, err := s.State().Snapshot()
		must.NoError(t, err)
		cluster, _, err := s.sampleCapacity(snap, &metricsstore.LiveUsage{})
		must.NoError(t, err)
		var want [3]float64
		if tc.counts {
			r := alloc.ComparableResources()
			want = [3]float64{float64(r.Flattened.Cpu.CpuShares), float64(r.Flattened.Memory.MemoryMB), float64(r.Shared.DiskMB)}
		}
		got := cluster[[3]string{node.Datacenter, node.NodePool, ""}]
		must.Eq(t, want, [3]float64{got.allocCPU, got.allocMemory, got.allocDisk}, must.Sprintf("%s/%s", tc.desired, tc.client))
		must.NoError(t, s.State().DeleteEval(uint64(201+2*i), nil, []string{alloc.ID}, false))
	}

	// During an update a stopped allocation and its replacement both count. Together they
	// exceed the node, which counts at most what it offers.
	total := node.ComparableResources()
	total.Subtract(node.ComparableReservedResources())
	old, next := mock.Alloc(), mock.Alloc()
	old.NodeID, next.NodeID = node.ID, node.ID
	old.DesiredStatus, old.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusRunning
	for _, alloc := range []*structs.Allocation{old, next} {
		alloc.AllocatedResources.Tasks["web"].Cpu.CpuShares = total.Flattened.Cpu.CpuShares * 9 / 10
		alloc.AllocatedResources.Tasks["web"].Memory.MemoryMB = total.Flattened.Memory.MemoryMB * 9 / 10
		alloc.AllocatedResources.Shared.DiskMB = total.Shared.DiskMB * 9 / 10
	}
	empty := mock.Node()
	must.NoError(t, s.State().UpsertNode(structs.MsgTypeTestSetup, 300, empty))
	must.NoError(t, s.State().UpsertAllocs(structs.MsgTypeTestSetup, 301, []*structs.Allocation{old, next}))
	snap, err := s.State().Snapshot()
	must.NoError(t, err)
	cluster, _, err := s.sampleCapacity(snap, &metricsstore.LiveUsage{})
	must.NoError(t, err)
	got := cluster[[3]string{node.Datacenter, node.NodePool, ""}]
	must.Eq(t, [3]float64{got.cpu / 2, got.memory / 2, got.disk / 2}, [3]float64{got.allocCPU, got.allocMemory, got.allocDisk})
}

func mapKeys(m map[string][]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Only the leader samples the scaling series: its autoscaler holds the
// evaluations, and a follower writes none.
func TestMetricsStoreSample_ScalingSeriesLeaderOnly(t *testing.T) {
	ci.Parallel(t)

	cb := func(c *Config) {
		enableMetricsStore(t)(c)
		testAutoscalerConfig(c)
		c.BootstrapExpect = 3
	}
	s1, cleanup1 := TestServer(t, cb)
	defer cleanup1()
	s2, cleanup2 := TestServer(t, cb)
	defer cleanup2()
	s3, cleanup3 := TestServer(t, cb)
	defer cleanup3()
	servers := []*Server{s1, s2, s3}
	TestJoin(t, servers...)
	testutil.WaitForLeader(t, s1.RPC)

	var leader *Server
	var followers []*Server
	testutil.WaitForResult(func() (bool, error) {
		leader, followers = nil, nil
		for _, s := range servers {
			if s.IsLeader() {
				leader = s
			} else {
				followers = append(followers, s)
			}
		}
		return leader != nil && len(followers) == 2, fmt.Errorf("no leader yet")
	}, func(err error) { must.NoError(t, err) })

	job, policy := mock.JobWithScalingPolicy()
	job.TaskGroups[0].Count = 1
	policy.Min, policy.Max = 1, 5
	policy.Policy = fixedValuePolicy(3)
	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, leader), "Job.Register", &structs.JobRegisterRequest{
		Job:          job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &resp))

	hasScaling := func(s *Server) bool {
		for _, g := range s.metricsStore.Gauges() {
			if g.Metric == metricsstore.MetricScalingDesired {
				return true
			}
		}
		return false
	}
	testutil.WaitForResult(func() (bool, error) {
		if !hasScaling(leader) {
			return false, fmt.Errorf("the leader has no scaling series yet")
		}
		return true, nil
	}, func(err error) { must.NoError(t, err) })

	// A follower has sampled by now, and has none of them.
	for _, f := range followers {
		testutil.WaitForResult(func() (bool, error) {
			if len(f.metricsStore.Gauges()) == 0 {
				return false, fmt.Errorf("the follower has not sampled yet")
			}
			return true, nil
		}, func(err error) { must.NoError(t, err) })
		must.False(t, hasScaling(f))
		gauges, err := f.sampleGauges(time.Now())
		must.NoError(t, err)
		for _, g := range gauges {
			must.False(t, metricsstore.SingleValueGauge(g.Metric), must.Sprintf("%s on a follower", g.Metric))
		}
	}
}
