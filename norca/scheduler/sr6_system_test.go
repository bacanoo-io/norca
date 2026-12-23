// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"os"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// openSR6 skips a test that shows an open finding of the review of the generic and the
// system scheduler. NORCA_REVIEW_RED=1 runs it, to see it fail.
func openSR6(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding " + finding)
	}
}

// sr6Cluster is a harness with nodes of 3900 MHz and a job whose allocations run.
type sr6Cluster struct {
	*Harness
	t     testing.TB
	nodes []*structs.Node
}

func newSR6Cluster(t testing.TB, nodes int) *sr6Cluster {
	c := &sr6Cluster{Harness: NewHarness(t), t: t}
	for range nodes {
		node := mock.Node()
		must.NoError(t, node.ComputeClass())
		must.NoError(t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), node))
		c.nodes = append(c.nodes, node)
	}
	return c
}

// sr6Job returns a job with a group of one small task for each name.
func sr6Job(jobType string, groups ...string) *structs.Job {
	job := mock.SystemJob()
	job.Type, job.Priority, job.Constraints = jobType, structs.JobDefaultPriority, nil
	first := job.TaskGroups[0]
	job.TaskGroups = nil
	for _, name := range groups {
		tg := first.Copy()
		tg.Name, tg.Networks = name, nil
		tg.Tasks[0].Resources = &structs.Resources{CPU: 500, MemoryMB: 64}
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	return job
}

func sr6Factory(jobType string) Factory {
	return map[string]Factory{
		structs.JobTypeService: NewServiceScheduler, structs.JobTypeBatch: NewBatchScheduler,
		structs.JobTypeSystem: NewSystemScheduler, structs.JobTypeSysBatch: NewSysBatchScheduler,
	}[jobType]
}

// register stores the job as the servers do.
func (c *sr6Cluster) register(job *structs.Job) {
	c.t.Helper()
	must.NoError(c.t, c.State.UpsertJob(structs.MsgTypeTestSetup, c.NextIndex(), nil, job))
}

// evaluate processes a new evaluation of the job and returns its plan, nil for none, and
// the evaluation as it ended.
func (c *sr6Cluster) evaluate(job *structs.Job, trigger string, annotate bool) (*structs.Plan, *structs.Evaluation) {
	c.t.Helper()
	eval := &structs.Evaluation{
		ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type, JobID: job.ID,
		TriggeredBy: trigger, Status: structs.EvalStatusPending, AnnotatePlan: annotate,
	}
	must.NoError(c.t, c.State.UpsertEvals(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Evaluation{eval}))
	plans, created := len(c.Plans), len(c.CreateEvals)
	must.NoError(c.t, c.Process(sr6Factory(job.Type), eval))
	ended := c.Evals[len(c.Evals)-1]
	stored := append([]*structs.Evaluation{ended.Copy()}, c.CreateEvals[created:]...)
	must.NoError(c.t, c.State.UpsertEvals(structs.MsgTypeTestSetup, c.NextIndex(), stored))
	if len(c.Plans) == plans {
		return nil, ended
	}
	return c.Plans[len(c.Plans)-1], ended
}

// live returns the allocations of the job that are not terminal, by node.
func (c *sr6Cluster) live(job *structs.Job) map[string][]*structs.Allocation {
	c.t.Helper()
	allocs, err := c.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(c.t, err)
	out := make(map[string][]*structs.Allocation)
	for _, a := range allocs {
		if !a.TerminalStatus() {
			out[a.NodeID] = append(out[a.NodeID], a)
		}
	}
	return out
}

// report writes what the clients say of all live allocations of the job.
func (c *sr6Cluster) report(job *structs.Job, status string) {
	c.t.Helper()
	var updates []*structs.Allocation
	for _, allocs := range c.live(job) {
		for _, a := range allocs {
			update := a.Copy()
			update.ClientStatus = status
			updates = append(updates, update)
		}
	}
	must.NoError(c.t, c.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.NextIndex(), updates))
}

// update returns the next version of the job with a change.
func sr6Change(job *structs.Job, change func(*structs.Job)) *structs.Job {
	next := job.Copy()
	change(next)
	return next
}

