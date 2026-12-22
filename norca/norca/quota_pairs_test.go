// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-version"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// quotaOpenFinding skips a test that shows an open finding of the scheduler
// review. NORCA_REVIEW_RED=1 runs it, to see it fail.
func quotaOpenFinding(t *testing.T, id, what string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skipf("open finding %s: %s", id, what)
	}
}

// quotaSim runs the real schedulers and the real evaluation of the plan
// applier on one state, without Raft.
type quotaSim struct {
	t      *testing.T
	r      *rand.Rand
	seed   int64
	state  *state.StateStore
	pool   *EvaluatePool
	index  uint64
	writes int // counts every change of the state

	planned  int                 // the value of writes when the scheduler took its snapshot
	blocked  *structs.Evaluation // the evaluation the last run blocked
	preempts bool                // the last run preempted something
	checked  int                 // refusals checked for being needed
	accepted int
	refused  int
	placed   int
	failed   int
}

func (s *quotaSim) next() uint64 { s.index++; s.writes++; return s.index }

func (s *quotaSim) snapshot() *state.StateSnapshot {
	snap, err := s.state.Snapshot()
	must.NoError(s.t, err)
	return snap
}

func (s *quotaSim) UpdateEval(*structs.Evaluation) error { return nil }
func (s *quotaSim) CreateEval(e *structs.Evaluation) error {
	if e.QuotaLimitReached != "" {
		s.failed++
		s.blocked = e
	}
	return nil
}
func (s *quotaSim) ReblockEval(*structs.Evaluation) error                     { return nil }
func (s *quotaSim) ServersMeetMinimumVersion(_ *version.Version, _ bool) bool { return true }

func (s *quotaSim) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, scheduler.State, error) {
	at := must.Sprintf("seed %d index %d", s.seed, s.index)
	snap := s.snapshot()
	dims, err := planQuotaViolations(snap, plan)
	must.NoError(s.t, err, at)
	if s.writes == s.planned {
		// Nothing changed since the scheduler looked: what it accepted,
		// the applier accepts.
		must.SliceEmpty(s.t, dims, at)
	}
	s.preempts = s.preempts || len(plan.NodePreemptions) > 0
	if len(plan.NodeAllocation) == 0 {
		must.SliceEmpty(s.t, dims, must.Sprint("a plan that only stops"), at)
	}
	result, err := evaluatePlan(s.pool, snap, plan, hclog.NewNullLogger())
	must.NoError(s.t, err, at)
	if len(dims) > 0 {
		s.refused++
		must.True(s.t, result.IsNoOp(), at)
	}
	if !result.IsNoOp() {
		s.accepted++
		s.checkEstimate(plan, result)
		before := s.usage()
		req := &structs.ApplyPlanResultsRequest{
			AllocUpdateRequest: structs.AllocUpdateRequest{Job: plan.Job},
			Deployment:         result.Deployment, DeploymentUpdates: result.DeploymentUpdates,
		}
		for _, list := range result.NodeUpdate {
			for _, a := range list {
				req.AllocsStopped = append(req.AllocsStopped, normalizeStoppedAlloc(a, 1))
			}
		}
		for _, list := range result.NodePreemptions {
			for _, a := range list {
				req.AllocsPreempted = append(req.AllocsPreempted, normalizePreemptedAlloc(a, 1))
			}
		}
		for _, list := range result.NodeAllocation {
			req.AllocsUpdated = append(req.AllocsUpdated, list...)
		}
		copyPlanResultsJobs(req)
		result.AllocIndex = s.next()
		must.NoError(s.t, s.state.UpsertPlanResults(structs.ApplyPlanResultsRequestType, s.index, req), at)
		s.checkLimits(before)
	}
	if result.RefreshIndex != 0 {
		s.planned = s.writes
		return result, s.snapshot(), nil
	}
	return result, nil, nil
}

// checkEstimate: what the scheduler asked the quota for is what the allocation
// it placed uses.
func (s *quotaSim) checkEstimate(plan *structs.Plan, result *structs.PlanResult) {
	_, config, err := s.state.SchedulerConfig()
	must.NoError(s.t, err)
	for nodeID, allocs := range result.NodeAllocation {
		node, err := s.state.NodeByID(nil, nodeID)
		must.NoError(s.t, err)
		for _, a := range allocs {
			if a.CreateIndex != 0 || a.Job != nil {
				continue // an update, or another version of the job
			}
			s.placed++
			perCore := node.NodeResources.Cpu.CpuShares / int64(node.NodeResources.Cpu.TotalCpuCores)
			want := structs.TaskGroupQuotaResources(plan.Job.LookupTaskGroup(a.TaskGroup), perCore)
			if !config.MemoryOversubscriptionEnabled {
				want.MemoryMaxMB = want.MemoryMB
			}
			must.Eq(s.t, want, structs.AllocQuotaResources(a), must.Sprintf("seed %d", s.seed))
		}
	}
}

