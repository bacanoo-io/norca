// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"
	"testing"

	"github.com/hashicorp/go-version"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// refuseFirst refuses the first plan, as others took the nodes meanwhile, and applies the
// rest. When always is set it refuses each plan.
type refuseFirst struct {
	h         *Harness
	meanwhile func()
	always    bool
	plans     int
	createdAt []int // how many plans there were at each write of an evaluation
}

func (p *refuseFirst) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, State, error) {
	p.plans++
	if p.plans == 1 && p.meanwhile != nil {
		p.meanwhile()
	}
	index := p.h.NextIndex()
	if p.plans == 1 || p.always {
		snap, err := p.h.State.Snapshot()
		return &structs.PlanResult{RefreshIndex: index}, snap, err
	}
	var allocs []*structs.Allocation
	for _, list := range plan.NodeAllocation {
		allocs = append(allocs, list...)
	}
	err := p.h.State.UpsertPlanResults(structs.MsgTypeTestSetup, index, &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: plan.Job, Alloc: allocs}, EvalID: plan.EvalID})
	return &structs.PlanResult{NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation, AllocIndex: index}, nil, err
}

func (p *refuseFirst) UpdateEval(*structs.Evaluation) error { return nil }
func (p *refuseFirst) CreateEval(*structs.Evaluation) error {
	p.createdAt = append(p.createdAt, p.plans)
	return nil
}
func (p *refuseFirst) ReblockEval(*structs.Evaluation) error                 { return nil }
func (p *refuseFirst) ServersMeetMinimumVersion(*version.Version, bool) bool { return true }

// lastTry is a cluster with one node of the class "other" and many of another class, and a
// job with two groups: no node meets the constraint of "big", and "small" has room.
type lastTry struct {
	t     *testing.T
	h     *Harness
	job   *structs.Job
	nodes []*structs.Node
}

func newLastTry(t *testing.T, constraint *structs.Constraint) *lastTry {
	l := &lastTry{t: t, h: NewHarness(t), job: mock.Job()}
	for i := range 20 {
		class := "many"
		if i == 0 {
			class = "other"
		}
		l.addNode(class, "8000")
	}
	l.setQuota(0) // no limit
	must.NoError(t, l.h.State.UpsertNamespaces(l.h.NextIndex(), []*structs.Namespace{{Name: "team", Quota: "q"}}))
	l.job.Namespace, l.job.Constraints = "team", nil
	big := l.job.TaskGroups[0]
	big.Name, big.Count, big.Networks, big.Constraints = "big", 1, nil, nil
	big.Tasks[0].Resources = &structs.Resources{CPU: 3000, MemoryMB: 100}
	big.Tasks[0].Constraints = nil
	small := big.Copy()
	small.Name = "small"
	big.Constraints = []*structs.Constraint{constraint}
	l.job.TaskGroups = []*structs.TaskGroup{big, small}
	return l
}

func (l *lastTry) addNode(class, memory string) *structs.Node {
	l.t.Helper()
	n := mock.Node()
	n.NodeClass, n.Attributes["memory.totalbytes"], n.Attributes["unique.storage.bytestotal"] = class, memory, memory
	n.Attributes["rack"] = memory
	n.CSINodePlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: true, NodeInfo: &structs.CSINodeInfo{MaxVolumes: 10}}}
	must.NoError(l.t, n.ComputeClass())
	must.NoError(l.t, l.h.State.UpsertNode(structs.MsgTypeTestSetup, l.h.NextIndex(), n))
	l.nodes = append(l.nodes, n)
	return n
}

// fill takes the room of all nodes.
func (l *lastTry) fill() {
	l.t.Helper()
	filler := mock.Job()
	var allocs []*structs.Allocation
	for i, n := range l.nodes {
		allocs = append(allocs, affinityAlloc(filler, n, i, 3000))
	}
	must.NoError(l.t, l.h.State.UpsertAllocs(structs.MsgTypeTestSetup, l.h.NextIndex(), allocs))
}

