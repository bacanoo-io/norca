// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test"
	"github.com/shoenig/test/must"
	"golang.org/x/time/rate"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// reviewJob is a service job with a group of the count and a max_parallel of 1.
func reviewJob(count int) *structs.Job {
	job := mock.Job()
	job.CreateIndex, job.ModifyIndex, job.JobModifyIndex = 0, 0, 0
	tg := job.TaskGroups[0]
	tg.Count = count
	tg.Migrate.MaxParallel = 1
	return job
}

// reviewCluster runs one job with the real scheduler and hands out nodes.
type reviewCluster struct {
	*mix
}

// newReviewCluster places the job, each allocation on a node of its own, and makes
// them healthy.
func newReviewCluster(t *testing.T, job *structs.Job) *reviewCluster {
	job.Constraints = append(job.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts, RTarget: "true"})
	m := &mix{t: t, h: scheduler.NewHarness(t), done: map[string]int{}, job: job.NamespacedID(), rnd: newRand(1)}
	for range 3 * job.TaskGroups[0].Count {
		n := mock.Node()
		must.NoError(t, m.h.State.UpsertNode(structs.MsgTypeTestSetup, m.h.NextIndex(), n))
		m.nodes = append(m.nodes, n)
	}
	c := &reviewCluster{m}
	c.register(job)
	c.settle()
	must.Eq(t, job.TaskGroups[0].Count, c.healthy())
	return c
}

func (c *reviewCluster) register(job *structs.Job) {
	must.NoError(c.t, c.h.State.UpsertJob(structs.MsgTypeTestSetup, c.h.NextIndex(), nil, job))
	c.pending = true
}

// settle runs the scheduler and the clients until nothing changes.
func (c *reviewCluster) settle() {
	for range 12 {
		c.schedule()
		c.clients(100)
	}
}

// running returns the allocations that are to run.
func (c *reviewCluster) running() []*structs.Allocation {
	var out []*structs.Allocation
	for _, a := range c.allocs() {
		if !a.TerminalStatus() {
			out = append(out, a)
		}
	}
	return out
}

// drainAll drains the nodes of the allocations and returns what one pass of the
// drainer takes.
func (c *reviewCluster) drainAll(allocs ...*structs.Allocation) []*structs.Allocation {
	for _, a := range allocs {
		must.NoError(c.t, c.drainNode(a.NodeID, nil, ""))
	}
	return c.pass().drain
}

// pass returns what one pass of the drainer decides.
func (c *reviewCluster) pass() *jobResult {
	snap, err := c.h.State.Snapshot()
	must.NoError(c.t, err)
	res, err := handleJob(snap, c.current(), c.allocs(), 0)
	must.NoError(c.t, err)
	return res
}

// TestHandleTaskGroup_Limit is the formula of the drainer by hand:
// min(|drainable|, healthy - (count - max_parallel)), at least 0. All allocations of
// the draining node are drainable, but those marked already. An allocation whose
// health check ended counts, whatever it found: the documentation lets a drain go on
// when healthy_deadline is reached.
func TestHandleTaskGroup_Limit(t *testing.T) {
	ci.Parallel(t)

	healthy, unhealthy := pointer.Of(true), pointer.Of(false)
	for _, c := range []struct {
		name               string
		count, maxParallel int

		// here and there are the health of the allocations on the draining node and
		// on another one; marked is how many of here migrate already.
		here, there []*bool
		marked      int
		want        int
	}{
		{"3 healthy, 1 at a time", 3, 1, []*bool{healthy, healthy, healthy}, nil, 0, 1},        // 3 - (3 - 1)
		{"2 at a time", 5, 2, []*bool{healthy, healthy, healthy, healthy, healthy}, nil, 0, 2}, // 5 - (5 - 2)
		{"fewer here than allowed", 5, 4, []*bool{healthy}, []*bool{healthy, healthy, healthy, healthy}, 0, 1},
		{"one has no health yet", 3, 1, []*bool{healthy, healthy}, []*bool{nil}, 0, 0}, // 2 - 2
		{"one is marked", 3, 1, []*bool{healthy, healthy, healthy}, nil, 1, 0},         // 2 - 2
		{"two of three may go, one is marked", 3, 2, []*bool{healthy, healthy, healthy}, nil, 1, 1},
		{"one is missing", 3, 1, []*bool{healthy, healthy}, nil, 0, 0},
		{"max_parallel 0", 3, 0, []*bool{healthy, healthy, healthy}, nil, 0, 0},
		{"max_parallel above the count", 2, 5, []*bool{healthy, healthy}, nil, 0, 2},
		{"the only one", 1, 1, []*bool{healthy}, nil, 0, 1},
		{"unhealthy ones count", 3, 1, []*bool{healthy, healthy}, []*bool{unhealthy}, 0, 1}, // 3 - 2
	} {
		t.Run(c.name, func(t *testing.T) {
			store := state.TestStateStore(t)
			draining, other := testNodes(t, store)
			job := reviewJob(c.count)
			job.TaskGroups[0].Migrate.MaxParallel = c.maxParallel
			must.NoError(t, job.TaskGroups[0].Migrate.Validate())
			var allocs []*structs.Allocation
			add := func(node *structs.Node, health *bool, marked bool) {
				a := mock.Alloc()
				a.Job, a.JobID, a.NodeID, a.ClientStatus = job, job.ID, node.ID, structs.AllocClientStatusRunning
				a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: health}
				a.DesiredTransition.Migrate = &marked
				allocs = append(allocs, a)
			}
			for i, health := range c.here {
				add(draining, health, i < c.marked)
			}
			for _, health := range c.there {
				add(other, health, false)
			}
			snap, err := store.Snapshot()
			must.NoError(t, err)
			res, err := handleJob(snap, job, allocs, 0)
			must.NoError(t, err)
			test.Len(t, c.want, res.drain)
		})
	}
}

