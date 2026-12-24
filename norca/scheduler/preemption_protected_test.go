// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// protectedCluster is one node with 4 cores and 2 GPUs, whose scheduler may preempt for each
// type of job.
type protectedCluster struct {
	t *testing.T
	h *Harness
}

func newProtectedCluster(t *testing.T) *protectedCluster {
	c := &protectedCluster{t: t, h: NewHarness(t)}
	c.h.OptimizePlan(true)
	node := gpuNode(2)
	node.NodeResources.Cpu.TotalCpuCores = 4
	node.NodeResources.Cpu.ReservableCpuCores = []uint16{0, 1, 2, 3}
	must.NoError(t, node.ComputeClass())
	must.NoError(t, c.h.State.UpsertNode(structs.MsgTypeTestSetup, c.h.NextIndex(), node))
	must.NoError(t, c.h.State.SchedulerSetConfig(c.h.NextIndex(), &structs.SchedulerConfiguration{PreemptionConfig: structs.PreemptionConfig{
		SystemSchedulerEnabled: true, SysBatchSchedulerEnabled: true, BatchSchedulerEnabled: true, ServiceSchedulerEnabled: true}}))
	return c
}

// protectedJob is a job with one allocation that takes little but what the change adds.
func protectedJob(jobType string, priority int, change func(*structs.TaskGroup)) *structs.Job {
	job := mock.Job()
	job.Type, job.Priority, job.Constraints = jobType, priority, nil
	job.Update = structs.UpdateStrategy{}
	tg := job.TaskGroups[0]
	tg.Count, tg.Networks, tg.Update, tg.Migrate, tg.Constraints, tg.Services = 1, nil, nil, nil, nil, nil
	if jobType != structs.JobTypeService {
		tg.ReschedulePolicy = nil
	}
	tg.Tasks[0].Services, tg.Tasks[0].Resources = nil, &structs.Resources{CPU: 100, MemoryMB: 100}
	change(tg)
	return job
}