// checkRefusal: a group of a new job that the quota refused does not fit: one
// more of its allocations is over the limit. Groups with cores are left out,
// their size depends on the node.
func (s *quotaSim) checkRefusal(job *structs.Job) {
	_, config, err := s.state.SchedulerConfig()
	must.NoError(s.t, err)
	ns, err := s.state.NamespaceByName(nil, job.Namespace)
	must.NoError(s.t, err)
	spec, err := s.state.QuotaSpecByName(nil, ns.Quota)
	must.NoError(s.t, err)
	limit := spec.Limits[0]
	for name, metric := range s.blocked.FailedTGAllocs {
		tg := job.LookupTaskGroup(name)
		if len(metric.QuotaExhausted) == 0 || structs.TaskGroupUsesCores(tg) {
			continue
		}
		s.checked++
		one := structs.TaskGroupQuotaResources(tg, 0)
		if !config.MemoryOversubscriptionEnabled {
			one.MemoryMaxMB = one.MemoryMB
		}
		total := s.usage()[ns.Quota].Add(one)
		over := func(limit int, value int64) bool { return limit < 0 || limit > 0 && value > int64(limit) }
		must.True(s.t, over(limit.RegionLimit.CPU, total.CPU) || over(limit.RegionLimit.MemoryMB, total.MemoryMB) ||
			over(limit.RegionLimit.MemoryMaxMB, total.MemoryMaxMB) || over(*limit.Allocations, total.Allocations),
			must.Sprintf("seed %d: refused %v, but %+v is within the limit", s.seed, metric.QuotaExhausted, total))
	}
}

func (s *quotaSim) usage() map[string]structs.QuotaResources {
	out := map[string]structs.QuotaResources{}
	iter, err := s.state.QuotaUsages(nil, state.SortDefault)
	must.NoError(s.t, err)
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		u := raw.(*structs.QuotaUsage)
		out[u.Name] = u.RegionUsage("global").UsageResources()
	}
	return out
}

// recount sums the allocations by the documented formula: prestart sidecars +
// max(prestart, main + poststart, poststop). The CPU of reserved cores counts in
// each phase, as they are held for the life of the allocation.
func (s *quotaSim) recount() map[string]structs.QuotaResources {
	out := map[string]structs.QuotaResources{"q0": {}, "q1": {}}
	iter, err := s.state.Allocs(nil, state.SortDefault)
	must.NoError(s.t, err)
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		a := raw.(*structs.Allocation)
		ns, err := s.state.NamespaceByName(nil, a.Namespace)
		must.NoError(s.t, err)
		if ns.Quota == "" || a.DesiredStatus != "run" || a.ClientStatus == "complete" || a.ClientStatus == "failed" || a.ClientStatus == "lost" {
			continue
		}
		var phases [4][3]int64 // sidecars, prestart, main, poststop
		for name, res := range a.AllocatedResources.Tasks {
			phase := 2
			if lc := a.AllocatedResources.TaskLifecycles[name]; lc != nil {
				switch {
				case lc.Hook == "prestart" && lc.Sidecar:
					phase = 0
				case lc.Hook == "prestart":
					phase = 1
				case lc.Hook == "poststop":
					phase = 3
				}
			}
			memMax := res.Memory.MemoryMaxMB
			if memMax == 0 {
				memMax = res.Memory.MemoryMB
			}
			for i, v := range [3]int64{res.Cpu.CpuShares, res.Memory.MemoryMB, memMax} {
				if i == 0 && len(res.Cpu.ReservedCores) > 0 {
					phases[0][i] += v
				} else {
					phases[phase][i] += v
				}
			}
		}
		var sum [3]int64
		for i := range sum {
			sum[i] = phases[0][i] + max(phases[1][i], phases[2][i], phases[3][i])
		}
		out[ns.Quota] = out[ns.Quota].Add(structs.QuotaResources{CPU: sum[0], MemoryMB: sum[1], MemoryMaxMB: sum[2], Allocations: 1})
	}
	return out
}

// checkLimits: a dimension that grew is within its limit.
func (s *quotaSim) checkLimits(before map[string]structs.QuotaResources) {
	for name, after := range s.usage() {
		spec, err := s.state.QuotaSpecByName(nil, name)
		must.NoError(s.t, err)
		l := spec.Limits[0]
		for _, d := range []struct {
			limit         int
			before, after int64
		}{
			{l.RegionLimit.CPU, before[name].CPU, after.CPU},
			{l.RegionLimit.MemoryMB, before[name].MemoryMB, after.MemoryMB},
			{l.RegionLimit.MemoryMaxMB, before[name].MemoryMaxMB, after.MemoryMaxMB},
			{*l.Allocations, before[name].Allocations, after.Allocations},
		} {
			if d.after > d.before && d.limit != 0 {
				must.LessEq(s.t, int64(max(d.limit, 0)), d.after, must.Sprintf("seed %d quota %s", s.seed, name))
			}
		}
	}
}

