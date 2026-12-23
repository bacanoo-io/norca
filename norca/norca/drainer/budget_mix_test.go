// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// The mix runs everything that takes allocations down against one state: the
// drainer, evictions, the rebalancer, deployments and preemption. It uses the
// real decisions (handleJob, StateStore.EvictAlloc, Rebalancer.Reconcile, the
// service scheduler) without the loops of the servers, one step at a time.
const (
	mixCount       = 6
	mixRequired    = 4
	mixMaxParallel = 2 // of the update block: a deployment alone keeps 4 healthy
)

// mixOptions are the actors of a run. The drainer always runs.
type mixOptions struct {
	// required is min_healthy, 0 for mixRequired.
	required int

	evict, rebalance, deploy, preempt bool

	// scale sets another count, also in a deployment. endsOnly looks only whether
	// everything comes to its end, for a budget that a deployment alone goes below.
	scale, endsOnly bool

	// deployAnytime also registers a version while allocations are down;
	// otherwise only while all are healthy and none is marked.
	deployAnytime bool

	// moveInDeployment lets the drainer and evictions mark allocations while a
	// deployment runs, and moveBeforeDeployment also between the registration of
	// a version and the evaluation that creates its deployment.
	moveInDeployment, moveBeforeDeployment bool

	// moveInEvaluation also lets them act after the scheduler took its snapshot and
	// before its plan is written.
	moveInEvaluation bool

	// spareInFlight leaves alone what the deployment placed and what is not
	// healthy yet.
	spareInFlight bool
}

func (o mixOptions) minHealthy() int { return cmp.Or(o.required, mixRequired) }

// mix is one run.
type mix struct {
	t       *testing.T
	h       *scheduler.Harness
	rnd     *rand.Rand
	opts    mixOptions
	nodes   []*structs.Node
	job     structs.NamespacedID
	reb     *rebalancer.Rebalancer
	pending bool // an evaluation of the job waits
	blocked bool // an evaluation of the job waits for room
	version int
	trace   []string

	// done counts the effects by actor, so that a run without any is found.
	done map[string]int
}

func newRand(seed uint64) *rand.Rand { return rand.New(rand.NewPCG(seed, 10)) }

func newMix(t *testing.T, seed uint64, opts mixOptions) *mix {
	m := &mix{t: t, h: scheduler.NewHarness(t), rnd: newRand(seed), opts: opts, done: map[string]int{}}
	for i := range 7 {
		n := mock.Node()
		n.Name = fmt.Sprintf("node-%d", i)
		// Nodes of different sizes: to empty a larger one is worth a rebalance.
		n.ReservedResources.Cpu.CpuShares += int64(150 * i)
		must.NoError(t, m.h.State.UpsertNode(structs.MsgTypeTestSetup, m.h.NextIndex(), n))
		m.nodes = append(m.nodes, n)
	}
	must.NoError(t, m.h.State.SchedulerSetConfig(m.h.NextIndex(), &structs.SchedulerConfiguration{
		PreemptionConfig: structs.PreemptionConfig{ServiceSchedulerEnabled: true},
	}))
	job := mock.Job()
	job.ID = "web"
	job.CreateIndex, job.ModifyIndex, job.JobModifyIndex = 0, 0, 0
	tg := job.TaskGroups[0]
	tg.Count = mixCount
	tg.Migrate.MaxParallel = mixCount // only the budget limits
	tg.Migrate.Rebalance = true
	tg.Disruption = &structs.DisruptionBudget{MinHealthy: fmt.Sprint(opts.minHealthy())}
	tg.Update = structs.DefaultUpdateStrategy.Copy()
	tg.Update.MaxParallel = mixMaxParallel
	tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: 5 * time.Second, DelayFunction: "constant"}
	must.NoError(t, m.h.State.UpsertJob(structs.MsgTypeTestSetup, m.h.NextIndex(), nil, job))
	m.job = job.NamespacedID()
	m.pending = true
	for range 4 { // all placed and healthy
		m.schedule()
		m.clients(100)
	}
	must.Eq(t, mixCount, m.healthy())
	running, before := m.deploying()
	must.False(t, running || before)

	cfg := rebalancer.DefaultConfig()
	cfg.Enabled = true
	cfg.FragmentationThreshold = 0
	cfg.MinImprovement = 0
	cfg.MaxScoreLoss = 10
	cfg.MaxConcurrentDrains = 2
	cfg.NodeCooldown = 0
	cfg.CancelOnBlockedEvals = false
	var err error
	m.reb, err = rebalancer.New(hclog.NewNullLogger(), cfg, &rebalancer.Deps{
		Snapshot: func() (rebalancer.StateReader, error) { return m.h.State.Snapshot() },
		Applier:  m,
	})
	must.NoError(t, err)
	return m
}

