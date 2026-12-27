// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// simTarget is the load one instance is meant to carry in the simulations:
// the target of the check of targetValuePolicy.
const simTarget = 50

// simStep is the time between two evaluations of a simulation: the
// evaluation interval of targetValuePolicy.
const simStep = 10 * time.Second

// simAlloc is an allocation of the simulated group.
type simAlloc struct {
	id string
	// isRunning and isMigrating follow what the store holds; a stopped
	// allocation is removed from the simulation.
	isRunning   bool
	isMigrating bool
	// runAt is when a pending allocation starts to run.
	runAt time.Time
}

// simGroup plays the scheduler and the clients for the job of a harness: it
// keeps as many allocations as the count of the group asks for, runs them
// after a start delay, and lets a test drain, stop or lose them. The value
// of the harness APM is the load divided by the running allocations: what
// every instance shows when they share the load.
type simGroup struct {
	t *testing.T
	h *harness

	// load is the total load on the group, in the unit of simTarget.
	load float64

	// startDelay is how long an allocation is pending before it runs.
	startDelay time.Duration

	// capacity is the most allocations that can run (0: no limit); those
	// beyond it stay pending, as work that waits for a node.
	capacity int

	// stuck is how many of the allocations placed next never run.
	stuck int

	allocs []*simAlloc

	// seen is the number of scaling requests already checked by run, and
	// unsettledSince when run first saw the group not settled (zero while
	// it is settled).
	seen           int
	unsettledSince time.Time
}

// newSimGroup returns the simulation of a harness whose group runs count
// allocations and carries the load.
func newSimGroup(t *testing.T, h *harness, count int, load float64) *simGroup {
	t.Helper()
	g := &simGroup{t: t, h: h, load: load}

	existing, err := h.store.AllocsByJob(nil, h.job.Namespace, h.job.ID, false)
	must.NoError(t, err)
	for _, a := range existing {
		g.allocs = append(g.allocs, &simAlloc{id: a.ID, isRunning: true})
	}
	h.setCount(count)
	for len(g.allocs) < count {
		g.allocs = append(g.allocs, &simAlloc{id: h.addAlloc(structs.AllocClientStatusRunning), isRunning: true})
	}

	h.apm.valueFn = func() float64 {
		running := g.running()
		if running == 0 {
			return 0
		}
		return g.load / float64(running)
	}
	return g
}

func (g *simGroup) desired() int {
	g.t.Helper()
	job, err := g.h.store.JobByID(nil, g.h.job.Namespace, g.h.job.ID)
	must.NoError(g.t, err)
	return job.TaskGroups[0].Count
}

func (g *simGroup) running() int {
	n := 0
	for _, a := range g.allocs {
		if a.isRunning {
			n++
		}
	}
	return n
}

// stop ends the allocation at index i: complete, or lost with its node.
func (g *simGroup) stop(i int, clientStatus string) {
	g.t.Helper()
	a := g.allocs[i]
	g.h.updateAlloc(a.id, func(stored *structs.Allocation) {
		stored.DesiredStatus = structs.AllocDesiredStatusStop
		if clientStatus == structs.AllocClientStatusLost {
			stored.ClientStatus = clientStatus
		}
	})
	if clientStatus != structs.AllocClientStatusLost {
		g.h.setClientStatus(a.id, clientStatus)
	}
	g.allocs = append(g.allocs[:i], g.allocs[i+1:]...)
}

// reconcile does what the scheduler and the clients do between two
// evaluations: pending allocations whose start delay passed run (up to the
// capacity), missing allocations are placed as pending, surplus ones stop.
func (g *simGroup) reconcile() {
	g.t.Helper()
	now := g.h.clock.Now()

	for _, a := range g.allocs {
		if a.isRunning || a.runAt.After(now) {
			continue
		}
		if g.capacity > 0 && g.running() >= g.capacity {
			continue
		}
		g.h.setClientStatus(a.id, structs.AllocClientStatusRunning)
		a.isRunning = true
	}

	desired := g.desired()
	for len(g.allocs) < desired {
		id := g.h.addAlloc(structs.AllocClientStatusPending)
		runAt := now.Add(g.startDelay)
		if g.stuck > 0 {
			g.stuck--
			runAt = now.Add(365 * 24 * time.Hour)
		}
		g.allocs = append(g.allocs, &simAlloc{id: id, runAt: runAt})
	}
	for len(g.allocs) > desired {
		g.stop(len(g.allocs)-1, structs.AllocClientStatusComplete)
	}
}

// drain marks n running allocations to migrate, as a node drain does.
func (g *simGroup) drain(n int) {
	g.t.Helper()
	for _, a := range g.allocs {
		if n == 0 {
			return
		}
		if !a.isRunning || a.isMigrating {
			continue
		}
		g.h.updateAlloc(a.id, func(stored *structs.Allocation) {
			stored.DesiredTransition.Migrate = pointer.Of(true)
		})
		a.isMigrating = true
		n--
	}
}

// stopMigrating stops the allocations marked by drain; reconcile then places
// their replacements.
func (g *simGroup) stopMigrating() {
	g.t.Helper()
	for i := len(g.allocs) - 1; i >= 0; i-- {
		if g.allocs[i].isMigrating {
			g.stop(i, structs.AllocClientStatusComplete)
		}
	}
}

// lose loses n running allocations with their node.
func (g *simGroup) lose(n int) {
	g.t.Helper()
	for i := len(g.allocs) - 1; i >= 0 && n > 0; i-- {
		if g.allocs[i].isRunning {
			g.stop(i, structs.AllocClientStatusLost)
			n--
		}
	}
}

// run lets the time pass: at every step the scheduler and the clients act,
// then the policy is evaluated. It checks the two rules of the decision
// model on every scaling request that is made:
//
//   - a request changes the count (nothing is asked again);
//   - the count is lowered only for a group that runs what was asked for and
//     has nothing migrating, unless it has been unsettled for longer than the
//     settle timeout.
func (g *simGroup) run(d time.Duration) {
	g.t.Helper()
	for elapsed := time.Duration(0); elapsed < d; elapsed += simStep {
		g.reconcile()

		desired, running := g.desired(), g.running()
		isSettled := running >= desired
		for _, a := range g.allocs {
			if a.isMigrating {
				isSettled = false
			}
		}
		now := g.h.clock.Now()
		switch {
		case isSettled:
			g.unsettledSince = time.Time{}
		case g.unsettledSince.IsZero():
			g.unsettledSince = now
		}
		var unsettledFor time.Duration
		if !isSettled {
			unsettledFor = now.Sub(g.unsettledSince)
		}

		must.NoError(g.t, g.h.evaluate())

		reqs := g.h.scaler.requests()
		for _, req := range reqs[g.seen:] {
			must.NotNil(g.t, req.Count)
			count := int(*req.Count)
			must.NotEq(g.t, desired, count, must.Sprintf("at %s: the count %d was asked again", now.Format(time.TimeOnly), desired))
			if count < desired && !isSettled {
				must.GreaterEq(g.t, g.h.cfg.SettleTimeout, unsettledFor, must.Sprintf(
					"at %s: scaled down from %d to %d while %d ran, unsettled for %s",
					now.Format(time.TimeOnly), desired, count, running, unsettledFor))
			}
		}
		g.seen = len(reqs)

		g.h.clock.Advance(simStep)
	}
}