func (s *quotaSim) spec(name string) {
	pick := func(limit int) int {
		switch s.r.Intn(8) {
		case 0:
			return -1
		case 1, 2, 3:
			return 0
		}
		return s.r.Intn(limit)
	}
	q := &structs.QuotaSpec{Name: name, Limits: []*structs.QuotaLimit{{Region: "global",
		RegionLimit: &structs.Resources{CPU: pick(8000), MemoryMB: pick(6000), MemoryMaxMB: pick(8000)}, Allocations: pointer.Of(pick(12))}}}
	q.Canonicalize()
	q.SetHash()
	must.NoError(s.t, s.state.UpsertQuotaSpecs(structs.MsgTypeTestSetup, s.next(), []*structs.QuotaSpec{q}))
}

func (s *quotaSim) namespace(name string) {
	ns := &structs.Namespace{Name: name}
	if n := s.r.Intn(5); n < 4 {
		ns.Quota = fmt.Sprint("q", n%2)
	}
	ns.SetHash()
	must.NoError(s.t, s.state.UpsertNamespaces(s.next(), []*structs.Namespace{ns}))
}

func (s *quotaSim) job(ns, kind string) *structs.Job {
	var job *structs.Job
	switch kind {
	case structs.JobTypeSystem:
		job = mock.SystemJob()
	case structs.JobTypeBatch:
		job = mock.BatchJob()
	default:
		job = mock.Job()
	}
	job.Namespace, job.Priority = ns, 10+s.r.Intn(80)
	job.Constraints, job.Affinities, job.Spreads = nil, nil, nil
	first := job.TaskGroups[0]
	job.TaskGroups = nil
	for g := range 1 + s.r.Intn(2) {
		tg := first.Copy()
		tg.Name, tg.Networks, tg.Constraints = fmt.Sprint("g", g), nil, nil
		tg.Update = nil
		tg.Count = 1 + s.r.Intn(4)
		task := tg.Tasks[0]
		task.Constraints, task.Services, tg.Tasks = nil, nil, nil
		for i := range 1 + s.r.Intn(3) {
			one := task.Copy()
			one.Name = fmt.Sprint("t", i)
			one.Resources = &structs.Resources{CPU: 1 + s.r.Intn(800), MemoryMB: 10 + s.r.Intn(600)}
			if s.r.Intn(4) == 0 {
				one.Resources.CPU, one.Resources.Cores = 0, 1
			}
			if s.r.Intn(3) == 0 {
				one.Resources.MemoryMaxMB = one.Resources.MemoryMB + s.r.Intn(500)
			}
			if i > 0 {
				one.Lifecycle = &structs.TaskLifecycleConfig{Hook: []string{"prestart", "poststart", "poststop"}[s.r.Intn(3)], Sidecar: s.r.Intn(2) == 0}
				if one.Lifecycle.Hook == "poststop" {
					one.Lifecycle.Sidecar = false
				}
			}
			tg.Tasks = append(tg.Tasks, one)
		}
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	job.Update = structs.UpdateStrategy{}
	job.Canonicalize()
	return job
}

func (s *quotaSim) run(job *structs.Job, snap *state.StateSnapshot, planned int) {
	eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type,
		TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
	events := make(chan any, 1000)
	sched, err := scheduler.NewScheduler(job.Type, hclog.NewNullLogger(), events, snap, s)
	must.NoError(s.t, err)
	allocs, err := s.state.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(s.t, err)
	fresh := len(allocs) == 0 && planned == s.writes
	s.planned, s.blocked, s.preempts = planned, nil, false
	must.NoError(s.t, sched.Process(eval), must.Sprintf("seed %d", s.seed))
	if fresh && s.blocked != nil && !s.preempts {
		s.checkRefusal(job)
	}
	must.Eq(s.t, s.recount(), s.usage(), must.Sprintf("seed %d index %d", s.seed, s.index))
}

// TestQuota_SchedulerAndApplier runs random clusters and checks these pairs
// against each other: the check of the scheduler and that of the plan applier,
// the estimate of the scheduler and the allocation, the stored usage and a
// recount, the usage and the limits, and a refusal and the room that is left.
func TestQuota_SchedulerAndApplier(t *testing.T) {
	ci.Parallel(t)
	pool := NewEvaluatePool(2, 16)
	defer pool.Shutdown()
	var accepted, refused, placed, failed, checked int
	for seed := int64(20261222); seed < 20261222+80; seed++ {
		fsm := testFSM(t)
		s := &quotaSim{t: t, r: rand.New(rand.NewSource(seed)), seed: seed, state: fsm.State(), pool: pool, index: 100}
		s.trial()
		accepted, refused, placed, failed = accepted+s.accepted, refused+s.refused, placed+s.placed, failed+s.failed
		checked += s.checked

		// The usage is the same after a snapshot and its restore.
		restored := testSnapshotRestore(t, fsm)
		want := s.usage()
		s.state = restored.State()
		must.Eq(t, want, s.usage(), must.Sprintf("seed %d after the restore", seed))
		must.Eq(t, want, s.recount(), must.Sprintf("seed %d after the restore", seed))
	}
	t.Logf("plans applied %d, refused for the quota %d, allocations placed %d, evaluations blocked by a quota %d, refusals checked %d", accepted, refused, placed, failed, checked)
	must.Greater(t, 200, accepted)
	must.Greater(t, 5, refused)
	must.Greater(t, 500, placed)
	must.Greater(t, 50, failed)
	must.Greater(t, 100, checked)
}

func (s *quotaSim) trial() {
	config := &structs.SchedulerConfiguration{MemoryOversubscriptionEnabled: s.r.Intn(2) == 0,
		PreemptionConfig: structs.PreemptionConfig{SystemSchedulerEnabled: true, ServiceSchedulerEnabled: true, BatchSchedulerEnabled: true}}
	must.NoError(s.t, s.state.SchedulerSetConfig(s.next(), config))
	s.spec("q0")
	s.spec("q1")
	names := []string{"a", "b", "c"}
	for _, ns := range names {
		s.namespace(ns)
	}
	for range 2 + s.r.Intn(4) {
		node := mock.Node()
		cores := 2 + s.r.Intn(3)
		node.NodeResources.Cpu = structs.NodeCpuResources{CpuShares: int64(cores * (500 + s.r.Intn(1500))), TotalCpuCores: uint16(cores)}
		for c := range cores {
			node.NodeResources.Cpu.ReservableCpuCores = append(node.NodeResources.Cpu.ReservableCpuCores, uint16(c))
		}
		must.NoError(s.t, node.ComputeClass())
		must.NoError(s.t, s.state.UpsertNode(structs.MsgTypeTestSetup, s.next(), node))
	}
	var jobs []*structs.Job
	write := func(job *structs.Job) *structs.Job {
		must.NoError(s.t, s.state.UpsertJob(structs.MsgTypeTestSetup, s.next(), nil, job))
		out, err := s.state.JobByID(nil, job.Namespace, job.ID)
		must.NoError(s.t, err)
		return out
	}
	for range 25 {
		switch n := s.r.Intn(12); {
		case n < 5 || len(jobs) < 2:
			job := write(s.job(names[s.r.Intn(3)], []string{"service", "service", "batch", "system"}[s.r.Intn(4)]))
			jobs = append(jobs, job)
			s.run(job, s.snapshot(), s.writes)
		case n < 7: // two evaluations on one snapshot
			a, b := write(s.job("a", "service")), write(s.job("a", "batch"))
			jobs = append(jobs, a, b)
			snap, planned := s.snapshot(), s.writes
			s.run(a, snap, planned)
			s.run(b, snap, planned)
		case n < 9: // a new version: other counts, resources or only the priority
			i := s.r.Intn(len(jobs))
			job := jobs[i].Copy()
			switch s.r.Intn(4) {
			case 0:
				job.TaskGroups[0].Count = s.r.Intn(6)
			case 1:
				job.TaskGroups[0].Tasks[0].Resources.MemoryMB += 10
				job.TaskGroups[0].Tasks[0].Resources.MemoryMaxMB = 0
			case 2:
				job.Priority++
			case 3:
				job.Stop = true
			}
			jobs[i] = write(job)
			s.run(jobs[i], s.snapshot(), s.writes)
		case n == 9: // the clients report
			iter, err := s.state.Allocs(nil, state.SortDefault)
			must.NoError(s.t, err)
			var updates []*structs.Allocation
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				if s.r.Intn(3) == 0 {
					u := raw.(*structs.Allocation).Copy()
					u.ClientStatus = []string{"running", "complete", "failed"}[s.r.Intn(3)]
					updates = append(updates, u)
				}
			}
			must.NoError(s.t, s.state.UpdateAllocsFromClient(structs.MsgTypeTestSetup, s.next(), updates))
		case n == 10:
			s.spec(fmt.Sprint("q", s.r.Intn(2)))
		default:
			s.namespace(names[s.r.Intn(3)])
		}
		job := jobs[s.r.Intn(len(jobs))]
		s.run(job, s.snapshot(), s.writes)
	}
}