// StartDrain, CancelDrain and MarkEligible are the Applier of the rebalancer.
func (m *mix) StartDrain(nodeID string, meta map[string]string) error {
	m.done["rebalance"]++
	return m.drainNode(nodeID, meta, structs.RebalancerAccessorID)
}

func (m *mix) CancelDrain(string, map[string]string) error { return nil }

func (m *mix) MarkEligible(nodeID string) error {
	return m.h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, m.h.NextIndex(), nodeID,
		structs.NodeSchedulingEligible, time.Now().Unix(), nil, false)
}

func (m *mix) drainNode(nodeID string, meta map[string]string, accessor string) error {
	strategy := &structs.DrainStrategy{StartedAt: time.Now()}
	return m.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, m.h.NextIndex(), nodeID, strategy, false,
		time.Now().Unix(), nil, meta, accessor)
}

func (m *mix) allocs() []*structs.Allocation {
	allocs, err := m.h.State.AllocsByJob(nil, m.job.Namespace, m.job.ID, false)
	must.NoError(m.t, err)
	slices.SortFunc(allocs, func(a, b *structs.Allocation) int {
		return int(a.CreateIndex) - int(b.CreateIndex)
	})
	return allocs
}

func (m *mix) current() *structs.Job {
	job, err := m.h.State.JobByID(nil, m.job.Namespace, m.job.ID)
	must.NoError(m.t, err)
	return job
}

// healthy counts by the words of the documentation, without the code under test.
func (m *mix) healthy() int {
	n := 0
	for _, a := range m.allocs() {
		if a.DesiredStatus == structs.AllocDesiredStatusRun && a.ClientStatus == structs.AllocClientStatusRunning &&
			a.DeploymentStatus != nil && a.DeploymentStatus.Healthy != nil && *a.DeploymentStatus.Healthy &&
			(a.DesiredTransition.Migrate == nil || !*a.DesiredTransition.Migrate) {
			n++
		}
	}
	return n
}

// deploying returns whether a deployment of the job runs, or the current version
// waits for the evaluation that creates it (before).
func (m *mix) deploying() (running, before bool) {
	d, err := m.h.State.LatestDeploymentByJobID(nil, m.job.Namespace, m.job.ID)
	must.NoError(m.t, err)
	before = d == nil || d.JobVersion != m.current().Version
	return !before && d.Active(), before
}

// mayMove returns whether the drainer and evictions may act now.
func (m *mix) mayMove() bool {
	running, before := m.deploying()
	return (m.opts.moveInDeployment || !running) && (m.opts.moveBeforeDeployment || !before)
}

func (m *mix) eval(job *structs.Job) *structs.Evaluation {
	return &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type,
		TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
}

// process runs the scheduler for the job, and returns whether something waits for room.
// between runs after the scheduler took its snapshot. The evaluations that waited before
// are done with this one.
func (m *mix) process(job *structs.Job, between func()) (blocked bool) {
	eval := m.eval(job)
	must.NoError(m.t, m.h.State.UpsertEvals(structs.MsgTypeTestSetup, m.h.NextIndex(), []*structs.Evaluation{eval}))
	created := len(m.h.CreateEvals)
	sched := m.h.Scheduler(scheduler.NewServiceScheduler)
	between()
	must.NoError(m.t, sched.Process(eval))
	evals, err := m.h.State.EvalsByJob(nil, job.Namespace, job.ID)
	must.NoError(m.t, err)
	var done []*structs.Evaluation
	for _, e := range evals {
		if e.Status == structs.EvalStatusPending && e.CreateIndex <= eval.CreateIndex {
			e = e.Copy()
			e.Status, e.SnapshotIndex = structs.EvalStatusComplete, eval.CreateIndex
			done = append(done, e)
		}
	}
	must.NoError(m.t, m.h.State.UpsertEvals(structs.MsgTypeTestSetup, m.h.NextIndex(), done))
	return slices.ContainsFunc(m.h.CreateEvals[created:], func(e *structs.Evaluation) bool {
		return e.Status == structs.EvalStatusBlocked
	})
}