// counts returns the counts of the scaling requests made so far.
func (g *simGroup) counts() []int {
	reqs := g.h.scaler.requests()
	counts := make([]int, 0, len(reqs))
	for _, req := range reqs {
		counts = append(counts, int(*req.Count))
	}
	return counts
}

// simHarness returns a harness whose policy scales between 1 and 20 with a
// short cooldown after a scale up, and the given settle timeout.
func simHarness(t *testing.T, settleTimeout time.Duration) *harness {
	t.Helper()
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin,
		targetValuePolicy(map[string]interface{}{"cooldown_on_scale_up": "20s"}),
		func(cfg *Config) { cfg.SettleTimeout = settleTimeout })

	job, err := h.store.JobByID(nil, h.job.Namespace, h.job.ID)
	must.NoError(t, err)
	job = job.Copy()
	job.TaskGroups[0].Scaling.Max = 20
	h.index++
	must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))
	h.sync()
	return h
}

// TestRunner_Evaluate_Simulation plays the cases in which the count of a
// group, what runs of it and what its values were measured on differ: the
// scale ups and scale downs must be those the load asks for, each made once.
func TestRunner_Evaluate_Simulation(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name          string
		settleTimeout time.Duration
		count         int
		load          float64
		play          func(g *simGroup)
		expected      []int
	}{
		{
			// The load of 2 instances grows to that of 10. The 8 new
			// allocations take 40s to run; the policy is evaluated every 10s
			// and its cooldown after a scale up is 20s.
			name:  "a load step is answered once while the allocations start",
			count: 2,
			load:  2 * simTarget,
			play: func(g *simGroup) {
				g.startDelay = 40 * time.Second
				g.run(time.Minute)
				g.load = 10 * simTarget
				g.run(3 * time.Minute)
			},
			expected: []int{10},
		},
		{
			name:  "more load while the allocations start is answered with the difference",
			count: 2,
			load:  2 * simTarget,
			play: func(g *simGroup) {
				g.startDelay = time.Minute
				g.load = 6 * simTarget
				g.run(30 * time.Second)
				g.load = 12 * simTarget
				g.run(4 * time.Minute)
			},
			expected: []int{6, 12},
		},
		{
			// Two of six allocations are drained under a steady load: first
			// marked, then stopped, their replacements start 30s later.
			name:  "a drain under a steady load changes nothing",
			count: 6,
			load:  6 * simTarget,
			play: func(g *simGroup) {
				g.startDelay = 30 * time.Second
				g.run(time.Minute)
				g.drain(2)
				g.run(20 * time.Second)
				g.stopMigrating()
				g.run(3 * time.Minute)
			},
			expected: []int{},
		},
		{
			name:  "a lost node under a steady load changes nothing",
			count: 6,
			load:  6 * simTarget,
			play: func(g *simGroup) {
				g.startDelay = 30 * time.Second
				g.run(time.Minute)
				g.lose(2)
				g.run(3 * time.Minute)
			},
			expected: []int{},
		},
		{
			// The load falls to that of 2 instances at the moment a node is
			// lost: the scale down waits for the replacements, then is made
			// once (run checks that it did not come before).
			name:  "a scale down waits until the replacements run",
			count: 6,
			load:  6 * simTarget,
			play: func(g *simGroup) {
				g.startDelay = time.Minute
				g.run(time.Minute)
				g.lose(2)
				g.load = 2 * simTarget
				g.run(5 * time.Minute)
			},
			expected: []int{2},
		},
		{
			// Six are asked for and only four can run; the load is that of
			// three. The two that wait hold the scale down until the settle
			// timeout, not longer.
			name:          "a count that never comes to run holds a scale down until the settle timeout",
			settleTimeout: 2 * time.Minute,
			count:         4,
			load:          3 * simTarget,
			play: func(g *simGroup) {
				g.capacity = 4
				g.h.setCount(6)
				g.run(110 * time.Second)
				must.Len(g.t, 0, g.counts(), must.Sprint("scaled down before the settle timeout"))
				g.run(2 * time.Minute)
			},
			expected: []int{3},
		},
		{
			name:  "a settled group is scaled down at once",
			count: 6,
			load:  3 * simTarget,
			play: func(g *simGroup) {
				g.run(30 * time.Second)
			},
			expected: []int{3},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			settleTimeout := tt.settleTimeout
			if settleTimeout == 0 {
				settleTimeout = DefaultSettleTimeout
			}
			g := newSimGroup(t, simHarness(t, settleTimeout), tt.count, tt.load)
			tt.play(g)

			must.Eq(t, tt.expected, g.counts())
			// In the end the group is asked to run what the load needs.
			must.Eq(t, int(g.load/simTarget), g.desired())
		})
	}
}

// A check whose values come from a plugin is taken per instance of what runs
// now: with two of four running at twice the target, the four that were
// asked for are what the load needs.
func TestRunner_Evaluate_NoRequestForWhatIsOnItsWay(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)

	// 2 running at 100 against a target of 50, and 4 already asked for.
	h.setCount(4)
	h.addAlloc(structs.AllocClientStatusPending)
	h.addAlloc(structs.AllocClientStatusPending)

	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests())
}

// A result below the count that was asked for is a scale down, whatever runs:
// it must not be made as a "scale up" from the running count.
func TestRunner_Evaluate_UpNeverLowersTheCount(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)

	// 2 running at 75: the load needs 3. 6 were asked for, 4 are starting.
	h.apm.value = 75
	h.setCount(6)
	for range 4 {
		h.addAlloc(structs.AllocClientStatusPending)
	}

	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests(), must.Sprint("the count was lowered while allocations were starting"))
}

func TestRunner_LoadCheckRunners_Scope(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.withUsage(time.Minute)
	host := h.runner.host
	host.apms["fake"] = h.apm

	check := func(source, query, strategy string) *sdk.ScalingPolicyCheck {
		return &sdk.ScalingPolicyCheck{
			Name:     "check",
			Source:   source,
			Query:    query,
			Strategy: &sdk.ScalingPolicyStrategy{Name: strategy},
		}
	}
	groupTarget := &sdk.ScalingPolicyTarget{Config: map[string]string{
		sdk.TargetConfigKeyNamespace: "default",
		sdk.TargetConfigKeyJob:       "shop",
		sdk.TargetConfigKeyTaskGroup: "web",
	}}

	tests := []struct {
		name     string
		policyID string
		check    *sdk.ScalingPolicyCheck
		expected valueScope
	}{
		{
			name:     "a plugin's value is per instance of what runs",
			check:    check("fake", "cpu", plugins.InternalStrategyTargetValue),
			expected: valueScopeRunning,
		},
		{
			name:     "the usage of the own group is per instance of the window",
			check:    check(plugins.InternalAPMNomad, MetricCPU, plugins.InternalStrategyTargetValue),
			expected: valueScopeWindow,
		},
		{
			name:     "a sum of the usage is used as it is",
			check:    check(plugins.InternalAPMNomad, "taskgroup_sum_cpu-allocated", plugins.InternalStrategyTargetValue),
			expected: valueScopeUnknown,
		},
		{
			name:     "the capacity of the cluster says nothing of a task group",
			check:    check(plugins.InternalAPMNorca, "cluster.cpu_allocated", plugins.InternalStrategyThreshold),
			expected: valueScopeUnknown,
		},
		{
			name:     "the capacity of the cluster is the use of a node group's nodes",
			policyID: nodeGroupPolicyPrefix + "workers-a",
			check:    check(plugins.InternalAPMNorca, "cluster.cpu_allocated", plugins.InternalStrategyTargetValue),
			expected: valueScopeRunning,
		},
		{
			name:     "a value handed on as the count is used as it is",
			check:    check("fake", "wanted", plugins.InternalStrategyPassThrough),
			expected: valueScopeUnknown,
		},
		{
			name:     "a fixed value has no measured value",
			check:    check("", "", plugins.InternalStrategyFixedValue),
			expected: valueScopeUnknown,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := &sdk.ScalingPolicy{
				ID:     tt.policyID,
				Checks: []*sdk.ScalingPolicyCheck{tt.check},
				Target: groupTarget,
			}
			runners, err := h.runner.loadCheckRunners(policy, targetKey{}, nil, nil)
			must.NoError(t, err)
			must.Len(t, 1, runners)
			runner, ok := runners[0].(*checkRunner)
			must.True(t, ok)
			must.Eq(t, tt.expected, runner.scope)
		})
	}
}

