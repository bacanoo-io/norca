// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"cmp"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math/rand"
	"slices"
	"testing"
	"testing/cryptotest"
	"testing/synctest"
	"time"

	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-version"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// Region is the region of the simulated servers.
const Region = "global"

// Applier is the plan applier of the servers. Its functions are not exported,
// so the test that runs the simulation hands them in: see
// plan_apply_simtest_test.go in the server package.
type Applier interface {
	// Evaluate says which part of the plan can be committed on the
	// snapshot.
	Evaluate(snap *state.StateSnapshot, plan *structs.Plan) (*structs.PlanResult, error)

	// Request returns the write that commits the result.
	Request(plan *structs.Plan, result *structs.PlanResult, now time.Time) *structs.ApplyPlanResultsRequest

	// Close ends what the applier started.
	Close()
}

// Handler runs an event.
type Handler func(*Sim, Event) error

// Check looks at the cluster after a step, and says which rules it breaks.
type Check func(*Sim, *check.Cluster) []check.Violation

// Report is the result of a run.
type Report struct {
	// Violations are the broken rules no finding explains. The run stops
	// after the step that broke the first one.
	Violations []check.Violation

	// Step is the index of the event after which the run stopped, or the
	// number of events when it broke a rule at the end.
	Step int

	// Known counts the violations by the ID of the finding.
	Known map[string]int

	// Evals and Plans say how much was done.
	Evals, Plans, Placed, Rejected int
}

// Has returns whether a violation of the kind was reported.
func (r Report) Has(kind string) bool {
	return slices.ContainsFunc(r.Violations, func(v check.Violation) bool { return v.Kind() == kind })
}

// Runner runs scenarios. It sets the random sources of the whole process, so a
// test that uses it must not be parallel.
type Runner struct {
	Config     Config
	NewApplier func() Applier

	// Trace gets a line for each event, and for each evaluation what it was
	// about and what it did. nil is off.
	Trace func(format string, args ...any)

	t *testing.T
}

// NewRunner returns a runner for the test.
func NewRunner(t *testing.T, cfg Config, applier func() Applier) *Runner {
	t.Helper()
	// Without it rand.Seed does nothing. The port search of the scheduler
	// takes its numbers from the global source.
	t.Setenv("GODEBUG", "randseednop=0")
	return &Runner{Config: cfg, NewApplier: applier, t: t}
}

// Run runs the scenario in a bubble of its own, in which the time is a value of
// the simulation: it passes only when an event says so, also for code that
// calls time.Now.
func (r *Runner) Run(s Scenario) Report {
	r.t.Helper()
	var report Report
	synctest.Test(r.t, func(*testing.T) {
		sim := newSim(r, s)
		defer sim.applier.Close()
		sim.run()
		report = sim.Report
	})
	return report
}

// Sim is a running simulation. Handlers and checks may use what is exported.
type Sim struct {
	State    *state.StateStore
	Scenario Scenario
	Config   Config
	Report   Report

	t       *testing.T
	trace   func(format string, args ...any)
	applier Applier
	index   uint64

	// room is the index of the last change after which a blocked evaluation
	// may find something it did not before.
	room uint64

	// progress is the index of the last plan that did more than to stop what
	// was stopped already.
	progress uint64

	// queue holds the IDs of the evaluations that are due, delayed those
	// that wait for their time. The blocked ones are in the state.
	queue, delayed []string

	// Turn is the evaluation that ran last.
	Turn *Turn

	// blamed maps a job that a known finding left unfinished to the ID of the
	// finding: what follows from it is not another defect.
	blamed map[check.JobKey]string

	// unwatched maps the nodes on which a job is missing without an
	// evaluation that waits for them to why it is missing.
	unwatched map[unwatched]string

	// movedCores holds the nodes on which an update in place gave an
	// allocation other cores than it had.
	movedCores map[string]bool

	// stuck is set when the evaluations did not come to an end.
	stuck bool

	// lost maps the allocations that were lost to when they were.
	lost map[string]check.Moment

	// stopped holds the allocations that were lost or had to migrate and had no
	// replacement when their job changed, and the names without an allocation.
	stopped map[string]bool

	// evals counts the evaluations made for each job, for their IDs.
	evals map[string]int
}

