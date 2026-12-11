// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// counterSink records the counters of the global metrics sink by name.
type counterSink struct {
	metrics.BlackholeSink

	l      sync.Mutex
	counts map[string]float32
}

func (c *counterSink) IncrCounter(key []string, val float32) {
	c.l.Lock()
	defer c.l.Unlock()
	if c.counts == nil {
		c.counts = map[string]float32{}
	}
	c.counts[strings.Join(key, ".")] += val
}

func (c *counterSink) IncrCounterWithLabels(key []string, val float32, _ []metrics.Label) {
	c.IncrCounter(key, val)
}

// count returns the sum of the counters whose name ends with suffix.
func (c *counterSink) count(suffix string) float32 {
	c.l.Lock()
	defer c.l.Unlock()
	var n float32
	for k, v := range c.counts {
		if strings.HasSuffix(k, suffix) {
			n += v
		}
	}
	return n
}

// scaledTestJob is a job with a scaled group "web" that declares the given
// application values, and a policy that targets it when scaled is true.
func scaledTestJob(scaled bool, include ...string) *structs.Job {
	job := mock.MinJob()
	tg := job.TaskGroups[0]
	tg.Metrics = &structs.TaskGroupMetrics{Port: "http", Include: include}
	if scaled {
		tg.Scaling = &structs.ScalingPolicy{
			ID:      uuid.Generate(),
			Min:     1,
			Max:     5,
			Enabled: true,
			Type:    structs.ScalingPolicyTypeHorizontal,
			Policy:  map[string]any{"evaluation_interval": "10s"},
		}
		tg.Scaling.TargetTaskGroup(job, tg)
	}
	return job
}

func scaledKey(job *structs.Job) metricsstore.GroupKey {
	return metricsstore.GroupKey{Namespace: job.Namespace, Job: job.ID, Group: job.TaskGroups[0].Name}
}

func waitScaled(t *testing.T, s *Server, key metricsstore.GroupKey, want bool) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			if s.isScaledGroup(key) != want {
				return false
			}
			return s.metricsStore == nil || s.metricsStore.Scaled(key) == want
		}),
		wait.Timeout(5*time.Second),
		wait.Gap(20*time.Millisecond),
	), must.Sprintf("scaled %v: %v", key, want))
}

func TestServer_ScaledGroupsFollowPolicies(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	must.NotNil(t, s.metricsStore)

	job := scaledTestJob(true, "inflight")
	key := scaledKey(job)
	must.False(t, s.isScaledGroup(key))

	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
	waitScaled(t, s, key, true)

	// The policy is disabled by a new version of the job.
	disabled := job.Copy()
	disabled.TaskGroups[0].Scaling.Enabled = false
	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1001, nil, disabled))
	waitScaled(t, s, key, false)

	// And the policy goes with the job.
	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1002, nil, job))
	waitScaled(t, s, key, true)
	must.NoError(t, s.fsm.State().DeleteJob(1003, job.Namespace, job.ID))
	waitScaled(t, s, key, false)
}

func TestServer_ScaledGroupsWithoutStore(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	must.Nil(t, s.metricsStore)

	job := scaledTestJob(true, "inflight")
	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
	waitScaled(t, s, scaledKey(job), true)
}

func TestServer_ScaledGroupsNomadAPMAlias(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
		c.Autoscaler.APMs = []*autoscaler.PluginConfig{
			{Name: "usage", Driver: plugins.InternalAPMNomad},
			{Name: "prom", Driver: plugins.InternalAPMPrometheus},
		}
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	job := scaledTestJob(true, "inflight")
	job.TaskGroups[0].Scaling.Checks = []*structs.ScalingCheck{
		{Name: "alias", Source: "usage", Query: "taskgroup_avg_cpu/other/" + job.ID + "@" + job.Namespace},
		{Name: "prom", Source: "prom", Query: "up/third/" + job.ID + "@" + job.Namespace},
	}
	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
	key := scaledKey(job)
	waitScaled(t, s, key, true)
	waitScaled(t, s, metricsstore.GroupKey{Namespace: job.Namespace, Job: job.ID, Group: "other"}, true)
	must.False(t, s.isScaledGroup(metricsstore.GroupKey{Namespace: job.Namespace, Job: job.ID, Group: "third"}))
}

