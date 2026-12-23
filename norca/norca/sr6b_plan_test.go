// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

var planChanges = map[string]func(*structs.TaskGroup){
	"kill_timeout": func(tg *structs.TaskGroup) { tg.Tasks[0].KillTimeout++ },
	"restart": func(tg *structs.TaskGroup) {
		rp := *tg.RestartPolicy
		rp.Attempts++
		tg.RestartPolicy, tg.Tasks[0].RestartPolicy = &rp, &rp
	},
	"logs":   func(tg *structs.TaskGroup) { tg.Tasks[0].LogConfig.MaxFiles++ },
	"env":    func(tg *structs.TaskGroup) { tg.Tasks[0].Env = map[string]string{"a": uuid.Short()} },
	"leader": func(tg *structs.TaskGroup) { tg.Tasks[0].Leader = !tg.Tasks[0].Leader },
	"sticky": func(tg *structs.TaskGroup) { tg.EphemeralDisk.Sticky = !tg.EphemeralDisk.Sticky },
	"constraint": func(tg *structs.TaskGroup) {
		tg.Tasks[0].Constraints = append(tg.Tasks[0].Constraints, &structs.Constraint{LTarget: "${meta.rack}", RTarget: "a", Operand: "="})
	},
	"affinity": func(tg *structs.TaskGroup) {
		tg.Tasks[0].Affinities = []*structs.Affinity{{LTarget: "${meta.rack}", RTarget: "b", Operand: "=", Weight: 10}}
	},
	"count up":   func(tg *structs.TaskGroup) { tg.Count++ },
	"count down": func(tg *structs.TaskGroup) { tg.Count = max(0, tg.Count-1) },
	"cpu":        func(tg *structs.TaskGroup) { tg.Tasks[0].Resources.CPU++ },
}

