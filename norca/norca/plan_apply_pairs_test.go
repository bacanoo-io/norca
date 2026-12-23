// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"maps"
	"math/rand"
	"os"
	"slices"
	"testing"
	"time"

	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-version"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// skipSR7b skips a test that shows an open finding of the scheduler review.
// NORCA_REVIEW_RED=1 runs it, to see it fail.
func skipSR7b(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding " + finding)
	}
}

// pairWorld is a state in which the plans of evaluations that ran on the same
// snapshot reach the plan applier one after the other.
type pairWorld struct {
	t     *testing.T
	state *state.StateStore
	index uint64
	node  *structs.Node
}

// newPairWorld returns a state with one node: 4000 MHz, 8000 MB, 50000 MB of
// disk, the cores 0-3, one GPU, one host volume, a CSI plugin that takes one
// volume, and a second address with the host network "public".
func newPairWorld(t *testing.T) *pairWorld {
	w := &pairWorld{t: t, state: testStateStore(t), index: 100}
	w.node = w.addNode("n1")
	return w
}

func (w *pairWorld) addNode(name string) *structs.Node {
	n := simtest.NodeSpec{Name: name, DC: "dc1", Pool: structs.NodePoolDefault, CPU: 4000, MemoryMB: 8000, DiskMB: 50000, Cores: 4,
		Meta:    map[string]string{"rack": "r1"},
		Devices: []simtest.DeviceSpec{{Vendor: "v", Type: "gpu", Name: "m", Count: 1}},
	}.Build()
	n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{"disk": {Name: "disk", Path: "/disk"}}
	n.CSINodePlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: true,
		NodeInfo: &structs.CSINodeInfo{ID: name, MaxVolumes: 1, SupportsSingleNodeMultiWriter: true}}}
	n.NodeResources.NodeNetworks = append(n.NodeResources.NodeNetworks, &structs.NodeNetworkResource{
		Mode: "host", Device: "eth1",
		Addresses: []structs.NodeNetworkAddress{{Alias: "public", Address: "10.1.0.1", Family: structs.NodeNetworkAF_IPv4}},
	})
	must.NoError(w.t, n.ComputeClass())
	must.NoError(w.t, w.state.UpsertNode(structs.MsgTypeTestSetup, w.next(), n))
	return n
}

func (w *pairWorld) next() uint64 { w.index++; return w.index }

// job registers a batch job with one group of one allocation: 500 MHz, 256 MB
// and 150 MB of disk.
func (w *pairWorld) job(id string, change func(*structs.Job)) *structs.Job {
	job := mock.BatchJob()
	job.ID, job.Name = id, id
	tg := job.TaskGroups[0]
	tg.Name, tg.Count, tg.Networks, tg.Services = "g", 1, nil, nil
	tg.Tasks[0].Driver = "exec"
	tg.Tasks[0].Config = map[string]any{"command": "/bin/date"}
	tg.Tasks[0].Services = nil
	tg.Tasks[0].Resources = &structs.Resources{CPU: 500, MemoryMB: 256}
	tg.EphemeralDisk = &structs.EphemeralDisk{SizeMB: 150}
	if change != nil {
		change(job)
	}
	job.Canonicalize()
	must.NoError(w.t, job.Validate(), must.Sprint("the validation accepts the job"))
	must.NoError(w.t, w.state.UpsertJob(structs.MsgTypeTestSetup, w.next(), nil, job))
	stored, err := w.state.JobByID(nil, job.Namespace, job.ID)
	must.NoError(w.t, err)
	return stored
}

func (w *pairWorld) snapshot() *state.StateSnapshot {
	snap, err := w.state.Snapshot()
	must.NoError(w.t, err)
	return snap
}

// pairPlanner keeps the plan of a scheduler and answers that all of it was
// applied, so the scheduler ends after one attempt.
type pairPlanner struct{ plan *structs.Plan }

func (p *pairPlanner) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, scheduler.State, error) {
	p.plan = plan
	return &structs.PlanResult{NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation,
		NodePreemptions: plan.NodePreemptions, Deployment: plan.Deployment, DeploymentUpdates: plan.DeploymentUpdates}, nil, nil
}
func (p *pairPlanner) UpdateEval(*structs.Evaluation) error                      { return nil }
func (p *pairPlanner) CreateEval(*structs.Evaluation) error                      { return nil }
func (p *pairPlanner) ReblockEval(*structs.Evaluation) error                     { return nil }
func (p *pairPlanner) ServersMeetMinimumVersion(_ *version.Version, _ bool) bool { return true }