func (l *lastTry) setQuota(cpu int) {
	l.t.Helper()
	must.NoError(l.t, l.h.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, l.h.NextIndex(), []*structs.QuotaSpec{{Name: "q",
		Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: cpu}}}}}))
}

// run processes an evaluation of the job, and returns it as it was written at the end.
func (l *lastTry) run(factory Factory, planner Planner, status string) *structs.Evaluation {
	l.t.Helper()
	l.h.Planner, l.h.Evals, l.h.CreateEvals = planner, nil, nil
	eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: l.job.Namespace, JobID: l.job.ID, Type: l.job.Type, Priority: l.job.Priority,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: status}
	must.NoError(l.t, l.h.State.UpsertEvals(structs.MsgTypeTestSetup, l.h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(l.t, l.h.Process(factory, eval))
	if status == structs.EvalStatusBlocked && len(l.h.Evals) == 0 {
		return nil
	}
	must.Len(l.t, 1, l.h.Evals)
	return l.h.Evals[0]
}

// waitsForWhat is all in a blocked evaluation that says what wakes it, and the failures that
// a user sees.
func waitsForWhat(eval *structs.Evaluation) map[string]any {
	reasons := map[string]any{}
	for group, metric := range eval.FailedTGAllocs {
		reasons[group] = []any{metric.ConstraintFiltered, metric.DimensionExhausted, metric.QuotaExhausted, metric.CoalescedFailures}
	}
	return map[string]any{"classes": eval.ClassEligibility, "escaped": eval.EscapedComputedClass, "short": eval.DeviceShortClasses,
		"quota": eval.QuotaLimitReached, "volumes": eval.WaitsForVolumes, "failed": reasons}
}

// TestGenericSched_BlockedByLastTry: the first plan is refused, and the next try sees another
// state. What stays blocked is written once, after the last plan, and says the same as an
// evaluation that sees only the last state.
func TestGenericSched_BlockedByLastTry(t *testing.T) {
	ci.Parallel(t)
	volume := func(l *lastTry) {
		for i := range 2 {
			must.NoError(l.t, l.h.State.UpsertCSIVolume(l.h.NextIndex(), []*structs.CSIVolume{{ID: fmt.Sprintf("data[%d]", i), Name: "data",
				Namespace: "team", PluginID: "csi", RequestedCapabilities: []*structs.CSIVolumeCapability{{
					AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}))
		}
		small := l.job.TaskGroups[1]
		small.Count = 2
		small.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data", PerAlloc: true,
			AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
	}
	claim := func(l *lastTry) {
		other := affinityAlloc(mock.Job(), l.nodes[0], 0, 100)
		other.Namespace = "team"
		must.NoError(l.t, l.h.State.UpsertAllocs(structs.MsgTypeTestSetup, l.h.NextIndex(), []*structs.Allocation{other}))
		for i := range 2 {
			must.NoError(l.t, l.h.State.CSIVolumeClaim(l.h.NextIndex(), "team", fmt.Sprintf("data[%d]", i), &structs.CSIVolumeClaim{
				AllocationID: other.ID, NodeID: other.NodeID, Mode: structs.CSIVolumeClaimWrite, State: structs.CSIVolumeClaimStateTaken,
				AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}))
		}
	}
	constraints := map[string]*structs.Constraint{
		"class":  {LTarget: "${attr.rack}", Operand: "=", RTarget: "9000"},
		"memory": {LTarget: "${attr.memory.totalbytes}", Operand: ">=", RTarget: "9000"},
		"unique": {LTarget: "${attr.unique.storage.bytestotal}", Operand: ">=", RTarget: "9000"},
	}
	for name, constraint := range constraints {
		for what, tc := range map[string]struct {
			before, meanwhile func(*lastTry)
			check             func(*testing.T, *structs.Evaluation)
		}{
			"nodes are full": {meanwhile: (*lastTry).fill},
			"quota is lowered": {meanwhile: func(l *lastTry) { l.setQuota(100) }, check: func(t *testing.T, e *structs.Evaluation) {
				must.Eq(t, "q", e.QuotaLimitReached)
			}},
			"volumes are taken": {before: volume, meanwhile: claim, check: func(t *testing.T, e *structs.Evaluation) {
				must.Eq(t, []string{"data"}, e.WaitsForVolumes)
			}},
		} {
			t.Run(name+", "+what, func(t *testing.T) {
				l := newLastTry(t, constraint)
				if tc.before != nil {
					tc.before(l)
				}
				must.NoError(t, l.h.State.UpsertJob(structs.MsgTypeTestSetup, l.h.NextIndex(), nil, l.job))
				p := &refuseFirst{h: l.h, meanwhile: func() { tc.meanwhile(l) }}
				done := l.run(NewServiceScheduler, p, structs.EvalStatusPending)
				must.Eq(t, structs.EvalStatusComplete, done.Status)
				must.Len(t, 1, l.h.CreateEvals)
				must.Eq(t, []int{p.plans}, p.createdAt)
				blocked := l.h.CreateEvals[0]
				must.Eq(t, blocked.ID, done.BlockedEval)
				must.Eq(t, structs.EvalTriggerQueuedAllocs, blocked.TriggeredBy)
				must.MapContainsKeys(t, blocked.FailedTGAllocs, []string{"big", "small"})
				must.Eq(t, blocked.FailedTGAllocs, done.FailedTGAllocs)
				must.Eq(t, map[string]int{"big": 1, "small": l.job.TaskGroups[1].Count}, done.QueuedAllocations)
				if tc.check != nil {
					tc.check(t, blocked)
				}

				l.run(NewServiceScheduler, nil, structs.EvalStatusPending)
				must.Len(t, 1, l.h.CreateEvals)
				must.Eq(t, waitsForWhat(l.h.CreateEvals[0]), waitsForWhat(blocked))
			})
		}
	}
}

// Nothing is blocked when the last try has nothing left to place, whatever the first one found.
func TestScheduler_NothingBlockedAfterLastTry(t *testing.T) {
	ci.Parallel(t)
	t.Run("service", func(t *testing.T) {
		l := newLastTry(t, &structs.Constraint{LTarget: "${attr.rack}", Operand: "=", RTarget: "9000"})
		must.NoError(t, l.h.State.UpsertJob(structs.MsgTypeTestSetup, l.h.NextIndex(), nil, l.job))
		for _, status := range []string{structs.EvalStatusPending, structs.EvalStatusBlocked} {
			if status == structs.EvalStatusBlocked { // once more with another job
				l.job = l.job.Copy()
				l.job.ID = "another"
				l.job.TaskGroups[0].Constraints[0].RTarget = "10000"
				must.NoError(t, l.h.State.UpsertJob(structs.MsgTypeTestSetup, l.h.NextIndex(), nil, l.job))
			}
			memory := l.job.TaskGroups[0].Constraints[0].RTarget
			done := l.run(NewServiceScheduler, &refuseFirst{h: l.h, meanwhile: func() { l.addNode("new", memory) }}, status)
			must.NotNil(t, done)
			must.Eq(t, structs.EvalStatusComplete, done.Status)
			must.SliceEmpty(t, l.h.CreateEvals)
			must.Eq(t, "", done.BlockedEval)
			must.MapEmpty(t, done.FailedTGAllocs)
			must.Eq(t, map[string]int{"big": 0, "small": 0}, done.QueuedAllocations)
		}
	})
	t.Run("system", func(t *testing.T) {
		l := newLastTry(t, &structs.Constraint{LTarget: "${attr.rack}", Operand: "is_set"})
		l.job = mock.SystemJob()
		l.job.Priority = 50 // it preempts nothing
		l.job.TaskGroups[0].Networks = nil
		l.job.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: 3000, MemoryMB: 100}
		must.NoError(t, l.h.State.UpsertJob(structs.MsgTypeTestSetup, l.h.NextIndex(), nil, l.job))
		filler := affinityAlloc(mock.Job(), l.nodes[0], 0, 3000)
		must.NoError(t, l.h.State.UpsertAllocs(structs.MsgTypeTestSetup, l.h.NextIndex(), []*structs.Allocation{filler}))
		done := l.run(NewSystemScheduler, &refuseFirst{h: l.h, meanwhile: func() {
			ended := filler.Copy()
			ended.ClientStatus = structs.AllocClientStatusComplete
			must.NoError(t, l.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, l.h.NextIndex(), []*structs.Allocation{ended}))
		}}, structs.EvalStatusPending)
		must.SliceEmpty(t, l.h.CreateEvals)
		must.Eq(t, "", done.BlockedEval)
	})
}

// A system job waits for the node that the last try found full, in one evaluation.
func TestSystemSched_BlockedByLastTry(t *testing.T) {
	ci.Parallel(t)
	for name, always := range map[string]bool{"accepted": false, "out of tries": true} {
		t.Run(name, func(t *testing.T) {
			l := newLastTry(t, &structs.Constraint{LTarget: "${attr.rack}", Operand: "is_set"})
			l.job = mock.SystemJob()
			l.job.Priority = 50 // it preempts nothing
			l.job.TaskGroups[0].Networks = nil
			l.job.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: 3000, MemoryMB: 100}
			must.NoError(t, l.h.State.UpsertJob(structs.MsgTypeTestSetup, l.h.NextIndex(), nil, l.job))
			full := func(n *structs.Node) *structs.Allocation {
				a := affinityAlloc(mock.Job(), n, 0, 3000)
				must.NoError(t, l.h.State.UpsertAllocs(structs.MsgTypeTestSetup, l.h.NextIndex(), []*structs.Allocation{a}))
				return a
			}
			first := full(l.nodes[0])
			p := &refuseFirst{h: l.h, always: always, meanwhile: func() {
				ended := first.Copy()
				ended.ClientStatus = structs.AllocClientStatusComplete
				must.NoError(t, l.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, l.h.NextIndex(), []*structs.Allocation{ended}))
				full(l.nodes[1])
			}}
			done := l.run(NewSystemScheduler, p, structs.EvalStatusPending)
			blocked := slices.DeleteFunc(slices.Clone(l.h.CreateEvals), func(e *structs.Evaluation) bool { return e.Status != structs.EvalStatusBlocked })
			must.Len(t, 1, blocked)
			must.Eq(t, blocked[0].ID, done.BlockedEval)
			must.Eq(t, l.nodes[1].ID, blocked[0].NodeID)
			if always {
				must.Eq(t, structs.EvalTriggerMaxPlans, blocked[0].TriggeredBy)
				must.MapEmpty(t, blocked[0].ClassEligibility)
			} else {
				must.Eq(t, structs.EvalTriggerQueuedAllocs, blocked[0].TriggeredBy)
				must.MapNotEmpty(t, blocked[0].ClassEligibility)
			}
			must.Eq(t, p.plans, p.createdAt[len(p.createdAt)-1])
		})
	}
}