func newSim(r *Runner, s Scenario) *Sim {
	store, err := state.NewStateStore(&state.StateStoreConfig{
		Logger: log.NewNullLogger(), Region: Region, JobTrackedVersions: structs.JobDefaultTrackedVersions,
	})
	if err != nil {
		r.t.Fatalf("state store: %v", err)
	}
	sim := &Sim{
		State: store, Scenario: s, Config: r.Config, t: r.t, trace: r.Trace, applier: r.NewApplier(), index: 10,
		evals: map[string]int{}, blamed: map[check.JobKey]string{}, unwatched: map[unwatched]string{}, movedCores: map[string]bool{}, lost: map[string]check.Moment{}, stopped: map[string]bool{}, Report: Report{Known: map[string]int{}},
	}
	sim.must(store.SchedulerSetConfig(sim.Next(), &structs.SchedulerConfiguration{
		SchedulerAlgorithm: structs.SchedulerAlgorithm(cmp.Or(s.Cluster.Algorithm, "binpack")),
		PreemptionConfig: structs.PreemptionConfig{
			SystemSchedulerEnabled: true, SysBatchSchedulerEnabled: s.Cluster.Preemption,
			BatchSchedulerEnabled: s.Cluster.Preemption, ServiceSchedulerEnabled: s.Cluster.Preemption,
		},
	}))
	sim.must(store.UpsertNodePools(structs.NodePoolUpsertRequestType, sim.Next(), []*structs.NodePool{{Name: "extra"}}))
	ns := &structs.Namespace{Name: QuotaNamespace}
	if q := s.Cluster.Quota; q != nil {
		sim.must(store.UpsertQuotaSpecs(structs.QuotaSpecUpsertRequestType, sim.Next(), []*structs.QuotaSpec{q.Build()}))
		ns.Quota = quotaName
	}
	ns.SetHash()
	sim.must(store.UpsertNamespaces(sim.Next(), []*structs.Namespace{ns}))
	return sim
}

// must is for errors that only a mistake in the harness can cause.
func (s *Sim) must(err error) {
	if err != nil {
		s.Add(check.Violation{Rule: check.RuleError, Check: "harness", Detail: err.Error()})
	}
}

// Next returns the index for the next write.
func (s *Sim) Next() uint64 {
	s.index++
	return s.index
}

// Add reports a violation, unless an open finding explains it.
func (s *Sim) Add(violations ...check.Violation) {
	for _, v := range violations {
		if i := slices.IndexFunc(s.Config.Known, func(f Finding) bool { return f.explains(s, v) }); i >= 0 {
			id := s.Config.Known[i].ID
			s.Report.Known[id]++
			if v.Rule == check.RuleAccepted {
				s.blamed[check.JobKey{Namespace: v.Namespace, ID: v.Job}] = id
			}
			continue
		}
		s.Report.Violations = append(s.Report.Violations, v)
	}
}

// failed says that the run ends here.
func (s *Sim) failed() bool { return s.stuck || len(s.Report.Violations) > 0 }

// Cluster reads the state for the checker.
func (s *Sim) Cluster() *check.Cluster {
	c, err := Load(s.State)
	s.must(err)
	for _, a := range c.Allocs {
		if a.ClientStatus != structs.AllocClientStatusLost {
			delete(s.lost, a.ID)
		} else if _, known := s.lost[a.ID]; !known {
			s.lost[a.ID] = check.Moment{Time: time.Now(), Index: a.ModifyIndex}
		}
	}
	c.Lost = maps.Clone(s.lost)
	c.Stopped = maps.Clone(s.stopped)
	return c
}

func (s *Sim) run() {
	for i, e := range s.Scenario.Events {
		s.Report.Step = i
		time.Sleep(10 * time.Millisecond)
		s.reseed("event", i, e.Kind, e.Name)
		s.tracef("event %d: %s", i, e)
		handler := handlers[e.Kind]
		if h, ok := s.Config.Handlers[e.Kind]; ok {
			handler = h
		}
		if handler == nil {
			s.Add(check.Violation{Rule: check.RuleError, Check: "harness", Detail: fmt.Sprintf("no handler for %s", e.Kind)})
			return
		}
		s.do(handler, e)
		if !e.Hold {
			s.Process(e.Workers)
		}
		s.checkStep()
		if s.failed() {
			return
		}
	}
	s.Report.Step = len(s.Scenario.Events)
	s.settle()
}