// TestDrain_UnhealthyReplacements follows a drain whose replacements never get
// healthy. Without a budget it goes on after each healthy_deadline, one at a time,
// as documented, until none is healthy. With a budget it stops.
func TestDrain_UnhealthyReplacements(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name   string
		budget *structs.DisruptionBudget
		want   int
	}{
		{"max_parallel only", nil, 0},
		{"max_unavailable 1", &structs.DisruptionBudget{MaxUnavailable: "1"}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := reviewJob(3)
			job.TaskGroups[0].Disruption = c.budget
			cl := newReviewCluster(t, job)
			for _, a := range cl.running() {
				must.NoError(t, cl.drainNode(a.NodeID, nil, ""))
			}
			for range 8 {
				before := cl.done["drain"]
				cl.drainer()
				must.LessEq(t, 1, cl.done["drain"]-before)
				cl.schedule()
				var updates []*structs.Allocation
				for _, a := range cl.running() {
					if !a.DeploymentStatus.HasHealth() {
						a = a.Copy()
						a.ClientStatus = structs.AllocClientStatusRunning
						a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(false), Timestamp: time.Now()}
						updates = append(updates, a)
					}
				}
				must.NoError(t, cl.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, cl.h.NextIndex(), updates))
			}
			test.Eq(t, c.want, cl.healthy())
		})
	}
}

// TestDrain_UnknownAllocation drains the nodes of two of three allocations while the
// client of the third is disconnected. count - max_parallel = 2 have to stay.
func TestDrain_UnknownAllocation(t *testing.T) {
	ci.Parallel(t)
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced %v", replaced), func(t *testing.T) {
			job := reviewJob(3)
			job.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Hour)
			must.NoError(t, job.Validate())
			// The least delay a job may have is 5 seconds, which a test need not wait.
			job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: time.Millisecond, DelayFunction: "constant"}
			cl := newReviewCluster(t, job)
			runs := cl.running()
			must.NoError(t, cl.h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, cl.h.NextIndex(), runs[0].NodeID,
				structs.NodeStatusDisconnected, time.Now().Unix(), nil))
			cl.pending = true
			cl.schedule()
			want := 0 // 2 are healthy: none may go
			if replaced {
				time.Sleep(5 * time.Millisecond)
				cl.pending = true
				cl.schedule()
				var updates []*structs.Allocation
				for _, a := range cl.running() {
					if a.ClientStatus == structs.AllocClientStatusPending {
						a = a.Copy()
						a.ClientStatus = structs.AllocClientStatusRunning
						a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: time.Now()}
						updates = append(updates, a)
					}
				}
				must.Len(t, 1, updates)
				must.NoError(t, cl.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, cl.h.NextIndex(), updates))
				want = 1 // 3 are healthy again
			}
			must.Eq(t, 2+want, cl.healthy())
			drained := cl.drainAll(runs[1], runs[2])
			test.Len(t, want, drained, test.Sprintf("%d healthy ones run", cl.healthy()))

			// Its own node may be drained: to move it takes no healthy one away.
			unknown := cl.drainAll(runs[0])
			test.True(t, slices.ContainsFunc(unknown, func(a *structs.Allocation) bool { return a.ID == runs[0].ID }))
		})
	}
}

// TestDrain_Canaries drains the nodes of the running version while as many canaries
// wait for their promotion. One of the three may go at a time.
func TestDrain_Canaries(t *testing.T) {
	ci.Parallel(t)
	for _, budget := range []*structs.DisruptionBudget{nil, {MaxUnavailable: "1"}} {
		t.Run("budget "+budget.String(), func(t *testing.T) {
			job := reviewJob(3)
			tg := job.TaskGroups[0]
			tg.Disruption = budget
			tg.Update = structs.DefaultUpdateStrategy.Copy()
			tg.Update.Canary = 3
			tg.Update.MaxParallel = 1
			cl := newReviewCluster(t, job)
			old := cl.running()
			next := cl.current().Copy()
			next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "2"}
			cl.register(next)
			cl.settle()
			must.Len(t, 6, cl.running())
			drained := cl.drainAll(old...)
			test.Len(t, 1, drained, test.Sprint("allocations of the version that serves go at once"))

			// The canaries take no place of max_parallel.
			var canaries []*structs.Allocation
			for _, a := range cl.running() {
				if a.DeploymentStatus.IsCanary() {
					canaries = append(canaries, a)
				}
			}
			must.Len(t, 3, canaries)
			byCanary := map[bool]int{}
			for _, a := range cl.drainAll(canaries...) {
				byCanary[a.DeploymentStatus.IsCanary()]++
			}
			test.Eq(t, map[bool]int{true: 3, false: 1}, byCanary)
		})
	}
}