// When the tries run out, the last plan was refused too: what it placed can go to any node,
// also to one of a class that the last try did not look at.
func TestGenericSched_OutOfTriesWaitsForAll(t *testing.T) {
	ci.Parallel(t)
	for _, target := range []string{"${attr.rack}", "${attr.memory.totalbytes}"} {
		t.Run(target, func(t *testing.T) {
			l := newLastTry(t, &structs.Constraint{LTarget: target, Operand: "=", RTarget: "9000"})
			must.NoError(t, l.h.State.UpsertJob(structs.MsgTypeTestSetup, l.h.NextIndex(), nil, l.job))
			done := l.run(NewServiceScheduler, &refuseFirst{h: l.h, always: true}, structs.EvalStatusPending)
			must.Eq(t, structs.EvalStatusFailed, done.Status)
			must.Len(t, 1, l.h.CreateEvals)
			blocked := l.h.CreateEvals[0]
			must.Eq(t, blocked.ID, done.BlockedEval)
			must.Eq(t, structs.EvalTriggerMaxPlans, blocked.TriggeredBy)
			must.MapEmpty(t, blocked.ClassEligibility)
			must.SliceEmpty(t, blocked.DeviceShortClasses)
			must.MapContainsKey(t, blocked.FailedTGAllocs, "big")
		})
	}
}