// planned counts what a plan does with the allocations of a group: placed ones, stopped
// ones, and updates in place.
func planned(c *sr6Cluster, plan *structs.Plan, group string) (placed, stopped, inPlace int) {
	for _, allocs := range plan.NodeAllocation {
		for _, a := range allocs {
			if a.TaskGroup != group {
				continue
			}
			if a.CreateIndex == 0 {
				placed++
			} else {
				inPlace++
			}
		}
	}
	for _, allocs := range plan.NodeUpdate {
		for _, a := range allocs {
			if a.TaskGroup == group {
				stopped++
			}
		}
	}
	return placed, stopped, inPlace
}

// sr6Node stores a node of a datacenter, pool and zone.
func sr6Node(t testing.TB, h *Harness, dc, pool, zone string) *structs.Node {
	node := mock.Node()
	node.Datacenter, node.NodePool, node.Meta["zone"] = dc, pool, zone
	must.NoError(t, node.ComputeClass())
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	return node
}

// job plan shows how many allocations a new version creates. The constraint of the new
// version leaves one node of three: the two others are stopped, none is created.
func TestSystemSched_PlanCountsFilteredUpdates(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 3)
	job := sr6Job(structs.JobTypeSystem, "web")
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)

	next := sr6Change(job, func(j *structs.Job) {
		j.Constraints = []*structs.Constraint{{LTarget: "${node.unique.id}", RTarget: c.nodes[0].ID, Operand: "="}}
	})
	c.register(next)
	plan, _ := c.evaluate(next, structs.EvalTriggerJobRegister, true)
	placed, stopped, inPlace := planned(c, plan, "web")
	must.Eq(t, []int{0, 2, 1}, []int{placed, stopped, inPlace})
	must.Eq(t, structs.DesiredUpdates{Stop: 2, InPlaceUpdate: 1}, *plan.Annotations.DesiredTGUpdates["web"])
}

// A placement of a node that does not meet the constraints is not counted, whatever it was
// to do, and no count falls below zero.
func TestCountFiltered(t *testing.T) {
	ci.Parallel(t)
	tg := &structs.TaskGroup{Name: "web"}
	running := &structs.Allocation{ID: "a", ClientStatus: structs.AllocClientStatusRunning, DesiredStatus: structs.AllocDesiredStatusRun}
	ended := &structs.Allocation{ID: "b", ClientStatus: structs.AllocClientStatusFailed, DesiredStatus: structs.AllocDesiredStatusRun}
	for name, tc := range map[string]struct {
		alloc        *structs.Allocation
		before, want structs.DesiredUpdates
	}{
		"first start":       {&structs.Allocation{NodeID: "n"}, structs.DesiredUpdates{Place: 2}, structs.DesiredUpdates{Place: 1}},
		"later start":       {ended, structs.DesiredUpdates{Place: 1}, structs.DesiredUpdates{}},
		"update":            {running, structs.DesiredUpdates{Place: 1, DestructiveUpdate: 1}, structs.DesiredUpdates{Place: 1, Stop: 1}},
		"start not counted": {ended, structs.DesiredUpdates{Ignore: 1}, structs.DesiredUpdates{Ignore: 1}},
	} {
		got := tc.before
		annotations := &structs.PlanAnnotations{DesiredTGUpdates: map[string]*structs.DesiredUpdates{"web": &got}}
		countFiltered(annotations, allocTuple{TaskGroup: tg, Alloc: tc.alloc})
		must.Eq(t, tc.want, got, must.Sprint(name))
	}
	countFiltered(nil, allocTuple{TaskGroup: tg, Alloc: running})
	countFiltered(&structs.PlanAnnotations{}, allocTuple{TaskGroup: tg, Alloc: running})
}

// The annotations name what the plan does. A node goes down: its allocation is lost and
// stopped, and job plan shows a stop, as it does for a service job.
func TestSystemSched_PlanCountsLost(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 2)
	job := sr6Job(structs.JobTypeSystem, "web")
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	must.NoError(t, c.State.UpdateNodeStatus(structs.MsgTypeTestSetup, c.NextIndex(), c.nodes[0].ID, structs.NodeStatusDown, 0, nil))
	plan, _ := c.evaluate(job, structs.EvalTriggerNodeUpdate, true)
	_, stopped, _ := planned(c, plan, "web")
	must.Eq(t, 1, stopped)
	must.MapContainsKey(t, plan.Annotations.DesiredTGUpdates, "web")
	must.Eq(t, structs.DesiredUpdates{Stop: 1, Ignore: 1}, *plan.Annotations.DesiredTGUpdates["web"])
}