// do runs the handler, and notes whether it changed what evaluations wait for.
func (s *Sim) do(handler Handler, e Event) {
	before := s.tables()
	if err := handler(s, e); err != nil {
		s.Add(check.Violation{Rule: check.RuleError, Check: string(e.Kind), Detail: err.Error()})
	}
	if s.tables() != before {
		s.room = s.index
	}
}

// jobChanges notes which allocations of the job were lost or had to migrate before it
// changes and have no replacement, and which indexes never had an allocation: no node
// had room, or a plan was refused. What it noted at an earlier change and has an
// allocation since is forgotten.
func (s *Sim) jobChanges(namespace, id string) error {
	allocs, err := s.State.AllocsByJob(nil, namespace, id, true)
	last := map[string]*structs.Allocation{}
	for _, a := range allocs {
		delete(s.stopped, a.ID)
		delete(s.stopped, namespace+"/"+a.Name)
		if other := last[a.Name]; other == nil || a.CreateIndex > other.CreateIndex {
			last[a.Name] = a
		}
	}
	for _, a := range last {
		if a.ServerTerminalStatus() && a.NextAllocation == "" &&
			(a.ClientStatus == structs.AllocClientStatusLost || a.DesiredDescription == "alloc is being migrated") {
			s.stopped[a.ID] = true
		}
	}
	job, jobErr := s.State.JobByID(nil, namespace, id)
	if job != nil {
		for _, tg := range job.TaskGroups {
			for index := range uint(tg.Count) {
				name := structs.AllocName(id, tg.Name, index)
				if !slices.ContainsFunc(allocs, func(a *structs.Allocation) bool { return a.Name == name }) {
					s.stopped[namespace+"/"+name] = true
				}
			}
		}
	}
	return errors.Join(err, jobErr)
}

// tables returns the indexes of what placements depend on besides the jobs.
func (s *Sim) tables() [4]uint64 {
	var out [4]uint64
	for i, table := range []string{"nodes", "allocs", state.TableQuotaSpecs, state.TableNamespaces} {
		index, err := s.State.Index(table)
		s.must(err)
		out[i] = index
	}
	return out
}

// reseed makes the random numbers of a part of the run depend on that part
// alone, not on how many were taken before it.
func (s *Sim) reseed(words ...any) {
	h := fnv.New64a()
	fmt.Fprint(h, s.Scenario.Seed)
	fmt.Fprintln(h, words...)
	cryptotest.SetGlobalRandom(s.t, h.Sum64())
	rand.Seed(int64(h.Sum64())) //nolint:staticcheck // the only way to fix the global source
}

func (s *Sim) tracef(format string, args ...any) {
	if s.trace != nil {
		s.trace(format, args...)
	}
}

// traceEval says what an evaluation did.
func (s *Sim) traceEval(eval *structs.Evaluation, w *worker, snap *state.StateSnapshot) {
	if s.trace == nil {
		return
	}
	w.first.describe(snap)
	s.trace("  %s of %s/%s after %s: %d plans, now %s", eval.Status, eval.Namespace, eval.JobID, eval.TriggeredBy, w.plans, s.eval(eval.ID).Status)
	for _, part := range outcomeParts {
		for _, line := range w.first.Parts[part] {
			s.trace("    %s: %s", part, line)
		}
	}
	for tg, m := range s.eval(eval.ID).FailedTGAllocs {
		s.trace("    why not %s: %d nodes, filtered %v, exhausted %v, quota %v", tg, m.NodesEvaluated, m.ConstraintFiltered, m.DimensionExhausted, m.QuotaExhausted)
	}
}

func (s *Sim) checkStep() {
	c := s.Cluster()
	s.Add(check.Overcommit(c)...)
	s.Add(check.Quota(c)...)
	s.Add(check.Replacements(c)...)
	for _, extra := range s.Config.Checks {
		s.Add(extra(s, c)...)
	}
}