// TestQuotaTaskDefaults_Table: a value that is missing, or is the built-in
// default (cpu 100, memory 300), gets the default of the quota.
func TestQuotaTaskDefaults_Table(t *testing.T) {
	ci.Parallel(t)
	type res = structs.Resources
	for _, tc := range []struct {
		name         string
		task         *res
		defaults     *res
		expect       res
		expectTaskOK bool
	}{
		{"nothing set", &res{}, &res{CPU: 250, MemoryMB: 512, MemoryMaxMB: 1024}, res{CPU: 250, MemoryMB: 512, MemoryMaxMB: 1024}, true},
		{"no resources", nil, &res{CPU: 250, MemoryMB: 512}, res{CPU: 250, MemoryMB: 512}, true},
		{"built-in values", &res{CPU: 100, MemoryMB: 300}, &res{CPU: 250, MemoryMB: 512}, res{CPU: 250, MemoryMB: 512}, true},
		{"one off the built-in", &res{CPU: 101, MemoryMB: 299}, &res{CPU: 250, MemoryMB: 512}, res{CPU: 101, MemoryMB: 299}, true},
		{"cores keep cpu empty", &res{Cores: 1, MemoryMB: 10}, &res{CPU: 250}, res{Cores: 1, MemoryMB: 10}, true},
		{"memory_max below the memory", &res{CPU: 1, MemoryMB: 600}, &res{MemoryMaxMB: 599}, res{CPU: 1, MemoryMB: 600}, true},
		{"memory_max as the memory", &res{CPU: 1, MemoryMB: 600}, &res{MemoryMaxMB: 600}, res{CPU: 1, MemoryMB: 600, MemoryMaxMB: 600}, true},
		{"zero defaults", &res{CPU: 100, MemoryMB: 300}, &res{}, res{CPU: 100, MemoryMB: 300}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &structs.Task{Resources: tc.task}
			applyQuotaTaskDefaults(task, tc.defaults)
			r := task.Resources
			must.Eq(t, tc.expect, res{CPU: r.CPU, Cores: r.Cores, MemoryMB: r.MemoryMB, MemoryMaxMB: r.MemoryMaxMB})
			must.Eq(t, tc.expectTaskOK, r.Validate() == nil)
		})
	}
}