// run registers the job, evaluates it, and returns its evaluation and live allocations.
func (c *protectedCluster) run(job *structs.Job) (*structs.Evaluation, []*structs.Allocation) {
	c.t.Helper()
	must.NoError(c.t, c.h.State.UpsertJob(structs.MsgTypeTestSetup, c.h.NextIndex(), nil, job))
	eval := &structs.Evaluation{Namespace: job.Namespace, ID: uuid.Generate(), Priority: job.Priority, Type: job.Type,
		TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
	must.NoError(c.t, c.h.State.UpsertEvals(structs.MsgTypeTestSetup, c.h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(c.t, c.h.Process(BuiltinSchedulers[job.Type], eval))
	return c.h.Evals[len(c.h.Evals)-1], c.live(job)
}

func (c *protectedCluster) live(job *structs.Job) (live []*structs.Allocation) {
	c.t.Helper()
	allocs, err := c.h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(c.t, err)
	for _, alloc := range allocs {
		if !alloc.TerminalStatus() {
			live = append(live, alloc)
		}
	}
	return live
}

// An allocation of a group with preemptible = false stays, whatever a job of a higher priority
// needs of its node, and the evaluation tells that such allocations hold the room.
func TestPreemption_Protected(t *testing.T) {
	ci.Parallel(t)
	resources := func(change func(*structs.Resources)) func(*structs.TaskGroup) {
		return func(tg *structs.TaskGroup) { change(tg.Tasks[0].Resources) }
	}
	port := structs.Port{Label: "http", Value: 8080, HostNetwork: "default"}
	asks := map[string]func(*structs.TaskGroup){
		"cpu":    resources(func(r *structs.Resources) { r.CPU = 2500 }),
		"memory": resources(func(r *structs.Resources) { r.MemoryMB = 5000 }),
		"disk":   func(tg *structs.TaskGroup) { tg.EphemeralDisk.SizeMB = 60 * 1024 },
		"cores":  resources(func(r *structs.Resources) { r.CPU, r.Cores = 0, 3 }),
		"device": resources(func(r *structs.Resources) { r.Devices = structs.ResourceDevices{{Name: "gpu", Count: 2}} }),
		"port of the group": func(tg *structs.TaskGroup) {
			tg.Networks = structs.Networks{{Mode: "host", ReservedPorts: []structs.Port{port}}}
		},
		"port of a task": resources(func(r *structs.Resources) { r.Networks = structs.Networks{{ReservedPorts: []structs.Port{port}}} }),
	}
	types := []string{structs.JobTypeService, structs.JobTypeBatch, structs.JobTypeSystem, structs.JobTypeSysBatch}
	for what, ask := range asks {
		for _, victim := range types {
			for _, asks := range types {
				t.Run(fmt.Sprintf("%s of a %s job for a %s job", what, victim, asks), func(t *testing.T) {
					ci.Parallel(t)
					for _, preemptible := range []*bool{nil, pointer.Of(true), pointer.Of(false)} {
						c := newProtectedCluster(t)
						low, high := protectedJob(victim, 20, ask), protectedJob(asks, 80, ask)
						low.TaskGroups[0].Preemptible = preemptible
						_, runs := c.run(low)
						must.Len(t, 1, runs)
						eval, placed := c.run(high)
						if preemptible == nil || *preemptible {
							must.Len(t, 1, placed)
							must.SliceEmpty(t, c.live(low))
							continue
						}
						must.SliceEmpty(t, placed)
						must.Len(t, 1, c.live(low))
						must.Eq(t, 1, eval.FailedTGAllocs["web"].NodesHeld)
						must.Eq(t, 1, eval.FailedTGAllocs["web"].NodesExhausted)
					}
				})
			}
		}
	}
}

// Only what is not protected goes, and the node is not said to be held when the room would
// not be enough without the protection either, or when the priorities are too close.
func TestPreemption_ProtectedBesideOthers(t *testing.T) {
	ci.Parallel(t)
	cpu := func(mhz int) func(*structs.TaskGroup) {
		return func(tg *structs.TaskGroup) { tg.Tasks[0].Resources.CPU = mhz }
	}
	for name, tc := range map[string]struct {
		priority, other, protected, ask int // MHz of the 3900
		placed                          bool
		held                            int
	}{
		"the other is enough":           {priority: 20, other: 1800, protected: 1800, ask: 2000, placed: true},
		"both are needed":               {priority: 20, other: 1800, protected: 1800, ask: 3000, held: 1},
		"more than the node has":        {priority: 20, other: 1800, protected: 1800, ask: 4500},
		"the priority protects it also": {priority: 75, other: 1800, protected: 1800, ask: 3000},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			c := newProtectedCluster(t)
			other, protected := protectedJob(structs.JobTypeBatch, 20, cpu(tc.other)), protectedJob(structs.JobTypeBatch, tc.priority, cpu(tc.protected))
			protected.TaskGroups[0].Preemptible = pointer.Of(false)
			c.run(other)
			c.run(protected)
			eval, placed := c.run(protectedJob(structs.JobTypeService, 80, cpu(tc.ask)))
			must.Eq(t, tc.placed, len(placed) == 1)
			must.Eq(t, tc.placed, len(c.live(other)) == 0)
			must.Len(t, 1, c.live(protected))
			if !tc.placed {
				must.Eq(t, tc.held, eval.FailedTGAllocs["web"].NodesHeld)
			}
		})
	}
}

// One that the servers have stopped gives its room back in any case.
func TestPreemption_ProtectedAndStopped(t *testing.T) {
	ci.Parallel(t)
	node := gpuNode(1)
	alloc := gpuAlloc(node, 20, "gpu-0")
	alloc.Job.TaskGroups[0].Preemptible = pointer.Of(false)
	must.False(t, alloc.IsPreemptible())
	alloc.DesiredStatus = structs.AllocDesiredStatusStop
	must.True(t, alloc.IsPreemptible())
}

// A change of the setting restarts nothing, and counts at once.
func TestPreemption_ProtectionEndsInPlace(t *testing.T) {
	ci.Parallel(t)
	c := newProtectedCluster(t)
	cpu := func(tg *structs.TaskGroup) { tg.Tasks[0].Resources.CPU = 2500 }
	low := protectedJob(structs.JobTypeService, 20, cpu)
	low.TaskGroups[0].Preemptible = pointer.Of(false)
	_, before := c.run(low)
	next := low.Copy()
	next.TaskGroups[0].Preemptible = pointer.Of(true)
	_, after := c.run(next)
	must.Len(t, 1, after)
	must.Eq(t, before[0].ID, after[0].ID)
	_, placed := c.run(protectedJob(structs.JobTypeService, 80, cpu))
	must.Len(t, 1, placed)
}