// TestDrain_CanariesOfAnotherCount drains the nodes of the running version while the
// canaries of a version with another count wait for their promotion. Until then no more
// run than the version before has, so one of 3 may go when the count goes up.
func TestDrain_CanariesOfAnotherCount(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name          string
		counts        []int // of the versions, each with unpromoted canaries but the first
		canaries      int
		budget        *structs.DisruptionBudget
		want, allowed int
	}{
		{name: "higher", counts: []int{3, 10}, canaries: 10, want: 1},
		{name: "higher, one canary", counts: []int{3, 10}, canaries: 1, want: 1},
		{name: "higher, budget", counts: []int{3, 10}, canaries: 1, budget: &structs.DisruptionBudget{MaxUnavailable: "1"}, want: 1, allowed: 1},
		{name: "two versions that were not promoted", counts: []int{3, 6, 10}, canaries: 2, want: 1},
		{name: "lower", counts: []int{5, 3}, canaries: 1, want: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := reviewJob(c.counts[0])
			tg := job.TaskGroups[0]
			tg.Update = structs.DefaultUpdateStrategy.Copy()
			tg.Disruption = c.budget
			cl := newReviewCluster(t, job)
			for range 20 {
				must.NoError(t, cl.h.State.UpsertNode(structs.MsgTypeTestSetup, cl.h.NextIndex(), mock.Node()))
			}
			for i, count := range c.counts[1:] {
				next := cl.current().Copy()
				next.TaskGroups[0].Count = count
				next.TaskGroups[0].Update.Canary = c.canaries
				next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": fmt.Sprint(i)}
				cl.register(next)
				cl.settle()
			}
			var old []*structs.Allocation
			for _, a := range cl.running() {
				if !a.DeploymentStatus.IsCanary() {
					old = append(old, a)
				}
			}
			must.Len(t, min(c.counts[0], c.counts[len(c.counts)-1]), old)
			if c.budget != nil {
				status, _, err := cl.h.State.DisruptionStatusByJob(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				test.Eq(t, c.counts[0], status[tg.Name].DesiredCount)
				test.Eq(t, c.allowed, status[tg.Name].DisruptionsAllowed)
			}
			test.Len(t, c.want, cl.drainAll(old...))
		})
	}
}

// TestDrain_FailedRollout drains the nodes of the version that serves after the rollout of one with
// a higher count failed on its way. The places get the version before, up to its count, so one of
// its 3 may go: with the count of the version that failed the drain waited for ever.
func TestDrain_FailedRollout(t *testing.T) {
	ci.Parallel(t)
	for name, budget := range map[string]*structs.DisruptionBudget{"max_parallel": nil, "budget": {MaxUnavailable: "1"}} {
		t.Run(name, func(t *testing.T) {
			job := reviewJob(3)
			job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
			job.TaskGroups[0].Disruption = budget
			cl := newReviewCluster(t, job)
			for range 20 {
				must.NoError(t, cl.h.State.UpsertNode(structs.MsgTypeTestSetup, cl.h.NextIndex(), mock.Node()))
			}
			next := cl.current().Copy()
			next.Stable = false // as Job.Register does
			next.TaskGroups[0].Count = 10
			next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "2"}
			cl.register(next)
			cl.schedule()

			var old, failed []*structs.Allocation
			for _, a := range cl.running() {
				if a.Job.Version != cl.current().Version {
					old = append(old, a)
					continue
				}
				a = a.Copy()
				a.ClientStatus = structs.AllocClientStatusRunning
				a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(false), Timestamp: time.Now()}
				failed = append(failed, a)
			}
			must.Len(t, 3, old)
			must.Positive(t, len(failed))
			must.NoError(t, cl.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, cl.h.NextIndex(), failed))
			d, err := cl.h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.NoError(t, cl.h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, cl.h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
				DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: d.ID, Status: structs.DeploymentStatusFailed}}))

			if budget != nil {
				status, _, err := cl.h.State.DisruptionStatusByJob(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				test.Eq(t, 3, status["web"].DesiredCount)
				test.Eq(t, 1, status["web"].DisruptionsAllowed)
			}
			test.Len(t, 1, cl.drainAll(old...))
		})
	}
}

// TestDrain_ScaledAfterFailedCanaries scales the group up after the deployment failed
// before the promotion. What is added runs then, beside the 3 of the version before: 5.
func TestDrain_ScaledAfterFailedCanaries(t *testing.T) {
	ci.Parallel(t)
	job := reviewJob(3)
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	cl := newReviewCluster(t, job)
	for range 20 {
		must.NoError(t, cl.h.State.UpsertNode(structs.MsgTypeTestSetup, cl.h.NextIndex(), mock.Node()))
	}
	next := cl.current().Copy()
	next.TaskGroups[0].Count = 10
	next.TaskGroups[0].Update.Canary = 1
	next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "2"}
	cl.register(next)
	cl.settle()
	d, err := cl.h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NoError(t, cl.h.State.UpdateDeploymentStatus(structs.MsgTypeTestSetup, cl.h.NextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: d.ID, Status: structs.DeploymentStatusFailed}}))
	_, err = cl.h.State.ScaleJob(structs.MsgTypeTestSetup, cl.h.NextIndex(), job.Namespace, job.ID, "web", 12, 0)
	must.NoError(t, err)
	cl.pending = true
	cl.settle()
	runs := cl.running()
	must.Len(t, 5, runs)
	test.Len(t, 1, cl.drainAll(runs...))
}