// The usage the clients report is an average over the query window, so it is
// laid on the average number of instances that ran in that window. Two of six
// allocations stopped at half of the window (a drain): the four that stay
// carry 75 each instead of 50, the reports average to 60 over 5 instances,
// and that is the 50 the six that were asked for will show: nothing to do.
//
// Taken on the 4 that run at the moment of the evaluation, the same 60 would
// ask for 5, a "scale up" from 4 that lowers the count from 6 during the
// drain.
func TestRunner_Evaluate_DrainWithinTheWindow(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy(MetricCPU, 50), nil)
	collector := h.withUsage(time.Minute)
	group := h.job.TaskGroups[0].Name
	start := h.clock.Now()

	// Six run; the harness made two of them.
	h.setCount(6)
	var drained []string
	for i := range 4 {
		id := h.addAlloc(structs.AllocClientStatusRunning)
		if i < 2 {
			drained = append(drained, id)
		}
	}

	// First half of the window: six at 50%.
	h.clock.Advance(30 * time.Second)
	collector.record(h.clock.Now(), usageReport(h.job.ID, group, 60, 50, 100))

	// Two stop; their replacements are placed and have not started.
	for _, id := range drained {
		h.finishAlloc(id, start.Add(-time.Hour), h.clock.Now())
		h.addAlloc(structs.AllocClientStatusPending)
	}

	// Second half: four at 75%.
	h.clock.Advance(30 * time.Second)
	collector.record(h.clock.Now(), usageReport(h.job.ID, group, 40, 75, 100))

	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests())
}

// Every evaluation leaves its status: what the checks read and asked for,
// and why nothing was done when nothing was.
func TestRunner_Evaluate_Status(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name string
		// policy is added to the policy document of the harness, and setup
		// prepares the harness, whose group asks for 2 and runs 2 at 100
		// against a target of 50.
		policy           map[string]interface{}
		setup            func(h *harness)
		expectedOutcome  string
		expectedHold     string
		expectedCount    int64
		expectedDir      string
		expectedDesired  int64
		expectedRunning  int64
		expectedCheckDir string
	}{
		{
			name:             "scaled",
			setup:            func(h *harness) {},
			expectedOutcome:  OutcomeScaled,
			expectedCount:    4,
			expectedDir:      "up",
			expectedDesired:  2,
			expectedRunning:  2,
			expectedCheckDir: "up",
		},
		{
			name:             "nothing to do",
			setup:            func(h *harness) { h.apm.value = 50 },
			expectedOutcome:  OutcomeNone,
			expectedDir:      "none",
			expectedDesired:  2,
			expectedRunning:  2,
			expectedCheckDir: "none",
		},
		{
			name: "held in the cooldown after a change",
			setup: func(h *harness) {
				h.addEvent(h.clock.Now().Add(-10*time.Second), 1, pointer.Of(int64(2)), builtinMeta(), false)
			},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldCooldown,
			expectedDir:     "none",
			expectedDesired: 2,
			expectedRunning: 2,
		},
		{
			name:            "held by a deployment",
			policy:          map[string]interface{}{"scale_during_deployment": "never"},
			setup:           func(h *harness) { h.startDeployment(false) },
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldDeployment,
			expectedDir:     "none",
			expectedDesired: 2,
			expectedRunning: 2,
		},
		{
			name:            "held by canaries",
			setup:           func(h *harness) { h.startDeployment(true) },
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldCanary,
			expectedDir:     "none",
			expectedDesired: 2,
			expectedRunning: 2,
		},
		{
			name: "scale down held while the group settles",
			setup: func(h *harness) {
				// 2 of 6 run at 75: the load needs 3.
				h.apm.value = 75
				h.setCount(6)
				for range 4 {
					h.addAlloc(structs.AllocClientStatusPending)
				}
			},
			expectedOutcome:  OutcomeHeld,
			expectedHold:     HoldSettling,
			expectedCount:    3,
			expectedDir:      "down",
			expectedDesired:  6,
			expectedRunning:  2,
			expectedCheckDir: "down",
		},
		{
			name: "a stopped job is not ready",
			setup: func(h *harness) {
				job, err := h.store.JobByID(nil, h.job.Namespace, h.job.ID)
				must.NoError(h.t, err)
				job = job.Copy()
				job.Stop = true
				h.index++
				must.NoError(h.t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))
			},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNotReady,
			expectedDir:     "none",
			expectedDesired: 2,
			expectedRunning: 2,
		},
		{
			name:            "a check that fails is an error",
			policy:          map[string]interface{}{"on_check_error": structs.ScalingOnErrorFail},
			setup:           func(h *harness) { h.apm.err = errors.New("no answer") },
			expectedOutcome: OutcomeError,
			expectedDir:     "none",
			expectedDesired: 2,
			expectedRunning: 2,
		},
		{
			name:             "a check that is left out on errors leaves nothing to decide on",
			policy:           map[string]interface{}{"on_check_error": structs.ScalingOnErrorIgnore},
			setup:            func(h *harness) { h.apm.err = errors.New("no answer") },
			expectedOutcome:  OutcomeHeld,
			expectedHold:     HoldNoData,
			expectedDir:      "none",
			expectedDesired:  2,
			expectedRunning:  2,
			expectedCheckDir: checkNoData,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(tt.policy), nil)
			tt.setup(h)

			err := h.evaluate()
			if tt.expectedOutcome != OutcomeError {
				must.NoError(t, err)
			}

			status := h.runner.status.get(h.policyID())
			must.NotNil(t, status)
			must.Eq(t, tt.expectedOutcome, status.Outcome)
			must.Eq(t, tt.expectedHold, status.HoldReason)
			must.Eq(t, tt.expectedCount, status.Count)
			must.Eq(t, tt.expectedDir, status.Direction)
			must.Eq(t, tt.expectedDesired, status.Desired)
			must.Eq(t, tt.expectedRunning, status.Running)
			must.Eq(t, h.clock.Now(), status.Time)

			if tt.expectedCheckDir == "" {
				must.Len(t, 0, status.Checks)
				return
			}
			must.Len(t, 1, status.Checks)
			must.Eq(t, "cpu", status.Checks[0].Name)
			must.Eq(t, tt.expectedCheckDir, status.Checks[0].Direction)
			if tt.expectedCheckDir == checkNoData {
				must.False(t, status.Checks[0].HasValue)
				return
			}
			must.True(t, status.Checks[0].HasValue)
			must.Eq(t, h.apm.value, status.Checks[0].Value)
		})
	}
}