// NewEval returns a pending evaluation of the job.
func (s *Sim) NewEval(job *structs.Job, trigger string) *structs.Evaluation {
	key := job.Namespace + "/" + job.ID
	s.evals[key]++
	now := time.Now().UTC().UnixNano()
	return &structs.Evaluation{
		ID: ID("eval", s.Scenario.Seed, key, s.evals[key]), Namespace: job.Namespace, JobID: job.ID, Type: job.Type, Priority: job.Priority,
		TriggeredBy: trigger, Status: structs.EvalStatusPending, JobModifyIndex: job.JobModifyIndex, CreateTime: now, ModifyTime: now,
	}
}

// Enqueue writes the evaluations, and queues those that can run.
func (s *Sim) Enqueue(evals ...*structs.Evaluation) {
	if len(evals) == 0 {
		return
	}
	s.must(s.State.UpsertEvals(structs.EvalUpdateRequestType, s.Next(), evals))
	s.track(evals...)
}

// track queues evaluations that are in the state already.
func (s *Sim) track(evals ...*structs.Evaluation) {
	for _, e := range evals {
		if e.Status != structs.EvalStatusPending {
			continue
		}
		if s.due(e).After(time.Now()) {
			s.delayed = append(s.delayed, e.ID)
		} else {
			s.queue = append(s.queue, e.ID)
		}
	}
}

func (s *Sim) due(e *structs.Evaluation) time.Time {
	if !e.WaitUntil.IsZero() {
		return e.WaitUntil
	}
	return time.Unix(0, e.CreateTime).Add(e.Wait)
}

func (s *Sim) eval(id string) *structs.Evaluation {
	e, err := s.State.EvalByID(nil, id)
	s.must(err)
	return e
}

// releaseDelayed queues the evaluations whose time has come.
func (s *Sim) releaseDelayed() {
	s.delayed = slices.DeleteFunc(s.delayed, func(id string) bool {
		e := s.eval(id)
		if e != nil && s.due(e).After(time.Now()) {
			return false
		}
		s.queue = append(s.queue, id)
		return true
	})
}

// maxRounds is far above what the run needs: an update of one allocation at a
// time takes a round for each. Reaching it means that the evaluations keep each
// other busy for ever.
func (s *Sim) maxRounds() int {
	c := s.Cluster()
	return 100 + 4*(len(c.Nodes)+len(c.Allocs))
}

// Process works off the queue. After it, no evaluation is due, and no blocked
// one has seen a state older than the last change of the nodes, allocations or
// quotas: the simulation unblocks as if nothing were ever missed. How the
// servers do it is checked by stage SR7.
func (s *Sim) Process(workers int) {
	for range s.maxRounds() {
		s.releaseDelayed()
		if len(s.queue) == 0 {
			s.unblock(false)
		}
		if len(s.queue) == 0 {
			return
		}
		s.batch(max(workers, 1))
		if s.failed() {
			return
		}
	}
	s.endless("the evaluations do not come to an end")
}

// endless names the job that was evaluated last, and ends the run even if the
// finding is known: it would only go round again.
func (s *Sim) endless(detail string) {
	v := check.Violation{Rule: check.RuleCount, Check: "endless", Detail: detail}
	if s.Turn != nil {
		v.Namespace, v.Job = s.Turn.Eval.Namespace, s.Turn.Eval.JobID
	}
	s.Add(v)
	s.stuck = true
}

// unblock queues the blocked evaluations that may find something new, or all.
func (s *Sim) unblock(all bool) {
	for _, e := range s.Cluster().Evals {
		if e.Status == structs.EvalStatusBlocked && (all || e.SnapshotIndex < s.room) {
			s.queue = append(s.queue, e.ID)
		}
	}
}