// TestDrain_Gate drains while a version waits for its approval. The version before
// keeps its count and its groups (job-specification/gate), so max_parallel and the
// budget are to be those of its count, 6: one at a time.
func TestDrain_Gate(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name   string
		budget *structs.DisruptionBudget
		change func(*structs.Job)
	}{
		{"lower count", nil, func(j *structs.Job) { j.TaskGroups[0].Count = 2 }},
		{"lower count, budget", &structs.DisruptionBudget{MaxUnavailable: "1"}, func(j *structs.Job) {
			j.TaskGroups[0].Count = 2
			j.TaskGroups[0].Migrate.MaxParallel = 6
		}},
		{"higher count", nil, func(j *structs.Job) { j.TaskGroups[0].Count = 10 }},
		{"group removed", nil, func(j *structs.Job) { j.TaskGroups[0].Name = "other" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := reviewJob(6)
			job.TaskGroups[0].Disruption = c.budget
			job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
			cl := newReviewCluster(t, job)
			runs := cl.running()
			next := cl.current().Copy()
			next.Gated = true
			next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "2"}
			c.change(next)
			cl.register(next)
			cl.settle()
			d, err := cl.h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.True(t, d.WaitsForApproval())
			must.Len(t, 6, cl.running())

			test.Len(t, 1, cl.drainAll(runs...))
			test.False(t, cl.pass().done, test.Sprint("the job is watched no more, with allocations on draining nodes"))
		})
	}
}

// TestDisruption_ReserveAfterMoves drains allocations that a deployment placed. Their
// replacements are placed by it too, so PlacedAllocs passes what it has updated: with
// two of the old version left nothing is reserved for its next step.
func TestDisruption_ReserveAfterMoves(t *testing.T) {
	ci.Parallel(t)

	const required = 3
	job := reviewJob(6)
	tg := job.TaskGroups[0]
	tg.Disruption = &structs.DisruptionBudget{MinHealthy: fmt.Sprint(required)}
	tg.Update = structs.DefaultUpdateStrategy.Copy()
	tg.Update.MaxParallel = 2
	cl := newReviewCluster(t, job)
	next := cl.current().Copy()
	next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "2"}
	cl.register(next)
	cl.schedule()   // 2 are updated
	cl.clients(100) // and healthy: 6

	evict := func() (evicted int) {
		for _, a := range cl.running() {
			if a.Job.Version != 1 || !a.HealthyForDisruption() {
				continue
			}
			ok, err := cl.h.State.EvictAlloc(structs.MsgTypeTestSetup, cl.h.NextIndex(), &structs.AllocEvictRequest{AllocID: a.ID})
			if err != nil {
				must.ErrorIs(t, err, structs.ErrDisruptionBudgetExceeded)
				return evicted
			}
			must.True(t, ok)
			evicted++
			cl.pending = true
		}
		return evicted
	}
	for step := range 4 {
		before := cl.healthy()
		evicted := evict()
		cl.schedule()
		d, err := cl.h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		ds := d.TaskGroups[tg.Name]
		must.GreaterEq(t, required, cl.healthy(), must.Sprintf(
			"step %d: %d were healthy, %d evicted, then the deployment took its step (placed %d of %d)",
			step, before, evicted, ds.PlacedAllocs, ds.DesiredTotal))
		cl.clients(100)
	}
}

// storeRaft writes to the store what the drainer sends to Raft. before, when set, runs
// once before the first mark is written.
type storeRaft struct {
	t      *testing.T
	h      *scheduler.Harness
	l      sync.Mutex
	before func()
	evals  int
	done   map[string]bool
}

func (r *storeRaft) AllocUpdateDesiredTransition(allocs map[string]*structs.DesiredTransition,
	evals []*structs.Evaluation, inBudget bool) (uint64, error) {

	r.l.Lock()
	defer r.l.Unlock()
	if r.before != nil {
		r.before()
		r.before = nil
	}
	r.evals += len(evals)
	index := r.h.NextIndex()
	update := r.h.State.UpdateAllocsDesiredTransitions
	if inBudget {
		update = r.h.State.UpdateAllocsDesiredTransitionsInBudget
	}
	return index, update(structs.MsgTypeTestSetup, index, allocs, evals)
}

func (r *storeRaft) NodesDrainComplete(nodes []string, _ *structs.NodeEvent) (uint64, error) {
	r.l.Lock()
	defer r.l.Unlock()
	index := r.h.NextIndex()
	for _, id := range nodes {
		r.done[id] = true
		if err := r.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, index, id, nil, false, time.Now().Unix(), nil, nil, ""); err != nil {
			return 0, err
		}
	}
	return index, nil
}

func (r *storeRaft) NodeEvent(string, *structs.NodeEvent) (uint64, error) {
	r.t.Error("no volume has a claim in these tests")
	return 0, nil
}

// until waits up to 5 seconds for f under the lock, and returns whether it held.
func (r *storeRaft) until(f func() bool) bool {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		r.l.Lock()
		ok := f()
		r.l.Unlock()
		if ok {
			return true
		}
	}
	return false
}

// startDrainer runs the real drainer on the state of h.
func startDrainer(t *testing.T, h *scheduler.Harness, before func()) *storeRaft {
	return startDrainerWith(t, h, before, GetDrainingJobWatcher)
}

func startDrainerWith(t *testing.T, h *scheduler.Harness, before func(), jobs DrainingJobWatcherFactory) *storeRaft {
	return startDrainerLogging(t, h, before, jobs, testlog.HCLogger(t))
}