// eval stores a pending evaluation of the job.
func (w *pairWorld) eval(job *structs.Job) *structs.Evaluation {
	eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type,
		TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
	must.NoError(w.t, w.state.UpsertEvals(structs.MsgTypeTestSetup, w.next(), []*structs.Evaluation{eval}))
	return eval
}

// plan runs the real scheduler for the evaluation on the snapshot; nil when it
// makes no plan.
func (w *pairWorld) plan(snap *state.StateSnapshot, eval *structs.Evaluation) *structs.Plan {
	p := &pairPlanner{}
	events := make(chan interface{}, 100)
	sched, err := scheduler.NewScheduler(eval.Type, log.NewNullLogger(), events, snap, p)
	must.NoError(w.t, err)
	must.NoError(w.t, sched.Process(eval))
	return p.plan
}

// apply does what the leader does with a plan and returns how many of its
// allocations are applied.
func (w *pairWorld) apply(plan *structs.Plan) int {
	applier := newSimApplier()
	defer applier.Close()
	result, err := applier.Evaluate(w.snapshot(), plan)
	must.NoError(w.t, err)
	placed := 0
	for _, allocs := range result.NodeAllocation {
		placed += len(allocs)
	}
	if !result.IsNoOp() {
		must.NoError(w.t, w.state.UpsertPlanResults(structs.MsgTypeTestSetup, w.next(), applier.Request(plan, result, time.Now())))
	}
	return placed
}