// A rolling update of 5 nodes, one at a time: job plan shows one update, like for a service
// job, and not the four that wait for the next rounds.
func TestSystemSched_PlanCountsHeldBack(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 5)
	job := sr6Job(structs.JobTypeSystem, "web")
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"v": "2"} })
	c.register(next)
	plan, _ := c.evaluate(next, structs.EvalTriggerJobRegister, true)
	_, stopped, _ := planned(c, plan, "web")
	must.Eq(t, 1, stopped)
	must.Eq(t, structs.DesiredUpdates{DestructiveUpdate: 1, Ignore: 4}, *plan.Annotations.DesiredTGUpdates["web"])
}

// The new version of a job asks for 5000 MHz, a node has 3900. "An allocation for whose new
// version no node has room keeps running in the old one": that holds for a service job.
func TestSched_UpdateWithoutRoomKeepsOldAllocs(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct{ jobType, finding string }{
		{structs.JobTypeService, ""}, {structs.JobTypeSystem, ""},
	} {
		t.Run(tc.jobType, func(t *testing.T) {
			if tc.finding != "" {
				openSR6(t, tc.finding)
			}
			c := newSR6Cluster(t, 3)
			job := sr6Job(tc.jobType, "web")
			job.TaskGroups[0].Count = 1
			job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
			if tc.jobType == structs.JobTypeService {
				job.TaskGroups[0].Count = 3
				job.TaskGroups[0].ReschedulePolicy = &structs.DefaultServiceJobReschedulePolicy
			}
			c.register(job)
			c.evaluate(job, structs.EvalTriggerJobRegister, false)
			c.report(job, structs.AllocClientStatusRunning)

			next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = 5000 })
			c.register(next)
			for range 3 { // the job, and two rounds of the rolling update
				c.evaluate(next, structs.EvalTriggerRollingUpdate, false)
			}
			live := 0
			for _, allocs := range c.live(job) {
				live += len(allocs)
			}
			must.Eq(t, 3, live)
		})
	}
}

// "The job is updated at a rate of max_parallel, waiting stagger duration before the next
// set of updates." Six nodes, max_parallel 1, stagger 30s: in the first second one
// allocation is updated, whatever else evaluates the job in that second.
func TestSystemSched_StaggerBetweenEvaluations(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 6)
	job := sr6Job(structs.JobTypeSystem, "web")
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)

	next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"} })
	c.register(next)
	c.evaluate(next, structs.EvalTriggerJobRegister, false)
	for range 3 { // a node of another datacenter changes an attribute
		c.evaluate(next, structs.EvalTriggerNodeUpdate, false)
	}
	updated := 0
	for _, allocs := range c.live(job) {
		for _, a := range allocs {
			if a.Job.Version == 1 {
				updated++
			}
		}
	}
	rounds := 0
	for _, eval := range c.CreateEvals {
		if eval.TriggeredBy == structs.EvalTriggerRollingUpdate {
			rounds++
		}
	}
	must.Eq(t, []int{1, 1}, []int{updated, rounds}, must.Sprint("allocations updated at once, evaluations of the next round"))
}

// Only the name of a job changes, not its ID. It is updated at the rate of max_parallel.
func TestSystemSched_RenamedJobKeepsRate(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 5)
	job := sr6Job(structs.JobTypeSystem, "web")
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	next := sr6Change(job, func(j *structs.Job) { j.Name = "other" })
	c.register(next)
	if plan, _ := c.evaluate(next, structs.EvalTriggerJobRegister, false); plan != nil {
		_, stopped, _ := planned(c, plan, "web")
		must.LessEq(t, 1, stopped)
	}
}