// A policy that is removed while its evaluation runs leaves nothing in the status book:
// its hold would count as one that is due for as long as the server leads.
func TestRunner_RemovedDuringEvaluation(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	compiled := h.runner.handles[h.policyID()].compiled
	h.runner.reconcile(&policyList{}, h.clock.Now())
	must.NoError(t, h.runner.evaluate(context.Background(), compiled))
	must.NotNil(t, h.runner.status.get(h.policyID()))

	h.runner.finish(evalResult{id: h.policyID()})
	must.Nil(t, h.runner.status.get(h.policyID()))
}

// A group that does not settle holds its scale down; when the hold has
// lasted hold_warn a ScalingHeld event tells about it, and another one when
// it ends.
func TestRunner_Evaluate_HeldEvent(t *testing.T) {
	ci.Parallel(t)

	rec := &eventRecorder{}
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil),
		func(cfg *Config) { cfg.HoldWarn = time.Minute })
	h.deps.PublishEvent = rec.publish
	h.newRunner()

	// 2 of 6 run at 75: the load needs 3, the 4 that start hold the scale down.
	h.apm.value = 75
	h.setCount(6)
	var starting []string
	for range 4 {
		starting = append(starting, h.addAlloc(structs.AllocClientStatusPending))
	}

	for range 6 {
		must.NoError(t, h.evaluate())
		h.clock.Advance(simStep)
	}
	must.Len(t, 0, rec.list())

	must.NoError(t, h.evaluate())
	events := rec.list()
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeScalingHeld, events[0].typ)
	must.StrHasPrefix(t, HoldSettling, events[0].ev.Reason)
	must.Eq(t, int64(6), events[0].ev.Count)
	must.Eq(t, int64(3), events[0].ev.DesiredCount)

	// The four run: six at 25 need 3, and nothing holds the scale down.
	for _, id := range starting {
		h.setClientStatus(id, structs.AllocClientStatusRunning)
	}
	h.apm.value = 25
	h.clock.Advance(simStep)
	must.NoError(t, h.evaluate())

	// The decision is published as it is made, the end of the hold when
	// the evaluation is recorded.
	events = rec.list()
	must.Len(t, 3, events)
	must.Eq(t, structs.TypeScalingDecision, events[1].typ)
	must.Eq(t, int64(3), events[1].ev.Count)
	must.Eq(t, structs.TypeScalingHeld, events[2].typ)
	must.StrContains(t, events[2].ev.Reason, "ended")
}

// voteSpec is a check of a policy with several checks: a source of its own
// that gives value, or fails with err. The group of the tests asks for 8 and
// runs 8, so a target-value check with the target 50 asks for
// ceil(8 * value / 50).
type voteSpec struct {
	strategy string // default target-value
	config   map[string]interface{}
	group    string
	onError  string
	schedule map[string]interface{}
	// metricScope is the metric_scope of the check.
	metricScope string

	value float64
	err   error
}

// votesHarness returns a harness whose policy has the checks, for a settled
// group of 8 and the bounds 1 and 10.
func votesHarness(t *testing.T, checks map[string]voteSpec, extra map[string]interface{}) *harness {
	t.Helper()
	apms := map[string]*fakeAPM{}
	docs := map[string]map[string]interface{}{}
	for name, c := range checks {
		strategy, config := c.strategy, c.config
		if strategy == "" {
			strategy, config = plugins.InternalStrategyTargetValue, map[string]interface{}{"target": 50}
		}
		source, query := name, "q"
		if strategy == plugins.InternalStrategyFixedValue {
			source, query = "", ""
		}
		doc := aliasCheck(source, query, strategy, config)
		if c.group != "" {
			doc["group"] = c.group
		}
		if c.onError != "" {
			doc["on_error"] = c.onError
		}
		if c.metricScope != "" {
			doc["metric_scope"] = c.metricScope
		}
		if c.schedule != nil {
			doc["schedule"] = []interface{}{c.schedule}
		}
		docs[name] = doc
		apms[name] = &fakeAPM{value: c.value, err: c.err}
	}
	doc := aliasDoc(docs)
	for k, v := range extra {
		doc[k] = v
	}
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, doc, nil)
	for _, apm := range apms {
		apm.clock = h.clock
	}
	aliasRunner(h, apms)
	h.setCount(8)
	aliasSetRunning(h, 8)
	return h
}