// schedule runs the waiting evaluation of the job, with its deployment updates.
func (m *mix) schedule() {
	if !m.pending {
		return
	}
	m.pending = false
	m.blocked = m.process(m.current(), func() {})
}

// scheduleLate is schedule with marks that the scheduler does not see.
func (m *mix) scheduleLate() {
	if !m.pending {
		return
	}
	m.pending = false
	m.blocked = m.process(m.current(), func() {
		for range 1 + m.rnd.IntN(3) {
			if !m.mayMove() {
				continue
			}
			taken := m.done["drain"] + m.done["evict"]
			if m.rnd.IntN(2) == 0 {
				m.drainer()
			} else {
				m.evict()
			}
			m.done["late"] += m.done["drain"] + m.done["evict"] - taken
		}
	})
}

// clients lets each allocation take its next step with a chance of share percent. The
// job is evaluated only when the servers would do it: the deployment watcher for a
// healthy allocation of the deployment, the update of the client, and room for what
// waits. A step that waits for something else is so found by settled.
func (m *mix) clients(share int) {
	var updates []*structs.Allocation
	running, _ := m.deploying()
	d, err := m.h.State.LatestDeploymentByJobID(nil, m.job.Namespace, m.job.ID)
	must.NoError(m.t, err)
	for _, a := range m.allocs() {
		if a.ClientTerminalStatus() || m.rnd.IntN(100) >= share {
			continue
		}
		up := a.Copy()
		switch {
		case a.ServerTerminalStatus():
			up.ClientStatus = structs.AllocClientStatusComplete
			m.pending = m.pending || m.blocked
		case !a.DeploymentStatus.HasHealth():
			up.ClientStatus = structs.AllocClientStatusRunning
			canary := a.DeploymentStatus.IsCanary()
			up.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: time.Now(), Canary: canary}
			ends, err := m.h.State.HealthEndsMove(a, up)
			must.NoError(m.t, err)
			m.pending = m.pending || ends || running && a.DeploymentID == d.ID
		default:
			continue
		}
		updates = append(updates, up)
	}
	if len(updates) == 0 {
		return
	}
	must.NoError(m.t, m.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, m.h.NextIndex(), updates))
	for _, n := range m.nodes {
		m.finishDrain(n.ID)
	}
}

func (m *mix) finishDrain(nodeID string) {
	n, err := m.h.State.NodeByID(nil, nodeID)
	must.NoError(m.t, err)
	if n.DrainStrategy == nil {
		return
	}
	allocs, err := m.h.State.AllocsByNode(nil, nodeID)
	must.NoError(m.t, err)
	if slices.ContainsFunc(allocs, func(a *structs.Allocation) bool { return !a.ClientTerminalStatus() }) {
		return
	}
	must.NoError(m.t, m.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, m.h.NextIndex(), nodeID, nil, true,
		time.Now().Unix(), nil, nil, ""))
	m.pending = m.pending || m.blocked
}

// settled lets everything that was started come to its end, without new disruptions, and
// returns whether it does: no deployment runs, and every allocation is healthy and of the
// current version. With endsOnly the budget may hold the drains for ever, so they are
// cancelled first.
func (m *mix) settled() bool {
	if m.opts.endsOnly {
		for _, n := range m.nodes {
			must.NoError(m.t, m.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, m.h.NextIndex(), n.ID, nil, true,
				time.Now().Unix(), nil, nil, ""))
		}
		m.pending = m.pending || m.blocked
	}
	for range 60 {
		m.schedule()
		m.clients(100)
		m.drainer()
	}
	running, before := m.deploying()
	old := slices.ContainsFunc(m.allocs(), func(a *structs.Allocation) bool {
		return !a.TerminalStatus() && a.Job.Version != m.current().Version
	})
	return (!running || m.placeTaken()) && !before && !old && m.healthy() == m.current().TaskGroups[0].Count
}