// An allocation comes back on a node that takes no new work. Its job has a new version,
// which would replace it. On such a node a system job leaves the old version alone, as it
// does with an allocation that never was disconnected.
func TestSystemSched_ReconnectOnIneligibleNode(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name        string
		disconnects bool
	}{{"connected", false}, {"reconnected", true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSR6Cluster(t, 1)
			job := sr6Job(structs.JobTypeSystem, "web")
			job.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Hour)
			c.register(job)
			c.evaluate(job, structs.EvalTriggerJobRegister, false)
			c.report(job, structs.AllocClientStatusRunning)
			id := c.nodes[0].ID
			status := func(status string) {
				must.NoError(t, c.State.UpdateNodeStatus(structs.MsgTypeTestSetup, c.NextIndex(), id, status, 0, nil))
			}
			if tc.disconnects {
				status(structs.NodeStatusDisconnected)
				c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
			}
			next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"} })
			c.register(next)
			must.NoError(t, c.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, c.NextIndex(), id, structs.NodeSchedulingIneligible, 0, nil, false))
			if tc.disconnects {
				status(structs.NodeStatusReady)
				c.report(job, structs.AllocClientStatusRunning)
			}
			_, eval := c.evaluate(next, structs.EvalTriggerReconnect, false)
			must.MapLen(t, 1, c.live(job), must.Sprint("the allocation was stopped, and nothing replaces it"))
			must.Eq(t, 0, eval.QueuedAllocations["web"])
		})
	}
}

// An allocation comes back in the version of the job, and its node has another zone since
// then. That stops no allocation that never was disconnected, and none that is back.
func TestSystemSched_ReconnectOnChangedNode(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 0)
	c.nodes = append(c.nodes, sr6Node(t, c.Harness, "dc1", "default", "a"))
	job := sr6Job(structs.JobTypeSystem, "web")
	job.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Hour)
	job.Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: "a", Operand: "="}}
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	id := c.nodes[0].ID
	must.NoError(t, c.State.UpdateNodeStatus(structs.MsgTypeTestSetup, c.NextIndex(), id, structs.NodeStatusDisconnected, 0, nil))
	c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
	node, err := c.State.NodeByID(nil, id)
	must.NoError(t, err)
	node = node.Copy()
	node.Status, node.Meta["zone"] = structs.NodeStatusReady, "b"
	must.NoError(t, node.ComputeClass())
	must.NoError(t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), node))
	c.report(job, structs.AllocClientStatusRunning)

	c.evaluate(job, structs.EvalTriggerReconnect, false)
	live := c.live(job)[id]
	must.Len(t, 1, live)
	must.False(t, live[0].NeedsToReconnect())
	plan, _ := c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
	must.Nil(t, plan)
}

// An allocation of a system job is marked to be stopped, by `norca alloc stop` or a drain, or
// its client is away for too long. Its replacement comes in the same evaluation when the node
// still takes work, in the version that the job has now.
func TestSystemSched_StoppedIsReplaced(t *testing.T) {
	ci.Parallel(t)
	mark := func(c *sr6Cluster, a *structs.Allocation) {
		must.NoError(c.t, c.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, c.NextIndex(),
			map[string]*structs.DesiredTransition{a.ID: {Migrate: pointer.Of(true)}}, nil))
	}
	for _, tc := range []struct {
		name     string
		replaced bool
		stop     func(c *sr6Cluster, a *structs.Allocation)
	}{
		{"alloc stop", true, mark},
		{"alloc stop, node ineligible", false, func(c *sr6Cluster, a *structs.Allocation) {
			mark(c, a)
			must.NoError(c.t, c.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, c.NextIndex(), a.NodeID, structs.NodeSchedulingIneligible, 0, nil, false))
		}},
		{"node drain", false, func(c *sr6Cluster, a *structs.Allocation) {
			mark(c, a)
			must.NoError(c.t, c.State.UpdateNodeDrain(structs.MsgTypeTestSetup, c.NextIndex(), a.NodeID,
				&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, 0, nil, nil, ""))
		}},
		{"job outside of the datacenter", false, func(c *sr6Cluster, a *structs.Allocation) {
			mark(c, a)
			c.register(sr6Change(a.Job, func(j *structs.Job) { j.Datacenters = []string{"dc2"} }))
		}},
		{"expired, node back", true, func(c *sr6Cluster, a *structs.Allocation) {
			unknown := a.Copy()
			unknown.ClientStatus = structs.AllocClientStatusUnknown
			unknown.AllocStates = []*structs.AllocState{{Field: structs.AllocStateFieldClientStatus,
				Value: structs.AllocClientStatusUnknown, Time: time.Now().Add(-2 * time.Hour)}}
			must.NoError(c.t, c.State.UpsertAllocs(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Allocation{unknown}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSR6Cluster(t, 2)
			job := sr6Job(structs.JobTypeSystem, "web")
			job.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Hour)
			c.register(job)
			c.evaluate(job, structs.EvalTriggerJobRegister, false)
			c.report(job, structs.AllocClientStatusRunning)
			a := c.live(job)[c.nodes[0].ID][0]
			tc.stop(c, a)
			now, err := c.State.JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			_, eval := c.evaluate(now, structs.EvalTriggerAllocStop, false)
			must.Eq(t, 0, eval.QueuedAllocations["web"])
			live := c.live(job)[a.NodeID]
			if !tc.replaced {
				must.SliceEmpty(t, live)
				return
			}
			must.Len(t, 1, live)
			must.Eq(t, a.ID, live[0].PreviousAllocation)
			plan, _ := c.evaluate(now, structs.EvalTriggerNodeUpdate, false)
			must.Nil(t, plan)
		})
	}
}

