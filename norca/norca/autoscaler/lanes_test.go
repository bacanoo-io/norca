// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// slowAPM is a source that takes a while for each query. It counts them.
type slowAPM struct {
	wait    atomic.Int64 // time.Duration
	queries atomic.Int64
}

func newSlowAPM(wait time.Duration) *slowAPM {
	s := &slowAPM{}
	s.wait.Store(int64(wait))
	return s
}

func (s *slowAPM) Query(string, sdk.TimeRange) (sdk.TimestampedMetrics, error) {
	s.queries.Add(1)
	time.Sleep(time.Duration(s.wait.Load()))
	return sdk.TimestampedMetrics{{Timestamp: time.Now(), Value: 50}}, nil
}

func (s *slowAPM) QueryMultiple(q string, r sdk.TimeRange) ([]sdk.TimestampedMetrics, error) {
	m, err := s.Query(q, r)
	return []sdk.TimestampedMetrics{m}, err
}

// lanesHarness runs policies of several sources by the clock of a synctest
// bubble.
type lanesHarness struct {
	t      *testing.T
	store  *state.StateStore
	index  uint64
	log    *lockedBuffer
	runner *runner
}

type lockedBuffer struct {
	l   sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.l.Lock()
	defer b.l.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) count(text string) int {
	b.l.Lock()
	defer b.l.Unlock()
	return strings.Count(b.buf.String(), text)
}

func newLanesHarness(t *testing.T, sources map[string]*slowAPM) *lanesHarness {
	h := &lanesHarness{t: t, store: state.TestStateStore(t), index: 1000, log: &lockedBuffer{}}
	cfg := DefaultConfig()
	cfg.Enabled, cfg.MinEvalInterval = true, time.Second
	deps := &Deps{
		State:  func() *state.StateStore { return h.store },
		Scaler: &fakeScaler{t: t, store: h.store, clock: &fakeClock{now: time.Now()}},
		Now:    time.Now,
	}
	logger := hclog.New(&hclog.LoggerOptions{Level: hclog.Info, Output: h.log})
	host, err := newPluginHost(logger, cfg, deps, nil)
	must.NoError(t, err)
	for name, source := range sources {
		host.apms[name] = source
	}
	h.runner = newRunner(logger, cfg, deps, time.Now, host)
	return h
}

// addPolicy adds a job with a policy that is evaluated every second, whose
// checks each have a query of their own, and returns the ID of the policy.
func (h *lanesHarness) addPolicy(source string, checks int, change func(*structs.ScalingPolicy)) string {
	h.t.Helper()
	job, policy := mock.JobWithScalingPolicy()
	job.TaskGroups[0].Count = 1
	policy.Engine, policy.Min, policy.Max = structs.ScalingPolicyEngineBuiltin, 1, 10
	policy.Policy, policy.EvaluationInterval, policy.Cooldown = nil, time.Second, time.Minute
	for i := range checks {
		policy.Checks = append(policy.Checks, &structs.ScalingCheck{
			Name: fmt.Sprintf("c%d", i), Source: source, Query: fmt.Sprintf("q%d", i),
			Strategy: "target-value", StrategyConfig: map[string]string{"target": "50"},
		})
	}
	if change != nil {
		change(policy)
	}
	h.index++
	must.NoError(h.t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))
	a := mock.Alloc()
	a.Job, a.JobID, a.Namespace, a.TaskGroup = job, job.ID, job.Namespace, job.TaskGroups[0].Name
	a.ClientStatus = structs.AllocClientStatusRunning
	h.index++
	must.NoError(h.t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.index, []*structs.Allocation{a}))
	return policy.ID
}

// run runs the runner for a time, and waits for the queries that it left.
func (h *lanesHarness) run(d time.Duration) {
	ctx, cancel := context.WithTimeout(h.t.Context(), d)
	defer cancel()
	h.runner.run(ctx)
	time.Sleep(time.Hour)
}

// Policies whose source answers slowly wait for each other. A policy with
// another source, and one of the built-in source, are evaluated in time.
func TestRunner_SlowSourceDelaysItsPoliciesOnly(t *testing.T) {
	for _, tc := range []struct {
		name             string
		policies, checks int
	}{
		{"none", 0, 0},
		{"many policies", 60, 1},
		{"many checks", 10, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slow, fast := newSlowAPM(time.Second), newSlowAPM(0)
				h := newLanesHarness(t, map[string]*slowAPM{"slow": slow, "fast": fast})
				for range tc.policies {
					h.addPolicy("slow", tc.checks, nil)
				}
				h.addPolicy("fast", 1, nil)
				h.run(20 * time.Second)

				must.GreaterEq(t, 18, fast.queries.Load())
				if tc.policies > 0 {
					// As many at once as the lane may run.
					must.Between(t, 180, slow.queries.Load(), 210)
				}
			})
		})
	}
}