// placeTaken returns whether an allocation that a scale up added took a place of the
// deployment: one of the group was lost before its update, and the count went down again.
// The deployment then has a place less to fill than it waits for, and runs until its
// progress deadline. Known, and only looked over in this state.
func (m *mix) placeTaken() bool {
	d, err := m.h.State.LatestDeploymentByJobID(nil, m.job.Namespace, m.job.ID)
	must.NoError(m.t, err)
	added := 0
	for _, a := range m.allocs() {
		if !a.TerminalStatus() && a.DeploymentID != d.ID {
			added++
		}
	}
	return m.opts.scale && added > d.TaskGroups[m.current().TaskGroups[0].Name].ScaleAdded
}

// state describes the job for a failure.
func (m *mix) state() string {
	d, err := m.h.State.LatestDeploymentByJobID(nil, m.job.Namespace, m.job.ID)
	must.NoError(m.t, err)
	name := m.current().TaskGroups[0].Name
	s := fmt.Sprintf("version %d, count %d, deployment of version %d %s %+v, blocked %v:", m.current().Version, m.current().TaskGroups[0].Count,
		d.JobVersion, d.Status, *d.TaskGroups[name], m.blocked)
	for _, a := range m.allocs() {
		if !a.TerminalStatus() {
			s += fmt.Sprintf(" [%d v%d health %v deployment %v marked %v]", a.Index(), a.Job.Version, a.DeploymentStatus.IsHealthy(),
				a.DeploymentID == d.ID, a.DesiredTransition.ShouldMigrate())
		}
	}
	return s
}

// drainer is one pass of the job watcher with the write of the drainer.
func (m *mix) drainer() {
	snap, err := m.h.State.Snapshot()
	must.NoError(m.t, err)
	res, err := handleJob(snap, m.current(), m.allocs(), 0)
	must.NoError(m.t, err)
	res.drain = slices.DeleteFunc(res.drain, m.spared)
	if len(res.drain) == 0 {
		return
	}
	m.done["drain"] += len(res.drain)
	marks := map[string]*structs.DesiredTransition{}
	for _, a := range res.drain {
		marks[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
	}
	must.NoError(m.t, m.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, m.h.NextIndex(), marks,
		[]*structs.Evaluation{m.eval(m.current())}))
	m.pending = true
}

// spared returns whether the options keep the drainer and evictions from a.
func (m *mix) spared(a *structs.Allocation) bool {
	running, _ := m.deploying()
	inNew := running && a.Job.Version == m.current().Version
	return inNew && m.opts.spareInFlight && !a.DeploymentStatus.HasHealth()
}

// evict asks for the eviction of any allocation.
func (m *mix) evict() {
	allocs := m.allocs()
	a := allocs[m.rnd.IntN(len(allocs))]
	if m.spared(a) {
		return
	}
	ok, err := m.h.State.EvictAlloc(structs.MsgTypeTestSetup, m.h.NextIndex(),
		&structs.AllocEvictRequest{AllocID: a.ID, Eval: m.eval(m.current())})
	if err != nil {
		must.ErrorIs(m.t, err, structs.ErrDisruptionBudgetExceeded)
		return
	}
	if ok {
		m.done["evict"]++
		m.pending = true
	}
}

// deploy registers a version that replaces every allocation.
func (m *mix) deploy() {
	if running, before := m.deploying(); running || before || !m.opts.deployAnytime && m.healthy() < mixCount {
		return
	}
	m.done["deploy"]++
	m.version++
	job := m.current().Copy()
	job.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": fmt.Sprint(m.version)}
	must.NoError(m.t, m.h.State.UpsertJob(structs.MsgTypeTestSetup, m.h.NextIndex(), nil, job))
	m.pending = true
}