// A sysbatch job had its run on two nodes, and still runs one more group. One of the nodes
// takes no new work. The next version cannot run there: nothing is queued for it, and it
// does not take the place of the other node in the rolling update.
func TestSysBatchSched_EndedOnIneligibleNode(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 1)
	job := sr6Job(structs.JobTypeSysBatch, "once", "long")
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	for _, a := range c.live(job)[c.nodes[0].ID] {
		if a.TaskGroup == "once" {
			ended := a.Copy()
			ended.ClientStatus = structs.AllocClientStatusComplete
			must.NoError(t, c.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Allocation{ended}))
		}
	}
	must.NoError(t, c.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, c.NextIndex(), c.nodes[0].ID, structs.NodeSchedulingIneligible, 0, nil, false))
	next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"} })
	c.register(next)
	_, eval := c.evaluate(next, structs.EvalTriggerJobRegister, false)
	must.Eq(t, 0, eval.QueuedAllocations["once"], must.Sprint("no evaluation waits for it"))
}

// Which part of an update leaves the count, the resources and the spread as they are: one in
// place. Three allocations of 1200 MHz fill a node of 3900: the update in place is checked
// without the allocation it is about, once, and with the two others.
func TestGenericSched_InPlaceKeepsAllocs(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 1)
	job := sr6Job(structs.JobTypeService, "web")
	tg := job.TaskGroups[0]
	tg.Count, tg.Tasks[0].Resources.CPU = 3, 1200
	tg.Networks = []*structs.NetworkResource{{DynamicPorts: []structs.Port{{Label: "http", HostNetwork: "default"}}}}
	tg.ReschedulePolicy = &structs.DefaultServiceJobReschedulePolicy
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	before := map[string]*structs.Allocation{}
	for _, a := range c.live(job)[c.nodes[0].ID] {
		before[a.ID] = a
	}
	must.MapLen(t, 3, before)

	next := sr6Change(job, func(j *structs.Job) {
		j.Spreads = []*structs.Spread{{Attribute: "${node.datacenter}", Weight: 50}}
	})
	c.register(next)
	plan, _ := c.evaluate(next, structs.EvalTriggerJobRegister, true)
	placed, stopped, inPlace := planned(c, plan, "web")
	must.Eq(t, []int{0, 0, 3}, []int{placed, stopped, inPlace})
	must.Eq(t, uint64(3), plan.Annotations.DesiredTGUpdates["web"].InPlaceUpdate)
	after := c.live(job)[c.nodes[0].ID]
	must.Len(t, 3, after)
	for _, a := range after {
		must.Eq(t, 1, a.Job.Version)
		must.Eq(t, before[a.ID].AllocatedResources, a.AllocatedResources)
	}
}