func (w *pairWorld) volume(id string, mode structs.CSIVolumeAccessMode) {
	vol := structs.NewCSIVolume(id, w.next())
	vol.PluginID, vol.Namespace, vol.Schedulable = "csi", structs.DefaultNamespace, true
	vol.RequestedCapabilities = []*structs.CSIVolumeCapability{{AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
	must.NoError(w.t, w.state.UpsertCSIVolume(w.next(), []*structs.CSIVolume{vol}))
}

func csiRequest(source string, mode structs.CSIVolumeAccessMode) map[string]*structs.VolumeRequest {
	return map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: source,
		AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
}

// TestPlanApply_TwoPlansOfOneSnapshot takes each check of the scheduler that
// depends on the allocations of other jobs. Two jobs are evaluated on the same
// snapshot. Each alone may be placed, both together may not, so the applier has
// to refuse the second plan. The control: on the state with the first
// allocation, the scheduler itself does not place the second job.
//
// distinct_hosts and distinct_property are not here: they count allocations of
// one job, and the broker gives out one evaluation of a job at a time.
func TestPlanApply_TwoPlansOfOneSnapshot(t *testing.T) {
	ci.Parallel(t)

	resources := func(change func(*structs.Resources)) func(*structs.Job) {
		return func(j *structs.Job) { change(j.TaskGroups[0].Tasks[0].Resources) }
	}
	network := func(n *structs.NetworkResource) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].Networks = structs.Networks{n.Copy()} }
	}
	writer, multi := structs.CSIVolumeAccessModeMultiNodeSingleWriter, structs.CSIVolumeAccessModeSingleNodeMultiWriter

	cases := []struct {
		name    string
		finding string // open finding: the applier does not repeat the check
		// blind: the scheduler does not see the first allocation either until its
		// client has claimed the volume
		blind bool
		setup func(*pairWorld)
		a, b  func(*structs.Job)
	}{
		// 2500 + 2500 of 4000 MHz
		{name: "cpu", a: resources(func(r *structs.Resources) { r.CPU = 2500 })},
		// 5000 + 5000 of 8000 MB
		{name: "memory", a: resources(func(r *structs.Resources) { r.MemoryMB = 5000 })},
		// 30000 + 30000 of 50000 MB
		{name: "disk", a: func(j *structs.Job) { j.TaskGroups[0].EphemeralDisk.SizeMB = 30000 }},
		// 3 + 3 of 4 cores
		{name: "cores", a: resources(func(r *structs.Resources) { r.CPU, r.Cores = 0, 3 })},
		{name: "device", a: resources(func(r *structs.Resources) {
			r.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}}
		})},
		{name: "static port", a: network(&structs.NetworkResource{Mode: "host",
			ReservedPorts: []structs.Port{{Label: "p", Value: 8080}}})},
		{name: "static port of a host network", a: network(&structs.NetworkResource{Mode: "host",
			ReservedPorts: []structs.Port{{Label: "p", Value: 8080, HostNetwork: "public"}}})},
		{name: "quota", setup: func(w *pairWorld) {
			q := &structs.QuotaSpec{Name: "one", Limits: []*structs.QuotaLimit{{Region: "global", Allocations: pointer.Of(1)}}}
			q.Canonicalize()
			q.SetHash()
			must.NoError(w.t, w.state.UpsertQuotaSpecs(structs.MsgTypeTestSetup, w.next(), []*structs.QuotaSpec{q}))
			must.NoError(w.t, w.state.UpsertNamespaces(w.next(), []*structs.Namespace{{Name: "small", Quota: "one"}}))
		}, a: func(j *structs.Job) { j.Namespace = "small" }},
		{name: "separate", a: func(j *structs.Job) { j.Meta = map[string]string{"app": "x"} },
			b: func(j *structs.Job) {
				j.TaskGroups[0].Separate = []*structs.AllocAffinity{{
					Selector: map[string]string{"app": "x"}, Scope: "${node.unique.id}", Required: true}}
			}},
		// One writer for all nodes
		{name: "CSI writer", finding: "SR7-105", blind: true,
			setup: func(w *pairWorld) { w.volume("vol", writer) },
			a:     func(j *structs.Job) { j.TaskGroups[0].Volumes = csiRequest("vol", writer) }},
		// The plugin of the node takes one volume, and these are two
		{name: "CSI volumes of a node", finding: "SR7-105", blind: true,
			setup: func(w *pairWorld) { w.volume("vol", multi); w.volume("vol2", multi) },
			a:     func(j *structs.Job) { j.TaskGroups[0].Volumes = csiRequest("vol", multi) },
			b:     func(j *structs.Job) { j.TaskGroups[0].Volumes = csiRequest("vol2", multi) }},
		// All allocations of the volume must be on one node: the second job may not
		// run on the first node, for its rack, and takes the second
		{name: "CSI volume of one node", finding: "SR7-105", blind: true,
			setup: func(w *pairWorld) {
				w.volume("vol", multi)
				n := w.addNode("n2").Copy()
				n.Meta["rack"] = "r2"
				must.NoError(w.t, n.ComputeClass())
				must.NoError(w.t, w.state.UpsertNode(structs.MsgTypeTestSetup, w.next(), n))
			},
			a: func(j *structs.Job) {
				j.TaskGroups[0].Volumes = csiRequest("vol", multi)
				j.Constraints = []*structs.Constraint{{LTarget: "${meta.rack}", RTarget: "r1", Operand: "="}}
			},
			b: func(j *structs.Job) {
				j.TaskGroups[0].Volumes = csiRequest("vol", multi)
				j.Constraints = []*structs.Constraint{{LTarget: "${meta.rack}", RTarget: "r2", Operand: "="}}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			if tc.finding != "" {
				skipSR7b(t, tc.finding)
			}
			w := newPairWorld(t)
			if tc.setup != nil {
				tc.setup(w)
			}
			if tc.b == nil {
				tc.b = tc.a
			}
			evalA, evalB := w.eval(w.job("a", tc.a)), w.eval(w.job("b", tc.b))
			snap := w.snapshot()
			planA, planB := w.plan(snap, evalA), w.plan(snap, evalB)
			must.NotNil(t, planA, must.Sprint("a alone is placed"))
			must.NotNil(t, planB, must.Sprint("b alone is placed"))

			must.Eq(t, 1, w.apply(planA))
			if !tc.blind {
				must.Nil(t, w.plan(w.snapshot(), evalB), must.Sprint("the scheduler does not place b beside a"))
			}
			must.Eq(t, 0, w.apply(planB), must.Sprint("the plan of b was applied beside that of a"))
		})
	}
}

// TestPlanApply_ColocatePartnerStopped: b must run beside x. The plan that stops
// x and the plan that places b come from the same snapshot.
func TestPlanApply_ColocatePartnerStopped(t *testing.T) {
	ci.Parallel(t)
	w := newPairWorld(t)
	x := w.job("x", func(j *structs.Job) { j.Meta = map[string]string{"app": "x"} })
	must.Eq(t, 1, w.apply(w.plan(w.snapshot(), w.eval(x))))
	b := w.job("b", func(j *structs.Job) {
		j.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
			Selector: map[string]string{"app": "x"}, Scope: "${node.unique.id}", Required: true}}
	})
	stopped := x.Copy()
	stopped.Stop = true
	must.NoError(t, w.state.UpsertJob(structs.MsgTypeTestSetup, w.next(), nil, stopped))

	evalX, evalB := w.eval(stopped), w.eval(b)
	snap := w.snapshot()
	planX, planB := w.plan(snap, evalX), w.plan(snap, evalB)
	must.NotNil(t, planX)
	must.NotNil(t, planB)
	w.apply(planX)
	must.Eq(t, 0, w.apply(planB))
}