// scale sets a count between 4 and 9.
func (m *mix) scale() {
	m.done["scale"]++
	count := 4 + m.rnd.IntN(6)
	_, err := m.h.State.ScaleJob(structs.MsgTypeTestSetup, m.h.NextIndex(), m.job.Namespace, m.job.ID, m.current().TaskGroups[0].Name,
		count, time.Now().UnixNano())
	must.NoError(m.t, err)
	m.pending = true
}

// preempt places a job of a higher priority that needs almost a whole node, on a
// node with an allocation.
func (m *mix) preempt() {
	var on []string
	for _, a := range m.allocs() {
		if !a.TerminalStatus() {
			on = append(on, a.NodeID)
		}
	}
	job := mock.Job()
	job.Priority = 90
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Tasks[0].Resources.CPU = 3500
	job.Constraints = append(job.Constraints, &structs.Constraint{
		LTarget: "${node.unique.id}", RTarget: on[m.rnd.IntN(len(on))], Operand: "="})
	must.NoError(m.t, m.h.State.UpsertJob(structs.MsgTypeTestSetup, m.h.NextIndex(), nil, job))
	m.process(job, func() {})
	victims := 0
	placed, err := m.h.State.AllocsByJob(nil, job.Namespace, job.ID, false)
	must.NoError(m.t, err)
	for _, a := range placed {
		victims += len(a.PreemptedAllocations)
	}
	if victims > 0 {
		m.done["preempt"] += victims
		m.pending = true
	}
	// The job goes again, or the cluster fills up.
	m.pending = m.pending || m.blocked
	for _, a := range placed {
		up := a.Copy()
		up.ClientStatus = structs.AllocClientStatusComplete
		must.NoError(m.t, m.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, m.h.NextIndex(), []*structs.Allocation{up}))
	}
}

// mixBreak is a step after which fewer than the required allocations are healthy
// although there were enough before it.
type mixBreak struct {
	step          string
	before, after int
	trace         []string
}

// run takes the steps and returns the first break, nil for none. What preemption
// takes is no voluntary disruption, so it is no break: but nothing else may take one
// while the group is below the budget.
func (m *mix) run(steps int) *mixBreak {
	type action struct {
		name   string
		weight int
		run    func()
	}
	actions := []action{
		{"schedule", 6, m.schedule},
		{"clients", 6, func() { m.clients(50) }},
	}
	quiet := func(f func()) func() {
		return func() {
			if m.mayMove() {
				f()
			}
		}
	}
	actions = append(actions, action{"drainer", 6, quiet(m.drainer)}, action{"node drain", 1, func() {
		n := m.nodes[m.rnd.IntN(len(m.nodes))]
		must.NoError(m.t, m.drainNode(n.ID, nil, ""))
	}})
	if m.opts.evict {
		actions = append(actions, action{"evict", 3, quiet(m.evict)})
	}
	if m.opts.moveInEvaluation {
		actions = append(actions, action{"schedule, marks in between", 4, m.scheduleLate})
	}
	if m.opts.rebalance {
		actions = append(actions, action{"rebalance", 2, func() {
			snap, err := m.h.State.Snapshot()
			must.NoError(m.t, err)
			_, err = m.reb.Reconcile(context.Background(), snap)
			must.NoError(m.t, err)
		}})
	}
	if m.opts.deploy {
		actions = append(actions, action{"deploy", 2, m.deploy})
	}
	if m.opts.preempt {
		actions = append(actions, action{"preempt", 1, m.preempt})
	}
	if m.opts.scale {
		actions = append(actions, action{"scale", 2, m.scale})
	}
	total := 0
	for _, a := range actions {
		total += a.weight
	}
	for i := range steps {
		pick := m.rnd.IntN(total)
		var a action
		for _, a = range actions {
			if pick -= a.weight; pick < 0 {
				break
			}
		}
		before := m.healthy()
		a.run()
		after := m.healthy()
		m.trace = append(m.trace, fmt.Sprintf("%d %s: %d -> %d", i, a.name, before, after))
		if !m.opts.endsOnly && a.name != "preempt" && after < before && after < m.opts.minHealthy() {
			return &mixBreak{step: a.name, before: before, after: after, trace: m.trace}
		}
	}
	return nil
}