// One allocation of version 0 fails while version 1 waits for the promotion of its canary.
// Its replacement is of version 0 again, for the datacenters of version 0. Its disk is
// sticky, but its node is in a datacenter that version 0 does not name.
func TestGenericSched_StickyDiskOfOldVersion(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	c := &sr6Cluster{Harness: h, t: t}
	n1, n2 := sr6Node(t, h, "dc1", "default", ""), sr6Node(t, h, "dc1", "default", "")
	job := sr6Job(structs.JobTypeService, "web")
	job.Datacenters = []string{"dc1"}
	tg := job.TaskGroups[0]
	tg.EphemeralDisk.Sticky = true
	tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, DelayFunction: "constant"}
	tg.Update = &structs.UpdateStrategy{MaxParallel: 1, Canary: 1, HealthCheck: "checks",
		MinHealthyTime: time.Second, HealthyDeadline: time.Minute}
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	d, err := h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	d = d.Copy()
	d.Status = structs.DeploymentStatusSuccessful
	must.NoError(t, h.State.UpsertDeployment(h.NextIndex(), d))

	var old *structs.Allocation
	for _, allocs := range c.live(job) {
		old = allocs[0]
	}
	next := sr6Change(job, func(j *structs.Job) {
		j.Datacenters = []string{"dc1", "dc2"}
		j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"}
	})
	c.register(next)
	c.evaluate(next, structs.EvalTriggerJobRegister, false) // the canary

	// The node of the old allocation starts again in dc2, then the allocation fails
	node := n1
	if old.NodeID == n2.ID {
		node = n2
	}
	moved, err := h.State.NodeByID(nil, node.ID)
	must.NoError(t, err)
	moved = moved.Copy()
	moved.Datacenter = "dc2"
	must.NoError(t, moved.ComputeClass())
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), moved))
	failed := old.Copy()
	failed.ClientStatus = structs.AllocClientStatusFailed
	failed.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Failed: true, FinishedAt: time.Now().Add(-time.Minute)}}
	must.NoError(t, h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{failed}))
	c.evaluate(next, structs.EvalTriggerRetryFailedAlloc, false)
	replacement := replacementOf(t, h, job, old.ID)
	must.Eq(t, uint64(0), replacement.Job.Version)
	on, err := h.State.NodeByID(nil, replacement.NodeID)
	must.NoError(t, err)
	must.SliceContains(t, replacement.Job.Datacenters, on.Datacenter)
}

// The update block may stand in a group ("job -> group -> update"), and for system jobs
// its max_parallel and stagger are enforced. The job has the defaults, one every 30s.
func TestSystemSched_UpdateBlockOfGroup(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 6)
	job := sr6Job(structs.JobTypeSystem, "web")
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.TaskGroups[0].Update.MaxParallel, job.TaskGroups[0].Update.Stagger = 3, 10*time.Second
	must.NoError(t, job.Validate())
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"} })
	c.register(next)
	plan, _ := c.evaluate(next, structs.EvalTriggerJobRegister, false)
	_, stopped, _ := planned(c, plan, "web")
	must.Eq(t, 3, stopped)
	must.Eq(t, 10*time.Second, c.CreateEvals[len(c.CreateEvals)-1].Wait)
}

// A node drains, and no other node has room. The drainer marks max_parallel allocations, 1
// of 3 here, and the scheduler stops it before it has a place for the replacement: count -
// max_parallel = 2 run on, as documented, and one evaluation waits for room.
func TestGenericSched_DrainWithoutRoom(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 1)
	job := sr6Job(structs.JobTypeService, "web")
	tg := job.TaskGroups[0]
	tg.Count, tg.Tasks[0].Resources.CPU = 3, 1200 // of 3900 MHz
	tg.ReschedulePolicy = &structs.DefaultServiceJobReschedulePolicy
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	id := c.nodes[0].ID
	must.NoError(t, c.State.UpdateNodeDrain(structs.MsgTypeTestSetup, c.NextIndex(), id,
		&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, 0, nil, nil, ""))
	marked := c.live(job)[id][0].ID
	must.NoError(t, c.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, c.NextIndex(),
		map[string]*structs.DesiredTransition{marked: {Migrate: pointer.Of(true)}}, nil))
	_, eval := c.evaluate(job, structs.EvalTriggerNodeDrain, false)
	must.Len(t, 2, c.live(job)[id])
	must.Eq(t, 1, eval.QueuedAllocations["web"])
	must.Len(t, 1, c.CreateEvals)
	must.Eq(t, structs.EvalStatusBlocked, c.CreateEvals[0].Status)
}