func startDrainerLogging(t *testing.T, h *scheduler.Harness, before func(), jobs DrainingJobWatcherFactory, logger hclog.Logger) *storeRaft {
	r := &storeRaft{t: t, h: h, before: before, done: map[string]bool{}}
	d := NewNodeDrainer(&NodeDrainerConfig{
		Logger: logger, Raft: r, JobFactory: jobs, NodeFactory: GetNodeWatcherFactory(),
		DrainDeadlineFactory: GetDeadlineNotifier, StateQueriesPerSecond: 100, BatchUpdateInterval: 10 * time.Millisecond,
	})
	d.SetEnabled(true, h.State)
	t.Cleanup(func() { d.SetEnabled(false, nil) })
	return r
}

// TestDrain_EvictionBeforeTheMark evicts an allocation between the decision of the
// drainer and its write, which waits for a batch of up to a second. The budget allows
// one of the two.
func TestDrain_EvictionBeforeTheMark(t *testing.T) {
	ci.Parallel(t)
	job := reviewJob(3)
	job.TaskGroups[0].Disruption = &structs.DisruptionBudget{MaxUnavailable: "1"}
	cl := newReviewCluster(t, job)
	runs := cl.running()
	must.NoError(t, cl.drainNode(runs[0].NodeID, nil, ""))
	var log lockedBuffer
	r := startDrainerLogging(t, cl.h, func() {
		ok, err := cl.h.State.EvictAlloc(structs.MsgTypeTestSetup, cl.h.NextIndex(), &structs.AllocEvictRequest{AllocID: runs[1].ID})
		must.NoError(t, err)
		must.True(t, ok)
	}, GetDrainingJobWatcher, hclog.New(&hclog.LoggerOptions{Output: &log, Level: hclog.Debug}))
	must.True(t, r.until(func() bool { return r.evals > 0 }))
	test.GreaterEq(t, 2, cl.healthy(), test.Sprint("healthy allocations of 3 with max_unavailable = 1"))

	// Nobody asked for the mark, so only the log says that it was refused.
	refused := "the disruption budget did not allow to mark an allocation"
	test.True(t, r.until(func() bool { return strings.Contains(log.String(), refused) }))
	test.StrContains(t, log.String(), "alloc_id="+runs[0].ID)
	test.StrNotContains(t, log.String(), "alloc_id="+runs[1].ID)
}

// lockedBuffer is a buffer that the drainer writes while the test reads.
type lockedBuffer struct {
	l sync.Mutex
	b strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.l.Lock()
	defer b.l.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.l.Lock()
	defer b.l.Unlock()
	return b.b.String()
}

// TestDrain_DeadlinePassesBudget drains every node of a job with a deadline that is over:
// the disruption budget holds nothing back then.
func TestDrain_DeadlinePassesBudget(t *testing.T) {
	ci.Parallel(t)
	job := reviewJob(3)
	job.TaskGroups[0].Disruption = &structs.DisruptionBudget{MaxUnavailable: "0"}
	cl := newReviewCluster(t, job)
	for _, a := range cl.running() {
		must.NoError(t, cl.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, cl.h.NextIndex(), a.NodeID,
			&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: -1}, StartedAt: time.Now()}, false, time.Now().Unix(), nil, nil, ""))
	}
	r := startDrainer(t, cl.h, nil)
	must.True(t, r.until(func() bool { return len(r.done) == 3 }))
	test.Eq(t, 0, cl.healthy())
}

// TestDrain_Sysbatch drains a node with an allocation of a sysbatch job, which ends by
// itself. The drain then has to end too, as with a batch job.
func TestDrain_Sysbatch(t *testing.T) {
	ci.Parallel(t)
	for _, typ := range []string{structs.JobTypeBatch, structs.JobTypeSysBatch} {
		t.Run(typ, func(t *testing.T) {
			h := scheduler.NewHarness(t)
			node := mock.Node()
			must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
			job := mock.BatchJob()
			if typ == structs.JobTypeSysBatch {
				job = mock.SystemBatchJob()
			}
			must.Eq(t, typ, job.Type)
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
			a := mock.Alloc()
			a.Job, a.JobID, a.NodeID, a.TaskGroup = job, job.ID, node.ID, job.TaskGroups[0].Name
			a.ClientStatus = structs.AllocClientStatusRunning
			must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{a}))
			must.NoError(t, h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, h.NextIndex(), node.ID,
				&structs.DrainStrategy{StartedAt: time.Now()}, false, time.Now().Unix(), nil, nil, ""))
			r := startDrainer(t, h, nil)
			time.Sleep(300 * time.Millisecond) // the drainer looked at it
			stored, err := h.State.AllocByID(nil, a.ID)
			must.NoError(t, err)
			must.False(t, stored.DesiredTransition.ShouldMigrate(), must.Sprint("the drain does not wait for the end"))
			up := a.Copy()
			up.ClientStatus = structs.AllocClientStatusComplete
			r.l.Lock()
			must.NoError(t, h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{up}))
			r.l.Unlock()
			test.True(t, r.until(func() bool { return r.done[node.ID] }), test.Sprint("the node still drains, and nothing runs on it"))
		})
	}
}