// A check without a value may be the one that would keep the count: while it
// is left out, the others raise the count or keep it, and never lower it.
func TestRunner_Evaluate_MissingCheckNeverLowers(t *testing.T) {
	ci.Parallel(t)

	// 8 * 10/50 = 1.6: asks for 2. 8 * 60/50 = 9.6: asks for 10.
	low, high, atTarget := voteSpec{value: 10}, voteSpec{value: 60}, voteSpec{value: 50}
	noData := voteSpec{err: errNoUsage}
	grouped := func(v voteSpec, group string) voteSpec {
		v.group = group
		return v
	}

	tests := []struct {
		name            string
		checks          map[string]voteSpec
		expectedCounts  []any
		expectedOutcome string
		expectedHold    string
		expectedCount   int64
		expectedDir     string
		// expectedMessage are parts of the message.
		expectedMessage []string
		expectedVotes   map[string]string
	}{
		{
			name:            "without a missing check the count is lowered",
			checks:          map[string]voteSpec{"app": low, "cpu": low},
			expectedCounts:  []any{int64(2)},
			expectedOutcome: OutcomeScaled,
			expectedCount:   2,
			expectedDir:     "down",
			expectedVotes:   map[string]string{"app": "down", "cpu": "down"},
		},
		{
			name:            "a lack of data holds the count",
			checks:          map[string]voteSpec{"app": noData, "cpu": low},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   2,
			expectedDir:     "down",
			expectedMessage: []string{`check "app" has no value`, errNoUsage.Error(), "not lowered"},
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": "down"},
		},
		{
			name:            "a failed query holds the count",
			checks:          map[string]voteSpec{"app": {err: errors.New("no answer")}, "cpu": low},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   2,
			expectedDir:     "down",
			expectedMessage: []string{`check "app" has no value`, "no answer"},
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": "down"},
		},
		{
			name:            "a source that warms up holds the count",
			checks:          map[string]voteSpec{"app": {err: ErrInsufficientData}, "cpu": low},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   2,
			expectedDir:     "down",
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": "down"},
		},
		{
			// A backlog of -1 is no backlog: the query answered, the
			// strategy failed.
			name: "a failed strategy holds the count",
			checks: map[string]voteSpec{
				"app": {strategy: "backlog", config: map[string]interface{}{"target": 50}, value: -1},
				"cpu": low,
			},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   2,
			expectedDir:     "down",
			expectedMessage: []string{`check "app" has no value`, "the backlog -1"},
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": "down"},
		},
		{
			name:            "the order of the checks does not matter",
			checks:          map[string]voteSpec{"cpu": low, "zapp": noData},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   2,
			expectedDir:     "down",
			expectedVotes:   map[string]string{"cpu": "down", "zapp": checkNoData},
		},
		{
			name:            "every missing check is named",
			checks:          map[string]voteSpec{"app": noData, "cpu": low, "lag": noData},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   2,
			expectedDir:     "down",
			expectedMessage: []string{`check "app" has no value`, `check "lag" has no value`},
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": "down", "lag": checkNoData},
		},
		{
			name:            "a missing check in the group of the one that lowers",
			checks:          map[string]voteSpec{"app": grouped(noData, "g"), "cpu": grouped(low, "g")},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   2,
			expectedDir:     "down",
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": "down"},
		},
		{
			name: "a missing check in another group",
			checks: map[string]voteSpec{
				"app": grouped(noData, "a"), "app2": grouped(low, "a"), "cpu": grouped(low, "b"),
			},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   2,
			expectedDir:     "down",
			expectedVotes:   map[string]string{"app": checkNoData, "app2": "down", "cpu": "down"},
		},
		{
			// The value of the other check could be one that keeps the 8, as
			// "none" and "up" of a check with a value win over a fixed count.
			name: "a fixed value does not lower either",
			checks: map[string]voteSpec{
				"app":   noData,
				"fixed": {strategy: plugins.InternalStrategyFixedValue, config: map[string]interface{}{"value": 3}},
			},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedCount:   3,
			expectedDir:     "down",
			expectedVotes:   map[string]string{"app": checkNoData, "fixed": "down"},
		},
		{
			name: "a fixed value raises",
			checks: map[string]voteSpec{
				"app":   noData,
				"fixed": {strategy: plugins.InternalStrategyFixedValue, config: map[string]interface{}{"value": 9}},
			},
			expectedCounts:  []any{int64(9)},
			expectedOutcome: OutcomeScaled,
			expectedCount:   9,
			expectedDir:     "up",
			expectedVotes:   map[string]string{"app": checkNoData, "fixed": "up"},
		},
		{
			name:            "the others raise the count",
			checks:          map[string]voteSpec{"app": noData, "cpu": high},
			expectedCounts:  []any{int64(10)},
			expectedOutcome: OutcomeScaled,
			expectedCount:   10,
			expectedDir:     "up",
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": "up"},
		},
		{
			name:            "the others keep the count: nothing is held",
			checks:          map[string]voteSpec{"app": noData, "cpu": atTarget},
			expectedOutcome: OutcomeNone,
			expectedDir:     "none",
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": "none"},
		},
		{
			// The clock of the harness stands at 22:13:20.
			name: "a check outside its schedule is not missing",
			checks: map[string]voteSpec{
				"app": {err: errNoUsage, schedule: map[string]interface{}{"start": "0 8 * * *", "duration": "1h"}},
				"cpu": low,
			},
			expectedCounts:  []any{int64(2)},
			expectedOutcome: OutcomeScaled,
			expectedCount:   2,
			expectedDir:     "down",
			expectedVotes:   map[string]string{"cpu": "down"},
		},
		{
			name: "fail stops the evaluation, also for a scale up",
			checks: map[string]voteSpec{
				"app": {err: errNoUsage, onError: structs.ScalingOnErrorFail}, "cpu": high,
			},
			expectedOutcome: OutcomeError,
			expectedDir:     "none",
			expectedVotes:   map[string]string{"app": checkNoData},
		},
		{
			name:            "no check has a value",
			checks:          map[string]voteSpec{"app": noData, "cpu": noData},
			expectedOutcome: OutcomeHeld,
			expectedHold:    HoldNoData,
			expectedDir:     "none",
			expectedMessage: []string{"no check has a value"},
			expectedVotes:   map[string]string{"app": checkNoData, "cpu": checkNoData},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := votesHarness(t, tt.checks, nil)
			err := h.evaluate()
			if tt.expectedOutcome == OutcomeError {
				must.Error(t, err)
			} else {
				must.NoError(t, err)
			}
			must.Eq(t, tt.expectedCounts, aliasCounts(h))

			status := aliasStatus(h)
			must.NotNil(t, status)
			must.Eq(t, tt.expectedOutcome, status.Outcome, must.Sprintf("status %+v", status))
			must.Eq(t, tt.expectedHold, status.HoldReason)
			must.Eq(t, tt.expectedCount, status.Count)
			must.Eq(t, tt.expectedDir, status.Direction)
			for _, part := range tt.expectedMessage {
				must.StrContains(t, status.Message, part)
			}
			votes := map[string]string{}
			for _, check := range status.Checks {
				votes[check.Name] = check.Direction
			}
			// The checks after one that ends the evaluation are not run.
			must.Eq(t, tt.expectedVotes, votes)
		})
	}
}

// A deployment that allows scale ups only is named before the missing check,
// and the missing check before the settling: it is what the operator has to
// look at, and the settling ends by itself.
func TestRunner_Evaluate_MissingCheckAndOtherHolds(t *testing.T) {
	ci.Parallel(t)
	checks := map[string]voteSpec{"app": {err: errNoUsage}, "cpu": {value: 10}}

	h := votesHarness(t, checks, nil)
	h.startDeployment(false)
	must.NoError(t, h.evaluate())
	must.Eq(t, HoldDeployment, aliasStatus(h).HoldReason)

	h = votesHarness(t, checks, nil)
	h.setCount(9)
	must.NoError(t, h.evaluate())
	must.Eq(t, HoldNoData, aliasStatus(h).HoldReason)
	must.SliceEmpty(t, aliasCounts(h))
}

// A value per instance says nothing of the load while no instance runs: its
// check is missing like one without a value, also in a named group, where a
// vote for no change would not count. It is no error: with on_error = "fail"
// too the others raise the count.
func TestRunner_Evaluate_NoInstanceToLayTheValueOn(t *testing.T) {
	ci.Parallel(t)

	const why = `check "load" has no value (no instance runs to lay the value on)`
	load := func(group, onError string) voteSpec {
		return voteSpec{value: 90, group: group, onError: onError}
	}
	// step is a threshold check on a value about the whole group, which
	// counts without an instance.
	step := func(group string, delta int) voteSpec {
		return voteSpec{
			value: 90, group: group, metricScope: structs.ScalingMetricScopeGroup,
			strategy: plugins.InternalStrategyThreshold,
			config:   map[string]interface{}{"lower_bound": 1, "delta": delta, "within_bounds_trigger": 1},
		}
	}

	tests := []struct {
		name             string
		checks           map[string]voteSpec
		max              int
		expectedCounts   []any
		expectedOutcome  string
		expectedMessages []string
	}{
		{
			name:             "a named group",
			checks:           map[string]voteSpec{"load": load("g", ""), "step": step("g", -3)},
			expectedOutcome:  OutcomeHeld,
			expectedMessages: []string{"not lowered", why},
		},
		{
			name:             "two named groups",
			checks:           map[string]voteSpec{"load": load("a", ""), "step": step("b", -3)},
			expectedOutcome:  OutcomeHeld,
			expectedMessages: []string{"not lowered", why},
		},
		{
			name:             "no group",
			checks:           map[string]voteSpec{"load": load("", ""), "step": step("", -3)},
			expectedOutcome:  OutcomeHeld,
			expectedMessages: []string{"not lowered", why},
		},
		{
			name:             "fail does not end the evaluation, and the count is not lowered",
			checks:           map[string]voteSpec{"load": load("g", structs.ScalingOnErrorFail), "step": step("g", -3)},
			expectedOutcome:  OutcomeHeld,
			expectedMessages: []string{"not lowered", why},
		},
		{
			name:            "the others raise",
			checks:          map[string]voteSpec{"load": load("g", ""), "step": step("g", 1)},
			expectedCounts:  []any{int64(9)},
			expectedOutcome: OutcomeScaled,
		},
		{
			name:            "the others raise with fail",
			checks:          map[string]voteSpec{"load": load("g", structs.ScalingOnErrorFail), "step": step("g", 1)},
			expectedCounts:  []any{int64(9)},
			expectedOutcome: OutcomeScaled,
		},
		{
			name:             "the only check",
			checks:           map[string]voteSpec{"load": load("", structs.ScalingOnErrorFail)},
			expectedOutcome:  OutcomeHeld,
			expectedMessages: []string{"no check has a value", why},
		},
		{
			name:            "above the maximum",
			checks:          map[string]voteSpec{"load": load("g", ""), "step": step("g", -3)},
			max:             7,
			expectedCounts:  []any{int64(7)},
			expectedOutcome: OutcomeScaled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := votesHarness(t, tt.checks, nil)
			if tt.max > 0 {
				h.updatePolicy(func(p *structs.ScalingPolicy) { p.Max = int64(tt.max) })
				h.setCount(8)
			}
			stopAllocs(t, h, 0)
			// The hold of a group that is not settled ends with the timeout.
			// It holds the scale downs before that in any case.
			if tt.expectedOutcome != OutcomeScaled || tt.max > 0 {
				must.NoError(t, h.evaluate())
				must.SliceEmpty(t, aliasCounts(h))
				h.clock.Advance(h.cfg.SettleTimeout + time.Second)
			}
			must.NoError(t, h.evaluate())
			must.Eq(t, tt.expectedCounts, aliasCounts(h))

			status := aliasStatus(h)
			must.Eq(t, tt.expectedOutcome, status.Outcome, must.Sprintf("status %+v", status))
			if tt.expectedOutcome == OutcomeHeld {
				must.Eq(t, HoldNoData, status.HoldReason)
			}
			for _, part := range tt.expectedMessages {
				must.StrContains(t, status.Message, part)
			}
			for _, check := range status.Checks {
				if check.Name != "load" {
					continue
				}
				must.Eq(t, checkNoData, check.Direction)
				must.Eq(t, 90, check.Value, must.Sprint("the value it read is shown"))
				must.Eq(t, "", check.NoDataReason, must.Sprint("the source has a value: no ScalingCheckNoData event"))
			}
		})
	}
}