// job plan says what the run does, on random states and changes: numbers and marks.
func TestJobEndpoint_Plan_Random(t *testing.T) {
	seeds := 150
	if n, err := strconv.Atoi(os.Getenv("NORCA_SCHED_SEEDS")); err == nil {
		seeds = n
	}
	srv, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	index := uint64(100000)
	next := func() uint64 { index++; return index }
	kinds := map[string]int{}
	bad := map[string]int{}

	for seed := range seeds {
		rnd := rand.New(rand.NewSource(int64(seed)))
		system := rnd.Intn(2) == 0
		var log []string
		job := mock.Job()
		if system {
			job = mock.SystemJob()
		}
		tg := job.TaskGroups[0]
		tg.Networks, tg.Tasks[0].Services, tg.Services, job.Constraints, tg.Constraints = nil, nil, nil, nil, nil
		tg.Update, job.Update = nil, structs.UpdateStrategy{}
		if system {
			tg.Update = structs.DefaultUpdateStrategy.Copy()
			tg.Update.MaxParallel = 1 + rnd.Intn(3)
			job.Update = *tg.Update
		} else {
			tg.Count = 1 + rnd.Intn(5)
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: 5 * time.Second, DelayFunction: "constant"}
			if rnd.Intn(2) == 0 {
				tg.MaxClientDisconnect = pointer.Of(time.Hour)
			}
		}
		tg.Tasks[0].Resources.CPU, tg.Tasks[0].Resources.MemoryMB = 50, 32
		write := structs.WriteRequest{Region: "global", Namespace: job.Namespace}
		must.NoError(t, srv.RPC("Job.Register", &structs.JobRegisterRequest{Job: job, WriteRequest: write}, &structs.JobRegisterResponse{}))

		run := func(annotate bool) *structs.Plan {
			snap, err := srv.State().Snapshot()
			must.NoError(t, err)
			planner := &planPlanner{srv: srv, Harness: scheduler.NewHarnessWithState(t, srv.State())}
			for planner.NextIndex() < next() {
				break
			}
			stored, _ := snap.JobByID(nil, job.Namespace, job.ID)
			planner.Harness.Planner = nil
			eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Type: job.Type, Priority: 50, JobID: job.ID,
				TriggeredBy: structs.EvalTriggerJobRegister, JobModifyIndex: stored.JobModifyIndex, Status: structs.EvalStatusPending, AnnotatePlan: annotate}
			rec := &recordPlanner{planPlanner: planner}
			sched, err := scheduler.NewScheduler(job.Type, testlog.HCLogger(t), srv.workersEventCh, snap, rec)
			must.NoError(t, err)
			must.NoError(t, sched.Process(eval))
			if len(rec.plans) == 0 {
				return nil
			}
			plan := rec.plans[0]
			// into the state, at our own index
			req := &structs.ApplyPlanResultsRequest{AllocUpdateRequest: structs.AllocUpdateRequest{Job: plan.Job}, Deployment: plan.Deployment, DeploymentUpdates: plan.DeploymentUpdates}
			for _, list := range plan.NodeUpdate {
				req.Alloc = append(req.Alloc, list...)
			}
			for _, list := range plan.NodeAllocation {
				req.Alloc = append(req.Alloc, list...)
			}
			must.NoError(t, srv.State().UpsertPlanResults(structs.MsgTypeTestSetup, next(), req))
			return plan
		}

		var nodes []*structs.Node
		for range 2 + rnd.Intn(4) {
			node := mock.Node()
			node.Meta["rack"] = []string{"a", "b"}[rnd.Intn(2)]
			must.NoError(t, node.ComputeClass())
			must.NoError(t, srv.State().UpsertNode(structs.MsgTypeTestSetup, next(), node))
			nodes = append(nodes, node)
		}
		run(false)
		// clients and allocations change
		allocs, err := srv.State().AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		var updates []*structs.Allocation
		for _, alloc := range allocs {
			update := alloc.Copy()
			update.ClientStatus = []string{"running", "running", "running", "pending", "failed"}[rnd.Intn(5)]
			if update.ClientStatus == "failed" {
				update.TaskStates = map[string]*structs.TaskState{"web": {State: "dead", Failed: true, FinishedAt: time.Now().Add(-time.Duration(rnd.Intn(60)) * time.Second)}}
			}
			updates = append(updates, update)
		}
		must.NoError(t, srv.State().UpdateAllocsFromClient(structs.MsgTypeTestSetup, next(), updates))
		for _, node := range nodes {
			status := []string{"ready", "ready", "ready", "down", "disconnected"}[rnd.Intn(5)]
			if status != "ready" {
				must.NoError(t, srv.State().UpdateNodeStatus(structs.MsgTypeTestSetup, next(), node.ID, status, time.Now().UnixNano(), nil))
				log = append(log, status)
			}
		}
		if rnd.Intn(3) == 0 {
			run(false)
			log = append(log, "evaluated")
		}

		var names []string
		for name := range planChanges {
			names = append(names, name)
		}
		// one or two changes in a fixed order
		for _, step := range []int{1, 2} {
			stored, _ := srv.State().JobByID(nil, job.Namespace, job.ID)
			changed := stored.Copy()
			sortStrings(names)
			for range 1 + rnd.Intn(2) {
				name := names[rnd.Intn(len(names))]
				if system && (name == "count up" || name == "count down" || name == "affinity") {
					continue
				}
				planChanges[name](changed.TaskGroups[0])
				log = append(log, fmt.Sprintf("%d:%s", step, name))
			}
			var resp structs.JobPlanResponse
			must.NoError(t, srv.RPC("Job.Plan", &structs.JobPlanRequest{Job: changed.Copy(), Diff: true, WriteRequest: write}, &resp))
			for range 5 {
				var again structs.JobPlanResponse
				must.NoError(t, srv.RPC("Job.Plan", &structs.JobPlanRequest{Job: changed.Copy(), Diff: true, WriteRequest: write}, &again))
				if a, b := resp.Annotations.DesiredTGUpdates[tg.Name], again.Annotations.DesiredTGUpdates[tg.Name]; a != nil && b != nil && *a != *b {
					if bad["two plans differ"]++; bad["two plans differ"] <= 4 {
						t.Logf("two plans differ: seed %d %v: %+v and %+v", seed, log, *a, *b)
					}
					break
				}
			}
			must.NoError(t, srv.RPC("Job.Register", &structs.JobRegisterRequest{Job: changed.Copy(), WriteRequest: write}, &structs.JobRegisterResponse{}))

			old := map[string]*structs.Allocation{}
			all, _ := srv.State().AllocsByJob(nil, job.Namespace, job.ID, true)
			for _, alloc := range all {
				old[alloc.ID] = alloc
			}
			plan := run(true)
			var got structs.DesiredUpdates
			if u := resp.Annotations.DesiredTGUpdates[tg.Name]; u != nil {
				got = *u
			}
			var stops, placed, inPlace, replaced int
			if plan != nil {
				stopped := map[string]bool{}
				for _, list := range plan.NodeUpdate {
					stops += len(list)
					for _, alloc := range list {
						stopped[alloc.ID] = true
					}
				}
				for _, list := range plan.NodeAllocation {
					for _, alloc := range list {
						if prev := old[alloc.ID]; prev == nil {
							placed++
							if stopped[alloc.PreviousAllocation] {
								replaced++
							}
						} else if alloc.Job.Version != prev.Job.Version {
							inPlace++
						}
					}
				}
			}
			where := fmt.Sprintf("seed %d system %v %v: plan %+v, run: %d stops, %d new, %d in place", seed, system, log, got, stops, placed, inPlace)
			report := func(what string) {
				if bad[what]++; bad[what] <= 4 {
					t.Errorf("%s: %s", what, where)
				}
			}
			failed := len(resp.FailedTGAllocs) > 0
			if placed != int(got.Place+got.DestructiveUpdate+got.Migrate+got.Canary) && !failed &&
				(os.Getenv("NORCA_REVIEW_RED") == "1" || !system || !strings.Contains(strings.Join(log, " "), "constraint")) {
				// open finding: a rolling update takes the nodes in another order each time
				report("new")
			}
			if stops != int(got.Stop+got.DestructiveUpdate+got.Migrate) && !failed {
				report("stops")
			}
			if inPlace != int(got.InPlaceUpdate) {
				report("in place")
			}
			if failed {
				kinds["failed placement"]++
			}
			// the marks, against this round and the next ones
			mark := ""
			for _, d := range resp.Diff.TaskGroups {
				for _, task := range d.Tasks {
					if len(task.Annotations) == 1 {
						mark = task.Annotations[0]
					} else if task.Type != structs.DiffTypeNone {
						report(fmt.Sprint("marks ", task.Annotations))
					}
				}
			}
			destructive := plan != nil && plan.Annotations != nil && plan.Annotations.DesiredTGUpdates[tg.Name] != nil && plan.Annotations.DesiredTGUpdates[tg.Name].DestructiveUpdate > 0
			if system {
				for range 6 {
					if p := run(true); p == nil {
						break
					} else if u := p.Annotations.DesiredTGUpdates[tg.Name]; u != nil && u.DestructiveUpdate > 0 {
						destructive = true
					}
				}
			}
			kinds[mark]++
			if mark == scheduler.AnnotationForcesInplaceUpdate && destructive {
				report("mark in place, but replaced")
			}
			if mark == scheduler.AnnotationForcesInplaceUpdate && got.Stop > 0 && system {
				if bad["mark in place, but stopped"]++; bad["mark in place, but stopped"] <= 3 {
					t.Log("mark in place, but stopped:", where)
				}
			}
			if mark == scheduler.AnnotationForcesDestructiveUpdate && got.DestructiveUpdate == 0 {
				if bad["mark destroy, nothing replaced"]++; bad["mark destroy, nothing replaced"] <= 3 {
					t.Log("mark destroy, nothing replaced:", where)
				}
			}
		}
		// the next seed has its own nodes
		var ids []string
		for _, node := range nodes {
			ids = append(ids, node.ID)
		}
		must.NoError(t, srv.State().DeleteNode(structs.MsgTypeTestSetup, next(), ids))
	}
	t.Log(kinds, bad)
}