func TestServer_KeepScaledAppMetrics(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := &counterSink{}
	conf := metrics.DefaultConfig("")
	conf.EnableHostname = false
	conf.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(conf, sink)
	must.NoError(t, err)
	t.Cleanup(metrics.Shutdown)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	scaled := scaledTestJob(true, "inflight", "Bad-Name")
	unscaled := scaledTestJob(false, "inflight")
	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1000, nil, scaled))
	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1001, nil, unscaled))
	waitScaled(t, s, scaledKey(scaled), true)
	must.False(t, s.isScaledGroup(scaledKey(unscaled)))

	usage := func(job *structs.Job, samples int, app map[string]structs.AppUsageValue) *structs.TaskGroupUsage {
		return &structs.TaskGroupUsage{
			Namespace: job.Namespace, JobID: job.ID, TaskGroup: job.TaskGroups[0].Name,
			Allocs: 1, Samples: samples,
			CPUPercent: structs.TaskGroupUsageValue{Avg: 40, Max: 60},
			App:        app,
		}
	}
	app := func(names ...string) map[string]structs.AppUsageValue {
		m := map[string]structs.AppUsageValue{}
		for i, n := range names {
			m[n] = structs.AppUsageValue{Avg: float64(i + 1), Max: float64(i + 2), Samples: 3}
		}
		return m
	}

	t.Run("unscaled group keeps its usage and loses the application values", func(t *testing.T) {
		before := sink.count("bus.telemetry.unscaled_values")
		g := usage(unscaled, 5, app("inflight", "queue"))
		report := &structs.TaskGroupUsageReport{NodeID: "n1", Groups: []*structs.TaskGroupUsage{g}}
		s.keepScaledAppMetrics(report)
		must.Len(t, 1, report.Groups)
		must.MapEmpty(t, report.Groups[0].App)
		must.Eq(t, 5, report.Groups[0].Samples)
		must.Eq(t, structs.TaskGroupUsageValue{Avg: 40, Max: 60}, report.Groups[0].CPUPercent)
		must.Eq(t, before+2, sink.count("bus.telemetry.unscaled_values"))
	})

	t.Run("scaled group keeps the declared names only", func(t *testing.T) {
		before := sink.count("bus.telemetry.undeclared_app_metrics")
		unscaledBefore := sink.count("bus.telemetry.unscaled_values")
		g := usage(scaled, 5, app("inflight", "rogue", "Bad-Name"))
		report := &structs.TaskGroupUsageReport{NodeID: "n1", Groups: []*structs.TaskGroupUsage{g}}
		s.keepScaledAppMetrics(report)
		must.Len(t, 1, report.Groups)
		must.Eq(t, map[string]structs.AppUsageValue{"inflight": {Avg: 1, Max: 2, Samples: 3}}, report.Groups[0].App)
		must.Eq(t, 5, report.Groups[0].Samples)
		must.Eq(t, structs.TaskGroupUsageValue{Avg: 40, Max: 60}, report.Groups[0].CPUPercent)
		must.Eq(t, before+2, sink.count("bus.telemetry.undeclared_app_metrics"))
		must.Eq(t, unscaledBefore, sink.count("bus.telemetry.unscaled_values"))
	})

	t.Run("group with application values only", func(t *testing.T) {
		g := usage(scaled, 0, app("inflight", "rogue"))
		g.CPUPercent = structs.TaskGroupUsageValue{}
		other := usage(unscaled, 0, app("inflight"))
		other.CPUPercent = structs.TaskGroupUsageValue{}
		report := &structs.TaskGroupUsageReport{NodeID: "n1", Groups: []*structs.TaskGroupUsage{g, other}}
		s.keepScaledAppMetrics(report)
		must.Len(t, 2, report.Groups)
		must.Eq(t, 0, report.Groups[0].Samples)
		must.Eq(t, structs.TaskGroupUsageValue{}, report.Groups[0].CPUPercent)
		must.MapContainsKey(t, report.Groups[0].App, "inflight")
		must.MapLen(t, 1, report.Groups[0].App)
		must.MapEmpty(t, report.Groups[1].App)
		must.Eq(t, 0, report.Groups[1].Samples)
	})

	t.Run("group without application values is not touched", func(t *testing.T) {
		before := sink.count("bus.telemetry")
		g := usage(scaled, 5, nil)
		report := &structs.TaskGroupUsageReport{NodeID: "n1", Groups: []*structs.TaskGroupUsage{g, nil}}
		s.keepScaledAppMetrics(report)
		must.Len(t, 2, report.Groups)
		must.Eq(t, 5, report.Groups[0].Samples)
		must.Eq(t, before, sink.count("bus.telemetry"))
	})

	t.Run("the names of the current version of the job count", func(t *testing.T) {
		next := scaled.Copy()
		next.TaskGroups[0].Metrics.Include = []string{"queue"}
		must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1002, nil, next))
		g := usage(scaled, 5, app("inflight", "queue"))
		report := &structs.TaskGroupUsageReport{NodeID: "n1", Groups: []*structs.TaskGroupUsage{g}}
		s.keepScaledAppMetrics(report)
		must.MapLen(t, 1, report.Groups[0].App)
		must.MapContainsKey(t, report.Groups[0].App, "queue")
	})

	t.Run("a group without a metrics block declares nothing", func(t *testing.T) {
		next := scaled.Copy()
		next.TaskGroups[0].Metrics = nil
		must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1003, nil, next))
		g := usage(scaled, 5, app("inflight"))
		report := &structs.TaskGroupUsageReport{NodeID: "n1", Groups: []*structs.TaskGroupUsage{g}}
		s.keepScaledAppMetrics(report)
		must.Len(t, 1, report.Groups)
		must.MapEmpty(t, report.Groups[0].App)
		must.Eq(t, 5, report.Groups[0].Samples)
	})

	t.Run("a job the state does not have declares nothing", func(t *testing.T) {
		ghost := scaledTestJob(true, "inflight")
		s.scaledGroups.Store(&scaledSet{groups: map[metricsstore.GroupKey]struct{}{scaledKey(ghost): {}}})
		g := usage(ghost, 5, app("inflight"))
		report := &structs.TaskGroupUsageReport{NodeID: "n1", Groups: []*structs.TaskGroupUsage{g}}
		s.keepScaledAppMetrics(report)
		must.Len(t, 1, report.Groups)
		must.MapEmpty(t, report.Groups[0].App)
	})
}