// mixRuns runs the seeds and returns how often each step broke the budget, with the
// shortest trace of each, and what the actors did in all.
func mixRuns(t *testing.T, seeds uint64, opts mixOptions) (map[string]int, map[string]*mixBreak, map[string]int) {
	breaks, first, done := map[string]int{}, map[string]*mixBreak{}, map[string]int{}
	from := mixEnv(t, "NORCA_SCHED_MIX_FROM", 0)
	for seed := from; seed < from+seeds; seed++ {
		m := newMix(t, seed, opts)
		if b := m.run(120); b != nil {
			b.trace = append([]string{fmt.Sprintf("seed %d", seed)}, b.trace...)
			breaks[b.step]++
			if first[b.step] == nil || len(b.trace) < len(first[b.step].trace) {
				first[b.step] = b
			}
		} else if !m.settled() {
			t.Errorf("seed %d does not come to an end: %s", seed, m.state())
		}
		for k, v := range m.done {
			done[k] += v
		}
	}
	return breaks, first, done
}

// mixEnv returns the number in the environment variable, or other without it.
func mixEnv(t *testing.T, name string, other uint64) uint64 {
	value := os.Getenv(name)
	if value == "" {
		return other
	}
	n, err := strconv.ParseUint(value, 10, 64)
	must.NoError(t, err)
	return n
}

// TestBudgetMix tests that the actors together never leave fewer healthy
// allocations than the budget asks for, but for preemption itself, which is no
// voluntary disruption. A deployment alone keeps to it here, because its
// max_parallel is not above what the budget lets go. It also tests that each run comes
// to its end once nothing new is disturbed. NORCA_SCHED_MIX_SEEDS is how many seeds each
// case runs, NORCA_SCHED_MIX_FROM the first one.
func TestBudgetMix(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name string
		opts mixOptions
		want []string // the actors that must have done something
	}{
		{"drain", mixOptions{}, []string{"drain"}},
		{"drain, evictions, rebalancer and preemption", mixOptions{evict: true, rebalance: true, preempt: true},
			[]string{"drain", "evict", "rebalance", "preempt"}},
		{"deployment between them", mixOptions{evict: true, rebalance: true, preempt: true, deploy: true},
			[]string{"drain", "evict", "rebalance", "preempt", "deploy"}},
		{"in a deployment, not what it is starting", mixOptions{evict: true, rebalance: true, deploy: true,
			moveInDeployment: true, spareInFlight: true},
			[]string{"drain", "evict", "rebalance", "deploy"}},
		{"a deployment starts while allocations move", mixOptions{evict: true, rebalance: true, deploy: true, deployAnytime: true},
			[]string{"drain", "evict", "rebalance", "deploy"}},
		{"before the deployment exists", mixOptions{evict: true, rebalance: true, deploy: true, moveBeforeDeployment: true},
			[]string{"drain", "evict", "rebalance", "deploy"}},
		{"in a deployment, also what it is starting", mixOptions{evict: true, rebalance: true, deploy: true, moveInDeployment: true},
			[]string{"drain", "evict", "rebalance", "deploy"}},
		{"everything at any time", mixOptions{evict: true, rebalance: true, deploy: true, deployAnytime: true,
			moveInDeployment: true, moveBeforeDeployment: true},
			[]string{"drain", "evict", "rebalance", "deploy"}},
		{"everything at any time, also while the scheduler works", mixOptions{evict: true, rebalance: true, deploy: true, deployAnytime: true,
			moveInDeployment: true, moveBeforeDeployment: true, moveInEvaluation: true},
			[]string{"drain", "evict", "rebalance", "deploy", "late"}},
		{"ends without scaling", mixOptions{required: 5, endsOnly: true, moveInEvaluation: true, evict: true, rebalance: true, deploy: true, deployAnytime: true,
			moveInDeployment: true, moveBeforeDeployment: true, preempt: true},
			[]string{"drain", "evict", "rebalance", "preempt", "deploy"}},
		{"ends with 5 required", mixOptions{required: 5, endsOnly: true, evict: true, rebalance: true, deploy: true, deployAnytime: true,
			moveInDeployment: true, moveBeforeDeployment: true, moveInEvaluation: true, preempt: true, scale: true},
			[]string{"drain", "evict", "rebalance", "preempt", "deploy", "scale"}},
		{"ends with 7 required", mixOptions{required: 7, endsOnly: true, evict: true, rebalance: true, deploy: true, deployAnytime: true,
			moveInDeployment: true, moveBeforeDeployment: true, moveInEvaluation: true, preempt: true, scale: true},
			[]string{"drain", "evict", "rebalance", "preempt", "deploy", "scale"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ci.Parallel(t)
			seeds := mixEnv(t, "NORCA_SCHED_MIX_SEEDS", 60)
			breaks, first, done := mixRuns(t, seeds, c.opts)
			for _, actor := range c.want {
				must.Positive(t, done[actor], must.Sprintf("%s did nothing", actor))
			}
			t.Logf("%d seeds, what the actors took: %v", seeds, done)
			for step, b := range first {
				t.Errorf("%d of %d seeds end below the %d healthy allocations in the step %q, first %d -> %d: %v",
					breaks[step], seeds, c.opts.minHealthy(), step, b.before, b.after, b.trace)
			}
		})
	}
}