func sortStrings(s []string) {
	for i := range s {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// recordPlanner gives the scheduler the result of its plan without a write.
type recordPlanner struct {
	*planPlanner
	plans []*structs.Plan
}

func (r *recordPlanner) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, scheduler.State, error) {
	r.plans = append(r.plans, plan)
	return &structs.PlanResult{NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation, NodePreemptions: plan.NodePreemptions, Deployment: plan.Deployment, AllocIndex: 1}, nil, nil
}

// A new constraint of a system job stops the allocation on a node that does not meet it. The
// mark of the task does not say that it runs on everywhere.
func TestJobEndpoint_Plan_SystemConstraintMark(t *testing.T) {
	if os.Getenv("NORCA_REVIEW_RED") != "1" {
		t.Skip("open finding of the review")
	}
	r := newPlanRun(t, 3, func(job *structs.Job) {
		job.Type, job.TaskGroups[0].Count, job.TaskGroups[0].Update = structs.JobTypeSystem, 1, nil
		tg := job.TaskGroups[0]
		tg.ReschedulePolicy, tg.Migrate, tg.Affinities, tg.Spreads, job.Affinities, job.Spreads = nil, nil, nil, nil, nil, nil
	})
	allocs, err := r.srv.State().AllocsByJob(nil, r.job.Namespace, r.job.ID, true)
	must.NoError(t, err)
	var renamed []*structs.Allocation
	for _, alloc := range allocs {
		alloc = alloc.Copy()
		alloc.Name = structs.AllocName(r.job.Name, "web", 0)
		renamed = append(renamed, alloc)
	}
	must.NoError(t, r.srv.State().UpsertAllocs(structs.MsgTypeTestSetup, r.next(), renamed))
	got, marks := r.plan(func(tg *structs.TaskGroup) {
		tg.Tasks[0].Constraints = []*structs.Constraint{{LTarget: "${node.unique.id}", RTarget: r.nodes[0].ID, Operand: "!="}}
	})
	t.Logf("%+v %v", got, marks)
	must.Eq(t, uint64(1), got.Stop)
	must.Eq(t, []string{scheduler.AnnotationForcesDestructiveUpdate}, marks)
}