// batch runs the next evaluations, at most one for each job. All of them take
// their snapshot before the first one runs, as parallel workers may: their
// plans meet in the applier.
func (s *Sim) batch(workers int) {
	type item struct {
		eval *structs.Evaluation
		snap *state.StateSnapshot
	}
	var ready []*structs.Evaluation
	seen := map[string]bool{}
	for _, id := range s.queue {
		e := s.eval(id)
		if e == nil || seen[id] || e.Status != structs.EvalStatusPending && e.Status != structs.EvalStatusBlocked {
			continue
		}
		seen[id] = true
		ready = append(ready, e)
	}
	slices.SortStableFunc(ready, func(a, b *structs.Evaluation) int { return cmp.Compare(b.Priority, a.Priority) })

	var run []item
	jobs := map[structs.NamespacedID]bool{}
	s.queue = s.queue[:0]
	for _, e := range ready {
		job := structs.NewNamespacedID(e.JobID, e.Namespace)
		if len(run) == workers || jobs[job] {
			s.queue = append(s.queue, e.ID)
			continue
		}
		jobs[job] = true
		snap, err := s.State.Snapshot()
		s.must(err)
		run = append(run, item{e, snap})
	}
	for _, it := range run {
		s.process(it.eval, it.snap)
		if s.failed() {
			return
		}
	}
}

func (s *Sim) process(eval *structs.Evaluation, snap *state.StateSnapshot) {
	// An evaluation before it may have cancelled this one
	if now := s.eval(eval.ID); now == nil || now.Status != eval.Status {
		return
	}
	s.Report.Evals++
	// The time passes with each plan: the replays come first, so that they
	// run at the same time as the first plan of the real run
	var replays []*Outcome
	for range s.Config.Replays {
		replays = append(replays, Decide(snap, eval))
	}
	s.reseed("process", eval.ID, eval.ModifyIndex)
	index, err := snap.LatestIndex()
	s.must(err)
	w := &worker{sim: s, snap: snap, index: index}
	s.Turn = &Turn{Eval: eval, Snapshot: snap}
	delete(s.blamed, check.JobKey{Namespace: eval.Namespace, ID: eval.JobID})
	events := make(chan any, 64)
	sched, err := scheduler.NewScheduler(eval.Type, log.NewNullLogger(), events, snap, w)
	if err == nil {
		err = sched.Process(eval.Copy())
	}
	if s.stuck {
		return
	}
	if err != nil {
		s.Add(check.Violation{Rule: check.RuleError, Check: "process", Namespace: eval.Namespace, Job: eval.JobID, Detail: err.Error()})
		failed := eval.Copy()
		failed.Status = structs.EvalStatusFailed
		s.Enqueue(failed)
	}
	for len(events) > 0 {
		if e, ok := (<-events).(*scheduler.PortCollisionEvent); ok {
			s.Add(check.Violation{Rule: check.RuleOvercommit, Check: "collision-event", Namespace: eval.Namespace, Job: eval.JobID, Node: e.Node.Name, Detail: e.Reason})
		}
	}
	s.traceEval(eval, w, snap)
	s.noteUnwatched(eval)
	if err != nil {
		return
	}

	if s.Config.Replays > 0 {
		w.first.describe(snap)
		s.Add(finiteScores(&w.first)...)
		var found []check.Violation
		// The real run may have needed more than one plan; the first one was
		// made on the same snapshot.
		if w.plans <= 1 && !w.refreshed {
			found = compare(eval, &w.first, replays[0])
		}
		for _, again := range replays[1:] {
			if len(found) == 0 {
				found = compare(eval, replays[0], again)
			}
		}
		s.Add(found...)
	}

	done := s.eval(eval.ID)
	if done.Status == structs.EvalStatusComplete || done.Status == structs.EvalStatusBlocked {
		s.Add(check.Counts(s.Cluster(), eval.Namespace, eval.JobID)...)
	}
}

func compare(eval *structs.Evaluation, a, b *Outcome) []check.Violation {
	part, detail := a.Differ(b)
	if part == "" {
		return nil
	}
	return []check.Violation{{Rule: check.RuleDeterministic, Check: part, Namespace: eval.Namespace, Job: eval.JobID, Detail: detail}}
}