// TestDrain_SysbatchDeadline: a sysbatch allocation that does not end is stopped when the
// deadline of the drain comes, not before.
func TestDrain_SysbatchDeadline(t *testing.T) {
	ci.Parallel(t)
	h := scheduler.NewHarness(t)
	node := mock.Node()
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	job := mock.SystemBatchJob()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	a := mock.Alloc()
	a.Job, a.JobID, a.NodeID, a.TaskGroup = job, job.ID, node.ID, job.TaskGroups[0].Name
	a.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{a}))
	deadline := time.Now().Add(time.Second)
	must.NoError(t, h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, h.NextIndex(), node.ID,
		&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Second}, ForceDeadline: deadline, StartedAt: time.Now()},
		false, time.Now().Unix(), nil, nil, ""))
	r := startDrainer(t, h, nil)
	isStopped := func() bool {
		stored, err := h.State.AllocByID(nil, a.ID)
		must.NoError(t, err)
		return stored.DesiredTransition.ShouldMigrate()
	}
	must.True(t, r.until(isStopped))
	must.False(t, time.Now().Before(deadline), must.Sprint("it was stopped before the deadline"))
}

// TestDrain_LostEvaluation drains a node with an allocation that is marked already and
// whose evaluation was deleted. Something has to evaluate the job, or the drain never
// ends without a deadline.
//
// TestDrain_LostEvaluationOfOwnMark is the same for a mark that the drainer itself wrote.
func TestDrain_LostEvaluation(t *testing.T) {
	ci.Parallel(t)
	cl := newReviewCluster(t, reviewJob(3))
	a := cl.running()[0]
	must.NoError(t, cl.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, cl.h.NextIndex(),
		map[string]*structs.DesiredTransition{a.ID: {Migrate: pointer.Of(true)}}, nil))
	must.NoError(t, cl.drainNode(a.NodeID, nil, ""))
	r := startDrainer(t, cl.h, nil)
	test.True(t, r.until(func() bool { return r.evals > 0 }), test.Sprint("nothing evaluates the job"))
}

func TestDrain_LostEvaluationOfOwnMark(t *testing.T) {
	ci.Parallel(t)
	cl := newReviewCluster(t, reviewJob(3))
	a := cl.running()[0]
	must.NoError(t, cl.drainNode(a.NodeID, nil, ""))
	r := startDrainerWith(t, cl.h, nil, func(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger hclog.Logger) DrainingJobWatcher {
		return newDrainingJobWatcher(ctx, limiter, state, logger, 200*time.Millisecond)
	})
	must.True(t, r.until(func() bool { return r.evals == 1 }))
	time.Sleep(100 * time.Millisecond) // the drainer waits for the next change
	r.l.Lock()
	evals, err := cl.h.State.EvalsByJob(nil, a.Namespace, a.JobID)
	must.NoError(t, err)
	i := slices.IndexFunc(evals, func(e *structs.Evaluation) bool { return e.Status == structs.EvalStatusPending })
	must.NonNegative(t, i)
	must.NoError(t, cl.h.State.DeleteEval(cl.h.NextIndex(), []string{evals[i].ID}, nil, false))
	r.l.Unlock()
	test.True(t, r.until(func() bool { return r.evals == 2 }), test.Sprint("nothing evaluates the job"))
}

// TestDrain_FirstEvaluationLost drains a node while the first evaluation of a version is
// open. The budget keeps room for its step. The evaluation is deleted, so that the
// version has no deployment: the drain goes on without a change of the job.
func TestDrain_FirstEvaluationLost(t *testing.T) {
	ci.Parallel(t)
	job := reviewJob(3)
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.TaskGroups[0].Disruption = &structs.DisruptionBudget{MaxUnavailable: "1"}
	cl := newReviewCluster(t, job)
	next := cl.current().Copy()
	next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "2"}
	cl.register(next)
	eval := mock.Eval()
	eval.Namespace, eval.JobID, eval.Type = job.Namespace, job.ID, job.Type
	must.NoError(t, cl.h.State.UpsertEvals(structs.MsgTypeTestSetup, cl.h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, cl.drainNode(cl.running()[0].NodeID, nil, ""))

	r := startDrainerWith(t, cl.h, nil, func(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger hclog.Logger) DrainingJobWatcher {
		return newDrainingJobWatcher(ctx, limiter, state, logger, 200*time.Millisecond)
	})
	time.Sleep(500 * time.Millisecond)
	r.l.Lock()
	test.Eq(t, 0, r.evals)
	must.NoError(t, cl.h.State.DeleteEval(cl.h.NextIndex(), []string{eval.ID}, nil, false))
	r.l.Unlock()
	test.True(t, r.until(func() bool { return r.evals > 0 }), test.Sprint("the drain waits for a step that does not come"))
}

// TestDrain_LostEvaluationAgain deletes each evaluation that the drainer creates for a
// marked allocation. A new one comes once per interval, not in a loop, and none while
// one waits or after one was processed.
func TestDrain_LostEvaluationAgain(t *testing.T) {
	ci.Parallel(t)

	const interval = 200 * time.Millisecond
	cl := newReviewCluster(t, reviewJob(3))
	a := cl.running()[0]
	must.NoError(t, cl.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, cl.h.NextIndex(),
		map[string]*structs.DesiredTransition{a.ID: {Migrate: pointer.Of(true)}}, nil))
	must.NoError(t, cl.drainNode(a.NodeID, nil, ""))
	pending := func() (ids []string) {
		evals, err := cl.h.State.EvalsByJob(nil, a.Namespace, a.JobID)
		must.NoError(t, err)
		for _, e := range evals {
			if e.Status == structs.EvalStatusPending {
				ids = append(ids, e.ID)
			}
		}
		return ids
	}
	start := time.Now()
	r := startDrainerWith(t, cl.h, nil, func(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger hclog.Logger) DrainingJobWatcher {
		return newDrainingJobWatcher(ctx, limiter, state, logger, interval)
	})
	for round := range 3 {
		must.True(t, r.until(func() bool { return r.evals == round+1 }), must.Sprintf("no evaluation after %d", round))
		r.l.Lock()
		must.Len(t, 1, pending())
		must.NoError(t, cl.h.State.DeleteEval(cl.h.NextIndex(), pending(), nil, false))
		r.l.Unlock()
	}
	must.True(t, r.until(func() bool { return r.evals == 4 }))
	test.GreaterEq(t, 3*interval, time.Since(start))

	// One waits now, and is processed: no more are created.
	time.Sleep(3 * interval)
	r.l.Lock()
	defer r.l.Unlock()
	test.Eq(t, 4, r.evals)
}