// The hold of a missing check is told by the ScalingHeld event after
// hold_warn, with the check in its reason, and ends with the value.
func TestRunner_Evaluate_MissingCheckHeldEvent(t *testing.T) {
	ci.Parallel(t)

	rec := &eventRecorder{}
	h := votesHarness(t, map[string]voteSpec{"app": {err: errNoUsage}, "cpu": {value: 10}}, nil)
	h.cfg.HoldWarn = time.Minute
	h.deps.PublishEvent = rec.publish
	app := &fakeAPM{clock: h.clock, err: errNoUsage}
	aliasRunner(h, map[string]*fakeAPM{"app": app, "cpu": {clock: h.clock, value: 10}})

	for range 7 {
		must.NoError(t, h.evaluate())
		h.clock.Advance(simStep)
	}
	events := rec.list()
	must.Len(t, 2, events)
	must.Eq(t, structs.TypeScalingCheckNoData, events[0].typ)
	must.Eq(t, "app", events[0].ev.Check)
	must.Eq(t, structs.TypeScalingHeld, events[1].typ)
	must.StrHasPrefix(t, HoldNoData+": held since", events[1].ev.Reason)
	must.StrContains(t, events[1].ev.Reason, `check "app" has no value`)
	must.Eq(t, int64(8), events[1].ev.Count)
	must.Eq(t, int64(2), events[1].ev.DesiredCount)

	app.err, app.value = nil, 10
	must.NoError(t, h.evaluate())
	must.Eq(t, []any{int64(2)}, aliasCounts(h))
	events = rec.list()
	must.Len(t, 4, events)
	must.Eq(t, structs.TypeScalingDecision, events[2].typ)
	must.Eq(t, structs.TypeScalingHeld, events[3].typ)
	must.StrContains(t, events[3].ev.Reason, "ended")
}

// thresholdCheck is a typed threshold check: add one in [70, 100).
func thresholdCheck(check structs.ScalingCheck, trigger string) *structs.ScalingCheck {
	check.Strategy = plugins.InternalStrategyThreshold
	check.StrategyConfig = map[string]string{"lower_bound": "70", "upper_bound": "100", "delta": "1"}
	if trigger != "" {
		check.StrategyConfig["within_bounds_trigger"] = trigger
	}
	return &check
}

// thresholdHarness returns a harness with the checks whose built-in CPU was
// 95% for a full window of the 2 instances that run, and with the events the
// runner publishes.
func thresholdHarness(t *testing.T, onCheckError string, checks ...*structs.ScalingCheck) (*harness, *eventRecorder) {
	t.Helper()
	rec := &eventRecorder{}
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.deps.PublishEvent = rec.publish
	h.deps.GaugeHistory = func(string, map[string]string, time.Time, time.Time) (float64, float64, int, error) {
		return 95, 95, 4, nil
	}
	collector := h.withUsage(time.Minute)
	h.runner.host.apms["fake"] = h.apm
	h.apm.value = 95
	h.updatePolicy(func(p *structs.ScalingPolicy) {
		typedTargetValue(p)
		p.OnCheckError = onCheckError
		p.Checks = checks
	})
	for range 6 {
		h.clock.Advance(simStep)
		collector.record(h.clock.Now(), usageReport(h.job.ID, "web", 10, 95, 100))
	}
	return h, rec
}

// Without within_bounds_trigger a threshold check acts on the one data point
// of a source that gives one, and on five of a source with a series.
func TestRunner_Evaluate_ThresholdDefaultTrigger(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name     string
		check    *structs.ScalingCheck
		expected []any
	}{
		{"built-in metric", thresholdCheck(structs.ScalingCheck{Name: "high", Metric: MetricCPU}, ""), []any{int64(3)}},
		{"built-in metric, instant", thresholdCheck(structs.ScalingCheck{Name: "high", Metric: MetricCPU, QueryInstant: true}, ""), []any{int64(3)}},
		{"cluster capacity", thresholdCheck(structs.ScalingCheck{Name: "high", Source: "norca", Query: "cluster.cpu_allocated"}, ""), []any{int64(3)}},
		{"instant query", thresholdCheck(structs.ScalingCheck{Name: "high", Source: "fake", Query: "q", QueryInstant: true}, ""), []any{int64(3)}},
		// The fake source gives one point also for a range: too few of five.
		{"a series", thresholdCheck(structs.ScalingCheck{Name: "high", Source: "fake", Query: "q"}, ""), nil},
		{"a series with a trigger of 1", thresholdCheck(structs.ScalingCheck{Name: "high", Source: "fake", Query: "q"}, "1"), []any{int64(3)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := thresholdHarness(t, "", tt.check)
			must.NoError(t, h.evaluate())
			must.Eq(t, tt.expected, aliasCounts(h), must.Sprintf("status %+v", aliasStatus(h)))
			// What the policy left out stays left out where it is stored.
			policy, err := h.store.ScalingPolicyByID(nil, h.policyID())
			must.NoError(t, err)
			must.Eq(t, tt.check.StrategyConfig, policy.Checks[0].StrategyConfig)
		})
	}
}