// TestQuotaTaskMax_Table: at the maximum is allowed, one more is not, 0 is no
// maximum.
func TestQuotaTaskMax_Table(t *testing.T) {
	ci.Parallel(t)
	set := map[string]func(int) *structs.Resources{
		"cpu":        func(v int) *structs.Resources { return &structs.Resources{CPU: v} },
		"cores":      func(v int) *structs.Resources { return &structs.Resources{Cores: v} },
		"memory":     func(v int) *structs.Resources { return &structs.Resources{MemoryMB: v} },
		"memory_max": func(v int) *structs.Resources { return &structs.Resources{MemoryMaxMB: v} },
	}
	for dim, res := range set {
		for _, tc := range []struct {
			value, limit int
			ok           bool
		}{{0, 0, true}, {1 << 30, 0, true}, {0, 1, true}, {1, 1, true}, {2, 1, false}, {500, 1000, true}, {1000, 1000, true}, {1001, 1000, false}} {
			err := validateQuotaTaskMax(&structs.Task{Resources: res(tc.value)}, res(tc.limit))
			must.Eq(t, tc.ok, err == nil, must.Sprint(dim, tc))
		}
	}
	must.NoError(t, validateQuotaTaskMax(&structs.Task{}, &structs.Resources{CPU: 1}))
}

// The task asks for memory_max 400 and leaves the memory to the default. With
// the built-in 300 the job is valid; the default 512 of the quota would make it
// invalid, so it is not filled in.
func TestQuotaTaskDefaults_MemoryAboveMemoryMax(t *testing.T) {
	task := &structs.Task{Resources: &structs.Resources{CPU: 100, MemoryMB: 300, MemoryMaxMB: 400}}
	must.NoError(t, task.Resources.Validate())
	applyQuotaTaskDefaults(task, &structs.Resources{MemoryMB: 512})
	must.NoError(t, task.Resources.Validate())
	must.Eq(t, 300, task.Resources.MemoryMB)
	applyQuotaTaskDefaults(task, &structs.Resources{MemoryMB: 400})
	must.Eq(t, 400, task.Resources.MemoryMB)
}