// settle lets the cluster come to rest and checks P9.
func (s *Sim) settle() {
	limit := s.maxRounds()
	for round := 0; ; round++ {
		if round == limit {
			s.endless("the cluster does not come to rest")
			return
		}
		before := s.index
		s.do(clients, Event{Kind: Clients, Share: 100})
		s.Process(1)
		s.finishDrains()
		if s.failed() {
			return
		}
		if len(s.delayed) > 0 {
			next := s.due(s.eval(s.delayed[0]))
			for _, id := range s.delayed[1:] {
				if d := s.due(s.eval(id)); d.Before(next) {
					next = d
				}
			}
			time.Sleep(time.Until(next))
			continue
		}
		if s.index != before {
			continue
		}

		// Nothing moves. Whatever is still blocked gets one more chance on
		// this very state; only when that changes nothing is it the end.
		progress := s.progress
		s.unblock(true)
		s.Process(1)
		if s.failed() {
			return
		}
		if s.progress == progress {
			break
		}
	}
	s.checkStep()
	c := s.Cluster()
	s.Add(check.Settled(c)...)
	if s.failed() {
		return
	}

	// Running a scheduler once more on its own result must ask for nothing.
	snap, err := s.State.Snapshot()
	s.must(err)
	for _, job := range c.Jobs {
		eval := s.NewEval(job, structs.EvalTriggerJobRegister)
		out := Decide(snap, eval)
		if out.Err != nil {
			s.Add(check.Violation{Rule: check.RuleError, Check: "process", Namespace: job.Namespace, Job: job.ID, Detail: out.Err.Error()})
			continue
		}
		if out.Plan == nil || out.Plan.IsNoOp() {
			continue
		}
		s.Turn = &Turn{Eval: eval, Snapshot: snap, First: out.Plan, Plan: out.Plan, Before: snap}
		again := stoppedAgain(snap, out.Plan)
		s.Add(again...)
		if job.Type == structs.JobTypeSysBatch {
			continue // it runs on nodes that joined since, see check.Settled
		}
		stops := 0
		for _, list := range out.Plan.NodeUpdate {
			stops += len(list)
		}
		if stops > len(again) || len(out.Plan.NodeAllocation) > 0 || out.Plan.Deployment != nil || len(out.Plan.DeploymentUpdates) > 0 {
			s.Add(check.Violation{Rule: check.RuleCount, Check: "restless", Namespace: job.Namespace, Job: job.ID,
				Detail: fmt.Sprintf("another evaluation on the settled cluster still wants %v", out.Parts)})
		}
	}
}

// Turn is one evaluation, for the exceptions of the known findings.
type Turn struct {
	Eval     *structs.Evaluation
	Snapshot *state.StateSnapshot

	// Partial says that the applier took only a part of the last plan.
	Partial bool

	// First is the first plan it submitted, made on Snapshot, nil if none.
	First *structs.Plan

	// Plan is the last plan it submitted, nil if none, and Before the state
	// the scheduler made it on.
	Plan   *structs.Plan
	Before *state.StateSnapshot
}

type unwatched struct {
	job         check.JobKey
	group, node string
}

// noteUnwatched remembers where the evaluation of a system job left a group out
// without a blocked evaluation for the node.
func (s *Sim) noteUnwatched(eval *structs.Evaluation) {
	key := check.JobKey{Namespace: eval.Namespace, ID: eval.JobID}
	for k := range s.unwatched {
		if k.job == key {
			delete(s.unwatched, k)
		}
	}
	// What it saw at the start and what is there now: another plan may have
	// come between
	now := s.Cluster()
	then, err := Load(&s.Turn.Snapshot.StateStore)
	s.must(err)
	then.Evals = now.Evals
	for _, c := range []*check.Cluster{then, now} {
		for _, m := range check.Missing(c, eval.Namespace, eval.JobID) {
			s.unwatched[unwatched{key, m.Group, m.Node}] = m.Why
		}
	}
}

// noteCores remembers the nodes on which a live allocation got other cores.
func (s *Sim) noteCores(before, after *check.Cluster) {
	had := map[string]string{}
	for _, a := range before.Allocs {
		had[a.ID] = holds(a)
	}
	for _, a := range after.Allocs {
		if was, ok := had[a.ID]; ok && was != holds(a) {
			if n := after.Nodes[a.NodeID]; n != nil {
				s.movedCores[n.Name] = true
			}
		}
	}
}