// A policy stored before submission refused it, with a trigger its source can
// never meet: the check fails at each evaluation as on_error says, and the
// status and one event tell why.
func TestRunner_Evaluate_StoredTriggerNeverMet(t *testing.T) {
	ci.Parallel(t)
	const why = `"within_bounds_trigger" must be 1 or left out, found 5: the source "nomad-apm" gives one data point`
	stuck := thresholdCheck(structs.ScalingCheck{Name: "high", Metric: MetricCPU}, "5")
	other := func(target string) *structs.ScalingCheck {
		return &structs.ScalingCheck{Name: "other", Source: "fake", Query: "q",
			Strategy: plugins.InternalStrategyTargetValue, StrategyConfig: map[string]string{"target": target}}
	}

	t.Run("alone", func(t *testing.T) {
		h, rec := thresholdHarness(t, "", stuck)
		for range 3 {
			must.NoError(t, h.evaluate())
		}
		must.SliceEmpty(t, aliasCounts(h))
		status := aliasStatus(h)
		must.Eq(t, HoldNoData, status.HoldReason)
		must.StrContains(t, status.Message, why)
		must.Eq(t, checkNoData, status.Checks[0].Direction)
		events := rec.list()
		must.Len(t, 1, events)
		must.Eq(t, structs.TypeScalingCheckNoData, events[0].typ)
		must.Eq(t, "high", events[0].ev.Check)
		must.StrContains(t, events[0].ev.Reason, why)
	})
	t.Run("the others do not lower", func(t *testing.T) {
		// 2 * 95/950 = 0.2, raised to the minimum 1.
		h, _ := thresholdHarness(t, "", stuck, other("950"))
		must.NoError(t, h.evaluate())
		must.SliceEmpty(t, aliasCounts(h))
		must.Eq(t, HoldNoData, aliasStatus(h).HoldReason)
		must.StrContains(t, aliasStatus(h).Message, why)
	})
	t.Run("the others raise", func(t *testing.T) {
		// 2 * 95/50 = 3.8, so 4.
		h, _ := thresholdHarness(t, "", stuck, other("50"))
		must.NoError(t, h.evaluate())
		must.Eq(t, []any{int64(4)}, aliasCounts(h))
	})
	t.Run("on_check_error fail", func(t *testing.T) {
		h, _ := thresholdHarness(t, structs.ScalingOnErrorFail, stuck, other("50"))
		must.ErrorContains(t, h.evaluate(), why)
		must.SliceEmpty(t, aliasCounts(h))
		must.Eq(t, OutcomeError, aliasStatus(h).Outcome)
		must.StrContains(t, aliasStatus(h).Message, why)
	})
	t.Run("outside its schedule it is not missing", func(t *testing.T) {
		doc := aliasDoc(map[string]map[string]interface{}{
			"high": aliasCheck("", "norca.cpu", plugins.InternalStrategyThreshold, map[string]interface{}{
				"lower_bound": 70, "delta": 1, "within_bounds_trigger": 5}),
			"other": aliasCheck("fake", "q", plugins.InternalStrategyTargetValue, map[string]interface{}{"target": 950}),
		})
		checks := doc["check"].([]interface{})[0].(map[string]interface{})
		checks["high"].([]interface{})[0].(map[string]interface{})["schedule"] = []interface{}{
			map[string]interface{}{"start": "0 8 * * *", "duration": "1h"}}
		h := newHarness(t, structs.ScalingPolicyEngineBuiltin, doc, nil)
		aliasRunner(h, nil)
		must.NoError(t, h.evaluate())
		must.Eq(t, []any{int64(1)}, aliasCounts(h))
	})
}

// stopAllocs lets all but keep of the allocations of the job stop.
func stopAllocs(t *testing.T, h *harness, keep int) {
	t.Helper()
	existing, err := h.store.AllocsByJob(nil, h.job.Namespace, h.job.ID, false)
	must.NoError(t, err)
	for i, a := range existing {
		if i >= keep {
			h.setClientStatus(a.ID, structs.AllocClientStatusComplete)
		}
	}
}

// scopeHarness returns a harness whose group asks for desired instances and
// runs running of them, with one check on a source that gives value.
func scopeHarness(t *testing.T, desired, running int, value float64, check structs.ScalingCheck) *harness {
	t.Helper()
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.apm.value = value
	h.updatePolicy(func(p *structs.ScalingPolicy) {
		typedTargetValue(p)
		p.Min, p.Max = 0, 100
		check.Name, check.Source, check.Query, check.QueryInstant = "c", "fake", "q", true
		p.Checks = []*structs.ScalingCheck{&check}
	})
	stopAllocs(t, h, running)
	h.setCount(desired)
	aliasSetRunning(h, running)
	return h
}

// What the strategies ask for with each metric_scope, for a value that is a
// load per instance, a latency and a total. The result is what the checks ask
// for: a lower one may still be held.
func TestRunner_Evaluate_MetricScope(t *testing.T) {
	ci.Parallel(t)

	const instance, group = structs.ScalingMetricScopeInstance, structs.ScalingMetricScopeGroup
	targetValue := func(target string) structs.ScalingCheck {
		return structs.ScalingCheck{Strategy: plugins.InternalStrategyTargetValue, StrategyConfig: map[string]string{"target": target}}
	}
	backlog := func(target string) structs.ScalingCheck {
		return structs.ScalingCheck{Strategy: plugins.InternalStrategyBacklog, StrategyConfig: map[string]string{"target": target}}
	}
	above := func(bound string) structs.ScalingCheck {
		return structs.ScalingCheck{Strategy: plugins.InternalStrategyThreshold, StrategyConfig: map[string]string{"lower_bound": bound, "delta": "1"}}
	}

	tests := []struct {
		name             string
		check            structs.ScalingCheck
		desired, running int
		value            float64
		// expected is the count asked for with each scope.
		instance, group int64
	}{
		// A latency of 0.4 s against a bound of 0.35 s, 9 asked for and 5
		// running. On the 9 it is taken as 0.4 x 5 / 9 = 0.22 s, though a
		// request takes no less time for the 4 that are missing.
		{"threshold, a latency", above("0.35"), 9, 5, 0.4, 9, 10},
		{"threshold, a latency, all run", above("0.35"), 9, 9, 0.4, 10, 10},
		{"threshold, a queue, none runs", above("70"), 4, 0, 100, 4, 5},
		{"threshold, a queue, none asked for", above("70"), 0, 0, 100, 1, 1},

		// target-value multiplies the count by value / target. A latency at
		// twice its target needs twice the instances that made it, 2 x 5 = 10,
		// which are asked for already. As measured it is laid on the 10: 20.
		{"target-value, a latency", targetValue("0.3"), 10, 5, 0.6, 10, 20},
		{"target-value, a latency, all run", targetValue("0.3"), 10, 10, 0.6, 20, 20},

		// A total of 100, 20 for each instance, needs 5 whatever runs.
		// target-value gives 5 only from 0; from 5 it asks for 5 x 100 / 20.
		{"target-value, a total, none asked for", targetValue("20"), 0, 0, 100, 5, 5},
		{"target-value, a total, the 5 it needs", targetValue("20"), 5, 5, 100, 25, 25},
		{"target-value, a total, none runs yet", targetValue("20"), 5, 0, 100, 5, 25},
		{"backlog, a total, none asked for", backlog("20"), 0, 0, 100, 5, 5},
		{"backlog, a total, the 5 it needs", backlog("20"), 5, 5, 100, 5, 5},
		{"backlog, a total, none runs yet", backlog("20"), 5, 0, 100, 5, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for scope, expected := range map[string]int64{"": tt.instance, instance: tt.instance, group: tt.group} {
				check := tt.check
				check.MetricScope = scope
				h := scopeHarness(t, tt.desired, tt.running, tt.value, check)
				must.NoError(t, h.evaluate())
				status := aliasStatus(h)
				got := int64(tt.desired)
				if status.Direction != "none" {
					got = status.Count
				}
				must.Eq(t, expected, got, must.Sprintf("metric_scope %q, status %+v", scope, status))
				must.Eq(t, tt.value, status.Checks[0].Value, must.Sprint("the status shows the value as measured"))
			}
		})
	}
}