// A task without memory_max counts with its memory in that dimension: 2000 MB are
// over a maximum of 1000. The message names the value that the job has.
func TestQuotaTaskMax_MemoryMaxNotSet(t *testing.T) {
	const memory = "memory 2000 > 1000 (task_max.memory_max)"
	for _, tc := range []struct {
		name          string
		task, maximum structs.Resources
		want, not     string
	}{
		{"not set", structs.Resources{MemoryMB: 2000}, structs.Resources{MemoryMaxMB: 1000}, memory, "memory_max 2000"},
		{"not set, at the maximum", structs.Resources{MemoryMB: 1000}, structs.Resources{MemoryMaxMB: 1000}, "", ""},
		{"not set, no maximum", structs.Resources{MemoryMB: 2000}, structs.Resources{CPU: 1000}, "", ""},
		{"set", structs.Resources{MemoryMB: 500, MemoryMaxMB: 2000}, structs.Resources{MemoryMaxMB: 1000}, "memory_max 2000 > 1000", "task_max"},
		{"both maxima", structs.Resources{MemoryMB: 2000}, structs.Resources{MemoryMB: 1500, MemoryMaxMB: 1000}, "memory 2000 > 1500", ""},
	} {
		err := validateQuotaTaskMax(&structs.Task{Resources: &tc.task}, &tc.maximum)
		if tc.want == "" {
			must.NoError(t, err, must.Sprint(tc.name))
			continue
		}
		must.ErrorContains(t, err, tc.want, must.Sprint(tc.name))
		if tc.not != "" {
			must.StrNotContains(t, err.Error(), tc.not, must.Sprint(tc.name))
		}
	}
}

// quotaBlockedFSM returns an FSM with two nodes of different classes, a quota,
// and an allocation in it on each node.
func quotaBlockedFSM(t *testing.T) (*nomadFSM, [2]*structs.Node, [2]*structs.Allocation) {
	t.Helper()
	fsm := testFSM(t)
	fsm.blockedEvals.SetEnabled(true)
	st := fsm.State()
	q := &structs.QuotaSpec{Name: "q", Limits: []*structs.QuotaLimit{{Region: "global", Allocations: pointer.Of(2)}}}
	must.NoError(t, st.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 10, []*structs.QuotaSpec{q}))
	must.NoError(t, st.UpsertNamespaces(11, []*structs.Namespace{{Name: "team", Quota: "q"}}))
	var nodes [2]*structs.Node
	var allocs [2]*structs.Allocation
	for i := range nodes {
		nodes[i] = mock.Node()
		nodes[i].NodeClass = fmt.Sprint("class", i)
		must.NoError(t, nodes[i].ComputeClass())
		must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, uint64(12+i), nodes[i]))
		job := mock.BatchJob()
		job.Namespace = "team"
		must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, uint64(14+i), nil, job))
		a := mock.BatchAlloc()
		a.Namespace, a.Job, a.JobID, a.NodeID, a.ClientStatus = "team", job, job.ID, nodes[i].ID, "running"
		must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, uint64(16+i), []*structs.Allocation{a}))
		allocs[i] = a
	}
	return fsm, nodes, allocs
}