// worker is the planner of one evaluation: it does what a worker of the
// servers does with a plan, with the plan applier at the other end.
type worker struct {
	sim       *Sim
	snap      *state.StateSnapshot
	index     uint64
	plans     int
	refreshed bool
	first     Outcome
}

// maxPlans is far above what one evaluation needs: a scheduler that gets to it
// starts again after every plan, and would not come back.
const maxPlans = 100

var errStuck = errors.New("the evaluation does not come to an end")

func (w *worker) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, scheduler.State, error) {
	s := w.sim
	w.plans++
	s.Turn.Plan, s.Turn.Before = plan, w.snap
	s.Report.Plans++
	if w.plans > maxPlans {
		s.Add(check.Violation{Rule: check.RuleCount, Check: "looping", Namespace: plan.Job.Namespace, Job: plan.Job.ID,
			Detail: fmt.Sprintf("one evaluation submitted %d plans and does not come to an end", maxPlans)})
		s.stuck = true
		return nil, nil, errStuck
	}
	if w.plans == 1 {
		// NormalizeAllocations replaces the entries of the stops
		first := *plan
		first.NodeUpdate = copyLists(plan.NodeUpdate)
		first.NodePreemptions = copyLists(plan.NodePreemptions)
		w.first.Plan, s.Turn.First = &first, &first
	}
	before := s.Cluster()
	unchanged := w.unchanged()
	plan.SnapshotIndex = w.index
	plan.NormalizeAllocations()

	snap, err := s.State.Snapshot()
	if err != nil {
		return nil, nil, err
	}
	result, err := s.applier.Evaluate(snap, plan)
	if err != nil {
		return nil, nil, err
	}
	full, asked, got := result.FullCommit(plan)
	s.Turn.Partial = !full && !result.IsNoOp()
	s.Add(stoppedAgain(w.snap, plan)...)
	s.Report.Placed += got
	if result.RefreshIndex != 0 {
		s.Report.Rejected++
	}
	if unchanged && (!full || result.RefreshIndex != 0) {
		s.Add(check.Violation{Rule: check.RuleAccepted, Check: "plan", Namespace: plan.Job.Namespace, Job: plan.Job.ID,
			Detail: fmt.Sprintf("the applier took %d of %d placements of a plan made on the same state, rejected nodes: %v",
				got, asked, result.RejectedNodes)})
	}

	if !result.IsNoOp() {
		time.Sleep(time.Millisecond)
		req := s.applier.Request(plan, result, time.Now())
		index := s.Next()
		if err := s.State.UpsertPlanResults(structs.ApplyPlanResultsRequestType, index, req); err != nil {
			return nil, nil, err
		}
		s.track(req.PreemptionEvals...)
		result.AllocIndex = index
		if result.RefreshIndex != 0 {
			result.RefreshIndex = max(result.RefreshIndex, index)
		}
		after := s.Cluster()
		s.noteCores(before, after)
		if moved(before, after) {
			s.room, s.progress = index, index
		} else if len(result.NodeAllocation) > 0 {
			s.progress = index
		}
		s.Add(check.Overcommit(after)...)
		s.Add(check.Quota(after)...)
		s.Add(check.QuotaGrowth(before, after)...)
		s.Add(check.Placements(before, after)...)
		s.Add(check.Updates(before, after, plan.Job)...)
		if full {
			// Else the new one may be there and the stop of the old one refused
			s.Add(check.Places(before, after, plan.Job, time.Now())...)
		}
	}

	if result.RefreshIndex == 0 {
		return result, nil, nil
	}
	w.refreshed = true
	if w.snap, err = s.State.Snapshot(); err != nil {
		return nil, nil, err
	}
	return result, w.snap, nil
}

// moved says whether an allocation began or ended between the states.
func moved(before, after *check.Cluster) bool {
	live := map[string]bool{}
	for _, a := range before.Allocs {
		if check.Live(a) {
			live[a.ID] = true
		}
	}
	n := 0
	for _, a := range after.Allocs {
		if check.Live(a) {
			n++
			if !live[a.ID] {
				return true
			}
		}
	}
	return n != len(live)
}