// TestMarkEvaluated tests which evaluations of a job see a mark that was written at the
// index 100.
func TestMarkEvaluated(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name   string
		change func(*structs.Evaluation)
		want   bool
	}{
		{"pending", func(*structs.Evaluation) {}, true},
		{"waits for a time", func(e *structs.Evaluation) { e.WaitUntil = time.Now().Add(time.Hour) }, false},
		{"the time is over", func(e *structs.Evaluation) { e.WaitUntil = time.Now().Add(-time.Hour) }, true},
		{"blocked", func(e *structs.Evaluation) { e.Status = structs.EvalStatusBlocked }, false},
		{"processed before the mark", func(e *structs.Evaluation) { e.Status, e.SnapshotIndex = structs.EvalStatusComplete, 99 }, false},
		{"processed after it", func(e *structs.Evaluation) { e.Status, e.SnapshotIndex = structs.EvalStatusComplete, 100 }, true},
		{"failed after it", func(e *structs.Evaluation) { e.Status, e.SnapshotIndex = structs.EvalStatusFailed, 100 }, true},
		{"cancelled", func(e *structs.Evaluation) { e.Status, e.SnapshotIndex = structs.EvalStatusCancelled, 100 }, false},
		{"of another job", func(e *structs.Evaluation) { e.JobID += "-2" }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := state.TestStateStore(t)
			alloc := mock.Alloc()
			alloc.AllocModifyIndex = 100
			e := mock.Eval()
			e.JobID, e.Status = alloc.JobID, structs.EvalStatusPending
			c.change(e)
			must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, 110, []*structs.Evaluation{e}))
			snap, err := store.Snapshot()
			must.NoError(t, err)
			got, err := markEvaluated(snap, alloc)
			must.NoError(t, err)
			must.Eq(t, c.want, got)
		})
	}
}

// TestEvict_DuringInPlaceUpdate evicts an allocation after the scheduler took its
// snapshot and before its plan, which updates the allocation in place, is written.
func TestEvict_DuringInPlaceUpdate(t *testing.T) {
	ci.Parallel(t)
	cl := newReviewCluster(t, reviewJob(3))
	next := cl.current().Copy()
	next.TaskGroups[0].Count = 4 // changes nothing in the tasks
	cl.register(next)
	a := cl.running()[0]
	eval := cl.eval(next)
	must.NoError(t, cl.h.State.UpsertEvals(structs.MsgTypeTestSetup, cl.h.NextIndex(), []*structs.Evaluation{eval}))
	sched := cl.h.Scheduler(scheduler.NewServiceScheduler)
	ok, err := cl.h.State.EvictAlloc(structs.MsgTypeTestSetup, cl.h.NextIndex(), &structs.AllocEvictRequest{AllocID: a.ID})
	must.NoError(t, err)
	must.True(t, ok)
	must.NoError(t, sched.Process(eval))

	got, err := cl.h.State.AllocByID(nil, a.ID)
	must.NoError(t, err)
	must.Eq(t, 1, got.Job.Version, must.Sprint("the plan did not update the allocation"))
	test.True(t, got.DesiredTransition.ShouldMigrate(), test.Sprint("the eviction was answered with success and is gone"))
}

// TestDrain_StoppedByTheServers drains a node with an allocation that the servers stop,
// before the drain or during it, and whose client ends it later. The drain has to end
// then, whatever became of the group and the job of the allocation.
func TestDrain_StoppedByTheServers(t *testing.T) {
	ci.Parallel(t)
	jobs := map[string]func() *structs.Job{
		structs.JobTypeService:  mock.Job,
		structs.JobTypeBatch:    mock.BatchJob,
		structs.JobTypeSysBatch: mock.SystemBatchJob,
		structs.JobTypeSystem:   mock.SystemJob,
	}
	changes := map[string]func(*structs.Job){
		"scaled down":   func(j *structs.Job) { j.TaskGroups[0].Count = 0 },
		"group removed": func(j *structs.Job) { j.TaskGroups[0].Name = "other" },
		"job stopped":   func(j *structs.Job) { j.Stop = true },
	}
	for typ, newJob := range jobs {
		for change, apply := range changes {
			for _, during := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, during the drain %v", typ, change, during), func(t *testing.T) {
					ci.Parallel(t)
					h := scheduler.NewHarness(t)
					node := mock.Node()
					must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
					job := newJob()
					must.Eq(t, typ, job.Type)
					must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
					a := mock.Alloc()
					a.Job, a.JobID, a.NodeID, a.TaskGroup = job, job.ID, node.ID, job.TaskGroups[0].Name
					a.ClientStatus = structs.AllocClientStatusRunning
					must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{a}))

					stop := func() {
						next := job.Copy()
						apply(next)
						must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
						stopped := a.Copy()
						stopped.DesiredStatus = structs.AllocDesiredStatusStop
						must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{stopped}))
					}
					if !during {
						stop()
					}
					must.NoError(t, h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, h.NextIndex(), node.ID,
						&structs.DrainStrategy{StartedAt: time.Now()}, false, time.Now().Unix(), nil, nil, ""))
					r := startDrainer(t, h, nil)
					locked := func(f func()) {
						time.Sleep(300 * time.Millisecond) // the drainer looked at what is there
						r.l.Lock()
						defer r.l.Unlock()
						f()
					}
					if during {
						locked(stop)
					}
					locked(func() {
						// A drain does not wait for the allocations of system jobs.
						must.Eq(t, typ == structs.JobTypeSystem, r.done[node.ID], must.Sprint("the client still runs the allocation"))
						stored, err := h.State.AllocByID(nil, a.ID)
						must.NoError(t, err)
						up := stored.Copy()
						up.ClientStatus = structs.AllocClientStatusComplete
						must.NoError(t, h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{up}))
					})
					test.True(t, r.until(func() bool { return r.done[node.ID] }), test.Sprint("the node still drains, and nothing runs on it"))
				})
			}
		}
	}
}