// quotaWaits blocks an evaluation that waits for the quota and returns
// whether it still waits a moment later than the write.
func quotaWaits(t *testing.T, fsm *nomadFSM, classes map[string]bool, write func()) bool {
	t.Helper()
	waiting := mock.BlockedEval()
	waiting.Namespace, waiting.QuotaLimitReached, waiting.ClassEligibility = "team", "q", classes
	waiting.EscapedComputedClass = false
	fsm.blockedEvals.Block(waiting)
	must.Eq(t, 1, fsm.blockedEvals.Stats().TotalBlocked)
	write()
	for range 50 {
		if fsm.blockedEvals.Stats().TotalBlocked == 0 {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func quotaFinish(t *testing.T, fsm *nomadFSM, index uint64, allocs ...*structs.Allocation) any {
	t.Helper()
	req := structs.AllocUpdateRequest{}
	for _, a := range allocs {
		done := a.Copy()
		done.ClientStatus = structs.AllocClientStatusComplete
		req.Alloc = append(req.Alloc, done)
	}
	buf, err := structs.Encode(structs.AllocClientUpdateRequestType, req)
	must.NoError(t, err)
	log := makeLog(buf)
	log.Index = index
	return fsm.Apply(log)
}

// TestQuotaFreed_WakesTheWaiting: an allocation of the quota ends on a node
// the waiting job can use: the job is tried again.
func TestQuotaFreed_WakesTheWaiting(t *testing.T) {
	ci.Parallel(t)
	fsm, nodes, allocs := quotaBlockedFSM(t)
	classes := map[string]bool{nodes[0].ComputedClass: false, nodes[1].ComputedClass: true}
	must.False(t, quotaWaits(t, fsm, classes, func() { must.Nil(t, quotaFinish(t, fsm, 30, allocs[1])) }))
}

// The same, but the allocation ends on a node of a class the waiting job
// cannot use. The quota has room now, and it does not matter where.
func TestQuotaFreed_OnAnIneligibleClass(t *testing.T) {
	fsm, nodes, allocs := quotaBlockedFSM(t)
	classes := map[string]bool{nodes[0].ComputedClass: false, nodes[1].ComputedClass: true}
	stillWaits := quotaWaits(t, fsm, classes, func() { must.Nil(t, quotaFinish(t, fsm, 30, allocs[0])) })
	usage, err := fsm.State().QuotaUsageByName(nil, "q")
	must.NoError(t, err)
	must.False(t, stillWaits, must.Sprintf("%d of 2 allocations in use, and the evaluation still waits for the quota",
		usage.RegionUsage("global").UsageResources().Allocations))
}

// One group of the job waits for the quota, another one for room on a
// node of class v1:1. An allocation of another quota ends there. The control is
// the same evaluation without the group that waits for the quota. An evaluation
// that waits for its quota only is not tried again.
func TestQuotaAndNode_WaitTogether(t *testing.T) {
	for _, quota := range []string{"", "q"} {
		waiting := func() *structs.Evaluation {
			e := mock.BlockedEval()
			e.QuotaLimitReached, e.SnapshotIndex = quota, 900
			e.EscapedComputedClass = false
			e.ClassEligibility = map[string]bool{"v1:1": true}
			return e
		}
		t.Run(fmt.Sprintf("while it waits, quota %q", quota), func(t *testing.T) {
			blocked, _ := testBlockedEvals(t)
			blocked.Block(waiting())
			blocked.UnblockClassAndQuota("v1:1", "another quota", 1000)
			time.Sleep(200 * time.Millisecond)
			must.Eq(t, 0, blocked.Stats().TotalBlocked)
		})
		t.Run(fmt.Sprintf("while it was scheduled, quota %q", quota), func(t *testing.T) {
			blocked, _ := testBlockedEvals(t)
			blocked.Unblock("v1:1", 1000)
			blocked.Block(waiting())
			must.Eq(t, 0, blocked.Stats().TotalBlocked)
		})
	}
	t.Run("the quota only", func(t *testing.T) {
		e := mock.BlockedEval()
		e.QuotaLimitReached, e.SnapshotIndex, e.EscapedComputedClass = "q", 900, false
		e.ClassEligibility = map[string]bool{"v1:1": true}
		e.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {QuotaExhausted: []string{"cpu exhausted (2 > 1)"}}}
		blocked, _ := testBlockedEvals(t)
		blocked.UnblockClassAndQuota("v1:1", "another quota", 1000)
		blocked.Block(e)
		blocked.UnblockClassAndQuota("v1:1", "another quota", 1001)
		time.Sleep(200 * time.Millisecond)
		must.Eq(t, 1, blocked.Stats().TotalBlocked)
	})
}

// Writes that give quota back wake the evaluations that wait for it. Each case
// first shows that the usage went down.
func TestQuotaFreed_RareWrites(t *testing.T) {
	used := func(t *testing.T, fsm *nomadFSM) structs.QuotaResources {
		usage, err := fsm.State().QuotaUsageByName(nil, "q")
		must.NoError(t, err)
		return usage.RegionUsage("global").UsageResources()
	}
	apply := func(t *testing.T, fsm *nomadFSM, kind structs.MessageType, req any) {
		buf, err := structs.Encode(kind, req)
		must.NoError(t, err)
		log := makeLog(buf)
		log.Index = 30
		must.Nil(t, fsm.Apply(log))
	}
	t.Run("client update after one of a removed node", func(t *testing.T) {
		fsm, nodes, allocs := quotaBlockedFSM(t)
		must.NoError(t, fsm.State().DeleteNode(structs.MsgTypeTestSetup, 20, []string{nodes[0].ID}))
		waits := quotaWaits(t, fsm, nil, func() { quotaFinish(t, fsm, 30, allocs[0], allocs[1]) })
		must.Eq(t, 0, used(t, fsm).Allocations)
		must.False(t, waits)
	})
	t.Run("restore reconcile, ended on its client", func(t *testing.T) {
		fsm, _, allocs := quotaBlockedFSM(t)
		waits := quotaWaits(t, fsm, nil, func() {
			done := allocs[0].Copy()
			done.ClientStatus = structs.AllocClientStatusComplete
			apply(t, fsm, structs.RestoreReconcileRequestType, structs.RestoreReconcileRequest{ClientUpdates: []*structs.Allocation{done}, Now: 1})
		})
		must.Eq(t, 1, used(t, fsm).Allocations)
		must.False(t, waits)
	})
	t.Run("restore reconcile", func(t *testing.T) {
		fsm, _, allocs := quotaBlockedFSM(t)
		waits := quotaWaits(t, fsm, nil, func() {
			apply(t, fsm, structs.RestoreReconcileRequestType, structs.RestoreReconcileRequest{Lost: []string{allocs[0].ID}, Now: 1})
		})
		must.Eq(t, 1, used(t, fsm).Allocations)
		must.False(t, waits)
	})
	t.Run("memory_max goes away in place", func(t *testing.T) {
		fsm, _, allocs := quotaBlockedFSM(t)
		larger := allocs[0].Copy()
		larger.AllocatedResources.Tasks["web"].Memory.MemoryMaxMB = 1024
		must.NoError(t, fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 20, []*structs.Allocation{larger}))
		before := used(t, fsm).MemoryMaxMB
		waits := quotaWaits(t, fsm, nil, func() {
			smaller := larger.Copy()
			smaller.AllocatedResources.Tasks["web"].Memory.MemoryMaxMB = 0
			req := structs.ApplyPlanResultsRequest{}
			req.Job, req.AllocsUpdated = smaller.Job, []*structs.Allocation{smaller}
			apply(t, fsm, structs.ApplyPlanResultsRequestType, req)
		})
		must.Less(t, before, used(t, fsm).MemoryMaxMB)
		must.False(t, waits)
	})
}

// quotaDemand returns the blocked demand of one evaluation of a job.
func quotaDemand(t *testing.T, job *structs.Job, metrics map[string]*structs.AllocMetric, quota string) (cpu float64) {
	t.Helper()
	st := state.TestStateStore(t)
	must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, 10, mock.Node()))
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 11, nil, job))
	snap, err := st.Snapshot()
	must.NoError(t, err)
	eval := mock.BlockedEval()
	eval.Namespace, eval.JobID, eval.FailedTGAllocs, eval.QuotaLimitReached = job.Namespace, job.ID, metrics, quota
	for _, d := range collectBlocked(snap, []*structs.Evaluation{eval}) {
		for _, u := range d.unplaced {
			cpu += u.CPU * float64(u.Count)
		}
	}
	return cpu
}