// An application value is about whatever the application says: metric_scope
// tells it, in a policy document as in a typed policy.
func TestRunner_LoadCheckRunners_MetricScope(t *testing.T) {
	ci.Parallel(t)

	for _, tt := range []struct {
		name          string
		source, query string
		scope         string
		expected      valueScope
	}{
		{"source, left out", "fake", "q", "", valueScopeRunning},
		{"source, instance", "fake", "q", "instance", valueScopeRunning},
		{"source, group", "fake", "q", "group", valueScopeUnknown},
		{"application value, left out", "", "app.latency", "", valueScopeWindow},
		{"application value, instance", "", "app.latency", "instance", valueScopeWindow},
		{"application value, group", "", "app.latency", "group", valueScopeUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check := aliasCheck(tt.source, tt.query, plugins.InternalStrategyThreshold,
				map[string]interface{}{"lower_bound": 1, "delta": 1})
			if tt.scope != "" {
				check["metric_scope"] = tt.scope
			}
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, aliasDoc(map[string]map[string]interface{}{"c": check}), nil)
			aliasRunner(h, nil)
			handle, ok := h.runner.handles[h.policyID()]
			must.True(t, ok)
			must.NotNil(t, handle.compiled)
			must.Eq(t, tt.expected, handle.compiled.checkRunners[0].(*checkRunner).scope)
			must.NoError(t, handle.compiled.checkRunners[0].(*checkRunner).fault)
		})
	}
}

// A threshold check with delta = 1 while instances start slowly or not at
// all. The value falls with the instances that run, as CPU per instance and a
// latency under a steady load do.
//
// Per instance (the default) the value is laid on the count that was asked
// for, which bounds the count by what the load needs. A value about the group
// stays above the bound until enough instances run: the count then grows by
// one for each cooldown, and only the maximum of the policy ends it.
func TestRunner_Evaluate_Simulation_Threshold(t *testing.T) {
	ci.Parallel(t)

	const cooldown5m, maxCount = 5 * time.Minute, 20
	cpu := structs.ScalingCheck{Metric: MetricCPU}
	latency := structs.ScalingCheck{Source: "fake", Query: "latency", QueryInstant: true}
	latencyOfGroup := latency
	latencyOfGroup.MetricScope = structs.ScalingMetricScopeGroup

	tests := []struct {
		name  string
		check structs.ScalingCheck
		// load is divided by the instances that run, bound is the lower
		// bound of the check.
		load       float64
		bound      string
		cooldown   time.Duration
		startDelay time.Duration
		// capacity is the most instances that ever run (0: no limit), and
		// stuck how many of the new ones never start.
		capacity, stuck int
		expected        int
	}{
		// 190 on 3 is 63, below 70: the load needs 3. With a cooldown shorter
		// than the window the average of the window still asks for one more.
		{"cpu, defaults", cpu, 190, "70", cooldown5m, 40 * time.Second, 0, 0, 3},
		{"cpu, short cooldown, slow start", cpu, 190, "70", 10 * time.Second, time.Minute, 0, 0, 4},
		{"cpu, the new ones never start", cpu, 190, "70", cooldown5m, 0, 2, 0, 3},

		// 0.8 on 4 is 0.2 s, below 0.25 s: the load needs 4. In one hour the
		// default cooldown after a scale up lets 30 changes through, so 2
		// become as many as the policy allows.
		{"latency per instance, defaults", latency, 0.8, "0.25", cooldown5m, 40 * time.Second, 0, 0, 4},
		{"latency per instance, the new ones never start", latency, 0.8, "0.25", cooldown5m, 0, 2, 0, 4},
		{"latency of the group, defaults", latencyOfGroup, 0.8, "0.25", cooldown5m, 40 * time.Second, 0, 0, 4},
		{"latency of the group, one never starts", latencyOfGroup, 0.8, "0.25", cooldown5m, 40 * time.Second, 0, 1, 5},
		{"latency of the group, short cooldown, slow start", latencyOfGroup, 0.8, "0.25", 10 * time.Second, time.Minute, 0, 0, 10},
		{"latency of the group, the new ones never start", latencyOfGroup, 0.8, "0.25", cooldown5m, 0, 2, 0, maxCount},
		{"latency of the group, short cooldown, never start", latencyOfGroup, 0.8, "0.25", 10 * time.Second, 0, 2, 0, maxCount},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
			collector := h.withUsage(time.Minute)
			h.runner.host.apms["fake"] = h.apm
			h.updatePolicy(func(p *structs.ScalingPolicy) {
				typedTargetValue(p)
				p.Max, p.Cooldown = maxCount, tt.cooldown
				check := tt.check
				check.Name, check.Strategy = "high", plugins.InternalStrategyThreshold
				check.StrategyConfig = map[string]string{"lower_bound": tt.bound, "delta": "1"}
				p.Checks = []*structs.ScalingCheck{&check}
			})
			g := newSimGroup(t, h, 2, tt.load)
			g.startDelay, g.capacity, g.stuck = tt.startDelay, tt.capacity, tt.stuck
			report := func() {
				n := g.running()
				collector.record(h.clock.Now(), usageReport(h.job.ID, "web", 10*n, tt.load/float64(n), 100))
			}
			for range 6 {
				h.clock.Advance(simStep)
				report()
			}

			start := h.clock.Now()
			changes := 0
			var last time.Duration
			for h.clock.Now().Sub(start) < time.Hour {
				g.reconcile()
				report()
				must.NoError(t, h.evaluate())
				counts := g.counts()
				if len(counts) > changes {
					must.Eq(t, changes+3, counts[changes], must.Sprint("one more at a time"))
					at := h.clock.Now().Sub(start)
					if changes > 0 {
						must.GreaterEq(t, min(tt.cooldown, DefaultCooldownOnScaleUp), at-last)
					}
					changes, last = len(counts), at
				}
				must.LessEq(t, maxCount, g.desired())
				h.clock.Advance(simStep)
			}
			must.Eq(t, tt.expected, g.desired())
		})
	}
}

// A policy that changes while its source answers does not scale by the old
// version: here the new one has a lower maximum. A new version that is not
// valid leaves the old one in place, which goes on.
func TestRunner_Evaluate_PolicyChangesMeanwhile(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	change := func(fn func(p *structs.ScalingPolicy)) {
		job := h.job.Copy()
		fn(job.TaskGroups[0].Scaling)
		h.index++
		must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))
	}
	h.apm.valueFn = func() float64 {
		change(func(p *structs.ScalingPolicy) { p.Max = 3 })
		return 100
	}
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, h.scaler.requests())
	must.Eq(t, HoldPolicy, h.runner.status.get(h.policyID()).HoldReason)

	h.apm.valueFn = nil
	h.sync()
	change(func(p *structs.ScalingPolicy) { p.Policy = targetValuePolicy(map[string]any{"cooldown": "-1m"}) })
	h.sync()
	must.NoError(t, h.evaluate())
	reqs := h.scaler.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, 3, *reqs[0].Count)
}