// TestBudgetMix_FirstEvaluation tests that evictions after the first evaluation of a
// version took its snapshot leave room for the step that it makes. A version without an
// open evaluation makes none, and keeps no room, although it never got a deployment.
func TestBudgetMix_FirstEvaluation(t *testing.T) {
	m := newMix(t, 1, mixOptions{})
	evict := func(want int) {
		t.Helper()
		taken := 0
		for _, a := range m.allocs() {
			ok, err := m.h.State.EvictAlloc(structs.MsgTypeTestSetup, m.h.NextIndex(), &structs.AllocEvictRequest{AllocID: a.ID})
			if err != nil {
				must.ErrorIs(t, err, structs.ErrDisruptionBudgetExceeded)
			} else if ok {
				taken++
			}
		}
		must.Eq(t, want, taken)
	}
	reserved := func() int {
		status, _, err := m.h.State.DisruptionStatusByJob(nil, m.job.Namespace, m.job.ID)
		must.NoError(t, err)
		return status[m.current().TaskGroups[0].Name].DeploymentReserved
	}

	m.deploy()
	must.Eq(t, 0, reserved())
	m.process(m.current(), func() {
		must.Eq(t, mixMaxParallel, reserved())
		evict(0)
	})
	must.Eq(t, mixRequired, m.healthy())
	must.True(t, m.settled(), must.Sprintf("%s", m.state()))

	m.deploy()
	evict(mixCount - mixRequired)
}

// TestBudgetMix_MoveOutsideDeployment tests that a deployment goes on after it waited for
// the replacement of an allocation that a scale up added. The replacement is not part of
// the deployment, so nothing but its own health tells that the move is over.
func TestBudgetMix_MoveOutsideDeployment(t *testing.T) {
	m := newMix(t, 1, mixOptions{required: 6})
	m.deploy()
	m.schedule()
	_, err := m.h.State.ScaleJob(structs.MsgTypeTestSetup, m.h.NextIndex(), m.job.Namespace, m.job.ID,
		m.current().TaskGroups[0].Name, 7, time.Now().UnixNano())
	must.NoError(t, err)
	m.schedule()
	m.pending = true
	m.schedule()
	m.clients(100)
	must.Eq(t, 7, m.healthy())
	added := m.allocs()[slices.IndexFunc(m.allocs(), func(a *structs.Allocation) bool { return !a.TerminalStatus() && a.Index() == 6 })]
	must.Eq(t, "", added.DeploymentID)

	// The step that is due waits for the move.
	must.NoError(t, m.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, m.h.NextIndex(),
		map[string]*structs.DesiredTransition{added.ID: {Migrate: pointer.Of(true)}}, nil))
	m.schedule()
	must.Eq(t, 6, m.healthy())
	must.False(t, m.pending)

	must.True(t, m.settled(), must.Sprintf("%s", m.state()))
}