// The lane of a policy is the set of the plugins that answer from another
// process.
func TestRunner_LaneName(t *testing.T) {
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), func(c *Config) {
		c.APMs = []*PluginConfig{{Name: "usage", Driver: plugins.InternalAPMNomad}}
		c.Strategies = []*PluginConfig{{Name: "aim", Driver: plugins.InternalStrategyTargetValue}}
	})
	check := func(source, strategy string) *sdk.ScalingPolicyCheck {
		return &sdk.ScalingPolicyCheck{Source: source, Strategy: &sdk.ScalingPolicyStrategy{Name: strategy}}
	}
	for _, tc := range []struct {
		name   string
		checks []*sdk.ScalingPolicyCheck
		want   string
	}{
		{"no check", nil, "built-in"},
		{"built-in sources and strategies", []*sdk.ScalingPolicyCheck{
			check(plugins.InternalAPMNomad, "target-value"), check(plugins.InternalAPMNorca, "threshold"), check("usage", "aim"),
		}, "built-in"},
		{"a strategy that asks no source", []*sdk.ScalingPolicyCheck{check("", "fixed-value")}, "built-in"},
		{"one source, twice", []*sdk.ScalingPolicyCheck{check("prom", "target-value"), check("prom", "threshold")}, "prom"},
		{"in any order", []*sdk.ScalingPolicyCheck{check("prom", "target-value"), check("apm", "own")}, "apm, own, prom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, h.runner.laneName(&sdk.ScalingPolicy{Checks: tc.checks}))
		})
	}
}

// An evaluation asks slow sources for a minute. The checks that are left then
// have failed.
func TestRunner_EvaluationLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := newSlowAPM(9 * time.Second)
		h := newLanesHarness(t, map[string]*slowAPM{"slow": slow})
		id := h.addPolicy("slow", 20, func(p *structs.ScalingPolicy) { p.EvaluationInterval = 5 * time.Second })
		h.run(68 * time.Second) // it begins in the first 5 seconds and lasts 63

		// The seventh query begins after 54 seconds.
		must.Eq(t, 7, slow.queries.Load())
		status := h.runner.status.get(id)
		must.NotNil(t, status)
		failed := 0
		for _, check := range status.Checks {
			if strings.Contains(check.SkippedFor, errEvaluationLimit.Error()) {
				failed++
			}
		}
		must.Eq(t, 13, failed)
	})
}

// A policy that waits for longer than its interval is held for that in its
// status, and the log tells it once for the lane, and when it is over.
func TestRunner_LatePolicies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := newSlowAPM(8 * time.Second)
		h := newLanesHarness(t, map[string]*slowAPM{"slow": slow})
		var ids []string
		for range 40 {
			ids = append(ids, h.addPolicy("slow", 1, nil))
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { h.runner.run(ctx); close(done) }()

		time.Sleep(10*time.Second + time.Millisecond)
		synctest.Wait()
		waiting := 0
		for _, id := range ids {
			if e := h.runner.status.get(id); e != nil && e.HoldReason == HoldWaiting {
				must.StrContains(t, e.Message, "(slow)")
				waiting++
			}
		}
		must.Eq(t, 20, waiting)

		time.Sleep(2 * time.Minute)
		must.Eq(t, 1, h.log.count("scaling policies are evaluated late"))
		must.Eq(t, 0, h.log.count("in time again"))

		slow.wait.Store(0)
		time.Sleep(time.Minute)
		must.Eq(t, 1, h.log.count("scaling policies are evaluated late"))
		must.Eq(t, 1, h.log.count("in time again"))
		cancel()
		<-done
	})
}

// A policy that changes its source while it waits goes to the queue of the
// lane of the new one, and one that is removed leaves its queue.
func TestRunner_QueuedPolicyChanges(t *testing.T) {
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	id := h.policyID()
	h.runner.enqueueDue(h.clock.Now().Add(time.Hour))
	must.Eq(t, []string{id}, h.runner.lanes["fake"].queue)
	must.Eq(t, 1, h.runner.queueLen.Load())

	changed := h.job.Copy()
	changed.TaskGroups[0].Scaling.Policy = map[string]any{"check": []any{map[string]any{"cpu": []any{map[string]any{
		"source": plugins.InternalAPMNomad, "query": "avg_cpu",
		"strategy": []any{map[string]any{"target-value": []any{map[string]any{"target": 50}}}},
	}}}}}
	h.index++
	must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, changed))
	h.sync()
	must.SliceEmpty(t, h.runner.lanes["fake"].queue)
	must.Eq(t, 0, h.runner.queueLen.Load())

	h.runner.enqueueDue(h.clock.Now().Add(time.Hour))
	must.Eq(t, []string{id}, h.runner.lanes["built-in"].queue)
	h.runner.reconcile(&policyList{}, h.clock.Now())
	must.SliceEmpty(t, h.runner.lanes["built-in"].queue)
	must.Eq(t, 0, h.runner.queueLen.Load())
}