// TestPlanApply_NodeChangedSinceTheSnapshot takes each check of the scheduler
// that depends on the node only. The node changes after the snapshot of the
// plan. The control: the scheduler does not place the job on the changed node.
func TestPlanApply_NodeChangedSinceTheSnapshot(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		finding string
		job     func(*structs.Job)
		change  func(*structs.Node)
	}{
		{name: "down", change: func(n *structs.Node) { n.Status = structs.NodeStatusDown }},
		// A drain makes the node ineligible too
		{name: "ineligible", change: func(n *structs.Node) { n.SchedulingEligibility = structs.NodeSchedulingIneligible }},
		{name: "smaller", change: func(n *structs.Node) { n.NodeResources.Cpu.CpuShares = 400 }},
		{name: "device unhealthy",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}}
			},
			change: func(n *structs.Node) { n.NodeResources.Devices[0].Instances[0].Healthy = false }},
		{name: "driver unhealthy", finding: "SR7-106", change: func(n *structs.Node) { n.Drivers["exec"].Healthy = false }},
		{name: "host volume gone", finding: "SR7-106",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"d": {Name: "d", Type: structs.VolumeTypeHost, Source: "disk"}}
			},
			change: func(n *structs.Node) { n.HostVolumes = nil }},
		{name: "host network gone", finding: "SR7-106",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Networks = structs.Networks{{Mode: "host",
					ReservedPorts: []structs.Port{{Label: "p", Value: 8080, HostNetwork: "public"}}}}
			},
			change: func(n *structs.Node) { n.NodeResources.NodeNetworks = n.NodeResources.NodeNetworks[:1] }},
		{name: "constraint", finding: "SR7-106",
			job: func(j *structs.Job) {
				j.Constraints = []*structs.Constraint{{LTarget: "${meta.rack}", RTarget: "r1", Operand: "="}}
			},
			change: func(n *structs.Node) { n.Meta["rack"] = "r2" }},
		{name: "node pool", finding: "SR7-106", change: func(n *structs.Node) { n.NodePool = "other" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			if tc.finding != "" {
				skipSR7b(t, tc.finding)
			}
			w := newPairWorld(t)
			eval := w.eval(w.job("a", tc.job))
			plan := w.plan(w.snapshot(), eval)
			must.NotNil(t, plan)

			node := w.node.Copy()
			tc.change(node)
			must.NoError(t, node.ComputeClass())
			// The registration of a node keeps the eligibility of the stored one
			eligibility := node.SchedulingEligibility
			must.NoError(t, w.state.UpsertNode(structs.MsgTypeTestSetup, w.next(), node))
			must.NoError(t, w.state.UpdateNodeEligibility(structs.MsgTypeTestSetup, w.next(), node.ID, eligibility, 0, nil, false))
			must.Nil(t, w.plan(w.snapshot(), eval), must.Sprint("the scheduler does not place on the changed node"))
			must.Eq(t, 0, w.apply(plan), must.Sprint("the plan was applied to the changed node"))
		})
	}
}

// TestPlanApply_UpdateOfAnEvictedAllocation: an allocation is evicted for
// another job after the snapshot of a plan that updates it in place. The plan
// must not make it run again.
func TestPlanApply_UpdateOfAnEvictedAllocation(t *testing.T) {
	ci.Parallel(t)
	skipSR7b(t, "SR7-107")
	w := newPairWorld(t)
	low := w.job("low", nil)
	must.Eq(t, 1, w.apply(w.plan(w.snapshot(), w.eval(low))))
	allocs, err := w.state.AllocsByJob(nil, low.Namespace, low.ID, true)
	must.NoError(t, err)
	must.Len(t, 1, allocs)
	old := allocs[0]

	// A new priority is an update in place
	updated := w.job("low", func(j *structs.Job) { j.Priority = 60 })
	plan := w.plan(w.snapshot(), w.eval(updated))
	must.NotNil(t, plan)
	ids := []string{}
	for _, list := range maps.All(plan.NodeAllocation) {
		for _, a := range list {
			ids = append(ids, a.ID)
		}
	}
	must.True(t, slices.Contains(ids, old.ID), must.Sprint("the plan updates the allocation in place"))

	evicted := old.Copy()
	evicted.DesiredStatus = structs.AllocDesiredStatusEvict
	evicted.PreemptedByAllocation = uuid.Generate()
	must.NoError(t, w.state.UpsertAllocs(structs.MsgTypeTestSetup, w.next(), []*structs.Allocation{evicted}))

	w.apply(plan)
	now, err := w.state.AllocByID(nil, old.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocDesiredStatusEvict, now.DesiredStatus)
}