// Group "node" waits for room on a node, group "quota" for the quota. Two
// allocations of 500 MHz need nodes; the quota does not hold them.
func TestQuota_BlockedDemandOfTheOtherGroup(t *testing.T) {
	job := mock.Job()
	job.TaskGroups[0].Name = "node"
	job.TaskGroups[0].Tasks[0].Resources.CPU = 500
	second := job.TaskGroups[0].Copy()
	second.Name = "quota"
	job.TaskGroups = append(job.TaskGroups, second)
	room := &structs.AllocMetric{NodesEvaluated: 1, NodesExhausted: 1, NodesAvailable: map[string]int{"dc1": 1}, CoalescedFailures: 1}
	must.Eq(t, 1000, quotaDemand(t, job, map[string]*structs.AllocMetric{"node": room}, ""))
	must.Eq(t, 1000, quotaDemand(t, job, map[string]*structs.AllocMetric{"node": room,
		"quota": {QuotaExhausted: []string{"cpu exhausted"}, NodesAvailable: map[string]int{"dc1": 1}}}, "q"))
}

// A prestart task of 1000 MHz and a main task of 500 never run together:
// the scheduler and the quota count max(1000, 500) = 1000.
func TestQuota_LifecycleOfTheBlockedDemand(t *testing.T) {
	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Tasks[0].Resources.CPU = 500
	init := tg.Tasks[0].Copy()
	init.Name, init.Resources.CPU = "init", 1000
	init.Lifecycle = &structs.TaskLifecycleConfig{Hook: "prestart"}
	tg.Tasks = append(tg.Tasks, init)
	must.Eq(t, 1000, structs.TaskGroupQuotaResources(tg, 0).CPU)
	must.Eq(t, 1000, quotaDemand(t, job, map[string]*structs.AllocMetric{
		tg.Name: {NodesEvaluated: 1, NodesExhausted: 1, NodesAvailable: map[string]int{"dc1": 1}}}, ""))
}

// A newer evaluation of the same job replaces the blocked one: 1
// evaluation waits for a quota, not 3.
func TestQuota_BlockedGaugeAfterDuplicates(t *testing.T) {
	for _, escaped := range []bool{false, true} {
		blocked, _ := testBlockedEvals(t)
		first := mock.BlockedEval()
		first.QuotaLimitReached, first.EscapedComputedClass = "q", escaped
		for i := range 3 {
			next := first.Copy()
			next.ID, next.CreateIndex = uuid.Generate(), first.CreateIndex+uint64(i)
			blocked.Block(next)
		}
		stats := blocked.Stats()
		must.Eq(t, 1, stats.TotalBlocked)
		must.Eq(t, 1, stats.TotalQuotaLimit)
		must.Eq(t, 1, len(stats.BlockedResources.ByJob))
		for _, r := range stats.BlockedResources.ByJob {
			must.Eq(t, 100, r.CPU)
		}
		blocked.Untrack(first.JobID, first.Namespace)
		stats = blocked.Stats()
		must.Eq(t, 0, stats.TotalBlocked)
		must.Eq(t, 0, stats.TotalQuotaLimit)
	}
}