// "The system scheduler is used to register jobs that should be run on all clients that meet
// the job's constraints." Four nodes are of one class. The driver of one of them is not
// healthy: that is no part of the class, and the job runs on the three others.
func TestSystemSched_UnhealthyDriverOfOneNode(t *testing.T) {
	ci.Parallel(t)
	for i := range 4 {
		c := newSR6Cluster(t, 4)
		sick, err := c.State.NodeByID(nil, c.nodes[i].ID)
		must.NoError(t, err)
		sick = sick.Copy()
		sick.Drivers["exec"].Healthy = false
		must.NoError(t, sick.ComputeClass())
		must.Eq(t, c.nodes[(i+1)%4].ComputedClass, sick.ComputedClass)
		must.NoError(t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), sick))
		job := sr6Job(structs.JobTypeSystem, "web")
		c.register(job)
		_, eval := c.evaluate(job, structs.EvalTriggerJobRegister, false)
		if live := len(c.live(job)); live != 3 {
			t.Errorf("the job runs on %d of 3 nodes, %d queued, %d evaluations wait", live, eval.QueuedAllocations["web"], len(c.CreateEvals))
		}
	}
}

// The run of a sysbatch job has ended on the nodes, and only the name of the job changes. A
// service or batch job with another name keeps its allocations, a system one too: the name
// is no part of what runs. What is new gets the new name.
func TestSystemSched_RenamedJobKeepsAllocs(t *testing.T) {
	ci.Parallel(t)
	for _, jobType := range []string{structs.JobTypeSystem, structs.JobTypeSysBatch} {
		t.Run(jobType, func(t *testing.T) {
			c := newSR6Cluster(t, 2)
			job := sr6Job(jobType, "web")
			c.register(job)
			c.evaluate(job, structs.EvalTriggerJobRegister, false)
			c.report(job, structs.AllocClientStatusRunning)
			next := sr6Change(job, func(j *structs.Job) { j.Name = "other" })
			c.register(next)
			plan, _ := c.evaluate(next, structs.EvalTriggerJobRegister, false)
			placed, stopped, inPlace := planned(c, plan, "web")
			must.Eq(t, []int{0, 0, 2}, []int{placed, stopped, inPlace})

			plan, _ = c.evaluate(next, structs.EvalTriggerNodeUpdate, false)
			must.Nil(t, plan)
			c.nodes = append(c.nodes, sr6Node(t, c.Harness, "dc1", "default", ""))
			c.evaluate(next, structs.EvalTriggerNodeUpdate, false)
			must.Eq(t, "other.web[0]", c.live(next)[c.nodes[2].ID][0].Name)
		})
	}
}

// Two groups of a system job have a new version. An update is made as far as the node allows,
// and no allocation is stopped that gets no replacement.
func TestSystemSched_UpdatesOfOneNode(t *testing.T) {
	ci.Parallel(t)
	port := func(tg *structs.TaskGroup, value int) {
		tg.Networks = structs.Networks{{Mode: "host", ReservedPorts: []structs.Port{{Label: "http", Value: value, HostNetwork: "default"}}}}
	}
	for _, tc := range []struct {
		name          string
		before, after func(a, b *structs.TaskGroup)
		updated       []string // the groups that run the new version
		queued        map[string]int
	}{
		{"static ports change places",
			func(a, b *structs.TaskGroup) { port(a, 8080); port(b, 8081) },
			func(a, b *structs.TaskGroup) { port(a, 8081); port(b, 8080) },
			[]string{"a", "b"}, map[string]int{"a": 0, "b": 0}},
		{"one gives its room to the other", // of 3900 MHz
			func(a, b *structs.TaskGroup) { a.Tasks[0].Resources.CPU, b.Tasks[0].Resources.CPU = 500, 3000 },
			func(a, b *structs.TaskGroup) { a.Tasks[0].Resources.CPU, b.Tasks[0].Resources.CPU = 3000, 500 },
			[]string{"a", "b"}, map[string]int{"a": 0, "b": 0}},
		{"room for one of them",
			func(a, b *structs.TaskGroup) { a.Tasks[0].Resources.CPU, b.Tasks[0].Resources.CPU = 500, 500 },
			func(a, b *structs.TaskGroup) { a.Tasks[0].Resources.CPU, b.Tasks[0].Resources.CPU = 5000, 600 },
			[]string{"b"}, map[string]int{"a": 1, "b": 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSR6Cluster(t, 1)
			job := sr6Job(structs.JobTypeSystem, "a", "b")
			tc.before(job.TaskGroups[0], job.TaskGroups[1])
			c.register(job)
			c.evaluate(job, structs.EvalTriggerJobRegister, false)
			c.report(job, structs.AllocClientStatusRunning)
			next := sr6Change(job, func(j *structs.Job) { tc.after(j.TaskGroups[0], j.TaskGroups[1]) })
			c.register(next)
			_, eval := c.evaluate(next, structs.EvalTriggerJobRegister, false)
			must.Eq(t, tc.queued, eval.QueuedAllocations)

			var updated, live []string
			for _, a := range c.live(job)[c.nodes[0].ID] {
				live = append(live, a.TaskGroup)
				if a.Job.Version == 1 {
					updated = append(updated, a.TaskGroup)
				}
			}
			must.SliceContainsAll(t, []string{"a", "b"}, live)
			must.SliceContainsAll(t, tc.updated, updated)
			for group, queued := range tc.queued {
				if queued > 0 {
					must.MapContainsKey(t, eval.FailedTGAllocs, group)
				}
			}
			waits := 0
			for _, e := range c.CreateEvals {
				if e.Status == structs.EvalStatusBlocked {
					waits++
				}
			}
			must.Eq(t, len(eval.FailedTGAllocs), waits)
		})
	}
}