// stoppedAgain checks that the plan stops nothing that was stopped already in
// the state the scheduler saw. Such a stop writes the allocation again in every
// evaluation of the job, and keeps the plan from being empty.
func stoppedAgain(seen *state.StateSnapshot, plan *structs.Plan) []check.Violation {
	var out []check.Violation
	for _, stops := range plan.NodeUpdate {
		for _, stop := range stops {
			a, err := seen.AllocByID(nil, stop.ID)
			if err != nil || a == nil || a.DesiredStatus != structs.AllocDesiredStatusStop && a.DesiredStatus != structs.AllocDesiredStatusEvict {
				continue
			}
			// Making it lost is a change, and so is another evaluation that
			// comes when its client has stopped it
			if stop.FollowupEvalID != "" && stop.FollowupEvalID != a.FollowupEvalID {
				continue
			}
			if stop.ClientStatus == "" || stop.ClientStatus == a.ClientStatus {
				out = append(out, check.Violation{Rule: check.RuleCount, Check: "stopped-again", Namespace: a.Namespace, Job: a.JobID,
					Group: a.TaskGroup, Alloc: a.Name, Detail: fmt.Sprintf("it is stopped already (%q) and is stopped again (%q)", a.DesiredDescription, stop.DesiredDescription)})
			}
		}
	}
	return out
}

func copyLists(in map[string][]*structs.Allocation) map[string][]*structs.Allocation {
	out := make(map[string][]*structs.Allocation, len(in))
	for k, v := range in {
		out[k] = slices.Clone(v)
	}
	return out
}

// unchanged returns whether the state still is what the plan was made on, as
// far as a plan depends on it.
func (w *worker) unchanged() bool {
	for _, table := range []string{"nodes", "allocs", "jobs", "deployment", state.TableQuotaSpecs, state.TableNamespaces} {
		was, err1 := w.snap.Index(table)
		is, err2 := w.sim.State.Index(table)
		if errors.Join(err1, err2) != nil || was != is {
			return false
		}
	}
	return true
}

func (w *worker) UpdateEval(e *structs.Evaluation) error {
	e = e.Copy()
	w.first.Final = e
	e.SnapshotIndex = w.index
	e.UpdateModifyTime()
	for _, tg := range sortedKeys(e.QueuedAllocations) {
		if n := e.QueuedAllocations[tg]; n < 0 {
			w.sim.Add(check.Violation{Rule: check.RuleNoWrap, Check: "queued", Namespace: e.Namespace, Job: e.JobID, Group: tg,
				Detail: fmt.Sprintf("%d queued allocations", n)})
		}
	}
	w.sim.Enqueue(e)
	return nil
}

func (w *worker) CreateEval(e *structs.Evaluation) error {
	s := w.sim
	w.first.Evals = append(w.first.Evals, e.Copy())
	e.SnapshotIndex = w.index
	now := time.Now().UTC().UnixNano()
	e.CreateTime, e.ModifyTime = now, now
	if e.Status == structs.EvalStatusBlocked {
		s.replaceBlocked(e)
	}
	s.Enqueue(e.Copy())
	return nil
}

// replaceBlocked cancels the blocked evaluation that the new one takes the
// place of: a job needs one, a system job one for each node.
func (s *Sim) replaceBlocked(e *structs.Evaluation) {
	var old []*structs.Evaluation
	for _, o := range s.Cluster().Evals {
		if o.Status == structs.EvalStatusBlocked && o.ID != e.ID && o.Namespace == e.Namespace && o.JobID == e.JobID && o.NodeID == e.NodeID {
			o = o.Copy()
			o.Status = structs.EvalStatusCancelled
			old = append(old, o)
		}
	}
	s.Enqueue(old...)
}

func (w *worker) ReblockEval(e *structs.Evaluation) error {
	e = e.Copy()
	w.first.Evals = append(w.first.Evals, e.Copy())
	// As the servers do: the snapshot is the one the evaluation began with
	e.SnapshotIndex = w.index
	if w.refreshed {
		// Otherwise it would be tried again for its own placements
		e.SnapshotIndex, _ = w.snap.LatestIndex()
	}
	e.UpdateModifyTime()
	w.sim.Enqueue(e)
	return nil
}

func (w *worker) ServersMeetMinimumVersion(*version.Version, bool) bool { return true }