// TestDrain_StoppedTakesNoPlace drains two nodes with an allocation each that runs and one
// that the servers stopped and the client still runs. max_parallel is 1: the drain moves
// one that runs.
func TestDrain_StoppedTakesNoPlace(t *testing.T) {
	ci.Parallel(t)
	cl := newReviewCluster(t, reviewJob(3))
	runs := cl.running()
	for _, a := range runs[:2] {
		stopped := a.Copy()
		stopped.ID = uuid.Generate()
		stopped.DesiredStatus = structs.AllocDesiredStatusStop
		must.NoError(t, cl.h.State.UpsertAllocs(structs.MsgTypeTestSetup, cl.h.NextIndex(), []*structs.Allocation{stopped}))
	}
	must.NoError(t, cl.drainNode(runs[0].NodeID, nil, ""))
	must.NoError(t, cl.drainNode(runs[1].NodeID, nil, ""))
	snap, err := cl.h.State.Snapshot()
	must.NoError(t, err)
	allocs := cl.allocs()
	slices.Reverse(allocs) // the stopped ones first
	res, err := handleJob(snap, cl.current(), allocs, 0)
	must.NoError(t, err)
	must.Len(t, 1, res.drain)
	test.False(t, res.drain[0].ServerTerminalStatus())
}

// TestDrain_GroupRemovedBeforeTheGate drains the node of an allocation whose group was
// removed by a version that no evaluation saw before the next one, which waits for its
// approval. No version that runs has the group.
func TestDrain_GroupRemovedBeforeTheGate(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name     string
		deadline time.Duration
		back     bool // the version that waits has the group again
	}{
		{"no deadline", 0, false},
		{"after the deadline", -1, false},
		{"no deadline, the version that waits has the group", 0, true},
		{"after the deadline, the version that waits has the group", -1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := reviewJob(1)
			old := job.TaskGroups[0].Copy()
			old.Name = "old"
			old.Disruption = &structs.DisruptionBudget{MinHealthy: "1"}
			job.TaskGroups = append(job.TaskGroups, old)
			job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
			job.Constraints = append(job.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts, RTarget: "true"})
			m := &mix{t: t, h: scheduler.NewHarness(t), done: map[string]int{}, job: job.NamespacedID(), rnd: newRand(1)}
			for range 6 {
				must.NoError(t, m.h.State.UpsertNode(structs.MsgTypeTestSetup, m.h.NextIndex(), mock.Node()))
			}
			cl := &reviewCluster{m}
			cl.register(job)
			cl.settle()
			must.Eq(t, 2, cl.healthy())

			second := cl.current().Copy()
			second.TaskGroups = second.TaskGroups[:1]
			cl.register(second)
			third := cl.current().Copy()
			third.Gated = true
			third.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "3"}
			if c.back {
				third.TaskGroups = append(third.TaskGroups, old)
			}
			cl.register(third)
			cl.settle()
			d, err := cl.h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.True(t, d.WaitsForApproval())

			runs := cl.running()
			i := slices.IndexFunc(runs, func(a *structs.Allocation) bool { return a.TaskGroup == "old" })
			must.NonNegative(t, i, must.Sprint("the gate stopped it"))
			a := runs[i]
			must.NoError(t, cl.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, cl.h.NextIndex(), a.NodeID,
				&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: c.deadline}, StartedAt: time.Now()}, false, time.Now().Unix(), nil, nil, ""))
			r := startDrainer(t, cl.h, nil)
			ended := r.until(func() bool {
				if r.evals > 0 {
					cl.pending = true
					cl.schedule()
					cl.clients(100)
				}
				return r.done[a.NodeID]
			})
			r.l.Lock()
			defer r.l.Unlock()
			got, err := cl.h.State.AllocByID(nil, a.ID)
			must.NoError(t, err)
			test.True(t, ended, test.Sprint("the node still drains"))
			test.True(t, got.TerminalStatus(), test.Sprintf("it runs on, marked %v, evaluations %d", got.DesiredTransition.ShouldMigrate(), r.evals))
		})
	}
}