// TestPlanApply_ParallelPlans_Properties: six random jobs are evaluated on one
// snapshot and their plans applied in turn. The first plan is applied whole. At
// the end no node is over its resources and no port, core or device is used
// twice. After each plan the snapshot on which the applier writes the result
// before Raft has it holds the same allocations as the state.
func TestPlanApply_ParallelPlans_Properties(t *testing.T) {
	ci.Parallel(t)
	refused := 0
	for seed := range int64(150) {
		rng := rand.New(rand.NewSource(seed))
		w := newPairWorld(t)
		w.addNode("n2")
		w.addNode("n3")
		var evals []*structs.Evaluation
		for i := range 6 {
			evals = append(evals, w.eval(w.job(fmt.Sprintf("job-%d", i), func(j *structs.Job) {
				tg := j.TaskGroups[0]
				tg.Count = 1 + rng.Intn(3)
				r := tg.Tasks[0].Resources
				r.CPU, r.MemoryMB = 100+rng.Intn(1500), 100+rng.Intn(3000)
				if rng.Intn(3) == 0 {
					r.CPU, r.Cores = 0, 1+rng.Intn(3)
				}
				if rng.Intn(4) == 0 {
					r.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}}
				}
				if rng.Intn(3) == 0 {
					tg.Networks = structs.Networks{{Mode: "host",
						ReservedPorts: []structs.Port{{Label: "p", Value: 8080 + rng.Intn(2)}},
						DynamicPorts:  []structs.Port{{Label: "d"}}}}
				}
			})))
		}
		snap := w.snapshot()
		applier := newSimApplier()
		first := true
		for _, eval := range evals {
			plan := w.plan(snap, eval)
			if plan == nil || len(plan.NodeAllocation) == 0 {
				continue
			}
			optimistic := w.snapshot()
			result, err := applier.Evaluate(optimistic, plan)
			must.NoError(t, err)
			if first {
				must.SliceEmpty(t, result.RejectedNodes, must.Sprintf("seed %d: the first plan is refused in part", seed))
				first = false
			}
			refused += len(result.RejectedNodes)
			if result.IsNoOp() {
				continue
			}
			index, now := w.next(), time.Now()
			must.NoError(t, w.state.UpsertPlanResults(structs.MsgTypeTestSetup, index, applier.Request(plan, result, now)))
			must.NoError(t, optimistic.UpsertPlanResults(structs.MsgTypeTestSetup, index, applier.Request(plan, result, now)))
			must.Eq(t, w.allocs(w.snapshot()), w.allocs(optimistic), must.Sprintf("seed %d", seed))
		}
		applier.Close()

		c, err := simtest.Load(w.state)
		must.NoError(t, err)
		must.SliceNotEmpty(t, c.Allocs)
		must.SliceEmpty(t, check.Overcommit(c), must.Sprintf("seed %d", seed))
	}
	// Without a conflict the test says nothing
	must.Greater(t, 100, refused)
	t.Logf("%d nodes of plans refused", refused)
}

// allocs returns what the allocations of a state use, by ID.
func (w *pairWorld) allocs(snap *state.StateSnapshot) map[string]string {
	out := map[string]string{}
	iter, err := snap.Allocs(nil, state.SortDefault)
	must.NoError(w.t, err)
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		a := raw.(*structs.Allocation)
		out[a.ID] = fmt.Sprintf("%s %s %s %s %v %v", a.JobID, a.NodeID, a.DesiredStatus, a.ClientStatus,
			a.AllocatedResources.Comparable().Flattened.Cpu, a.AllocatedResources.Shared.Ports)
	}
	return out
}