// Five nodes, max_parallel 1, and the new version has room on one of them. The four others do
// not use up the places: it is updated, whichever node comes first. When another node gets
// room, that one is updated too.
func TestSystemSched_NoRoomTakesNoPlace(t *testing.T) {
	ci.Parallel(t)
	for range 5 {
		c := newSR6Cluster(t, 5)
		big, err := c.State.NodeByID(nil, c.nodes[3].ID)
		must.NoError(t, err)
		big = big.Copy()
		big.NodeResources.Cpu.CpuShares = 8000
		must.NoError(t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), big))
		job := sr6Job(structs.JobTypeSystem, "web")
		job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
		c.register(job)
		c.evaluate(job, structs.EvalTriggerJobRegister, false)
		c.report(job, structs.AllocClientStatusRunning)
		next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = 5000 })
		c.register(next)
		_, eval := c.evaluate(next, structs.EvalTriggerJobRegister, false)
		live := c.live(job)
		must.MapLen(t, 5, live)
		for id, allocs := range live {
			want := uint64(0)
			if id == big.ID {
				want = 1
			}
			must.Eq(t, want, allocs[0].Job.Version)
		}
		// Those that were asked before it are reported, the ones after it wait for a round
		must.Eq(t, eval.QueuedAllocations["web"] > 0, eval.FailedTGAllocs["web"] != nil)
	}
}

// Each group has the limit of its own update block, or else that of the job.
func TestSystemSched_LimitOfEachGroup(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 6)
	job := sr6Job(structs.JobTypeSystem, "own", "job", "all")
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Second}
	job.TaskGroups[0].Update = &structs.UpdateStrategy{MaxParallel: 4, Stagger: 50 * time.Second}
	job.TaskGroups[2].Update = &structs.UpdateStrategy{MaxParallel: 0, Stagger: 30 * time.Second}
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	next := sr6Change(job, func(j *structs.Job) {
		for _, tg := range j.TaskGroups {
			tg.Tasks[0].Env = map[string]string{"version": "2"}
		}
	})
	c.register(next)
	plan, _ := c.evaluate(next, structs.EvalTriggerJobRegister, false)
	for group, want := range map[string]int{"own": 4, "job": 1, "all": 6} {
		_, stopped, _ := planned(c, plan, group)
		updated := 0
		for _, allocs := range c.live(job) {
			for _, a := range allocs {
				if a.TaskGroup == group && a.Job.Version == 1 {
					updated++
				}
			}
		}
		must.Eq(t, []int{want, want}, []int{stopped, updated}, must.Sprint(group))
	}
	must.Len(t, 1, c.CreateEvals)
	must.Eq(t, 30*time.Second, c.CreateEvals[0].Wait, must.Sprint("the first group that goes on"))
}
