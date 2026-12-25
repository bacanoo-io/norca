// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Work that must not start twice (interrupted = "fail") gets a new version with the same tasks
// where it runs, whatever became of its node. The scheduler does not ask for room, and the plan
// applier takes the plan: the allocation keeps its ports, cores, device and volumes.
func TestPlanApply_HeldWorkTakesNewVersion(t *testing.T) {
	ci.Parallel(t)
	writer := structs.CSIVolumeAccessModeMultiNodeSingleWriter
	node := func(change func(*structs.Node)) func(*pairWorld, *structs.Allocation) {
		return func(w *pairWorld, _ *structs.Allocation) {
			n := w.node.Copy()
			change(n)
			must.NoError(w.t, n.ComputeClass())
			must.NoError(w.t, w.state.UpsertNode(structs.MsgTypeTestSetup, w.next(), n))
		}
	}
	cases := map[string]func(*pairWorld, *structs.Allocation){
		"nothing changed": func(*pairWorld, *structs.Allocation) {},
		"full": func(w *pairWorld, _ *structs.Allocation) {
			rest := w.job("rest", func(j *structs.Job) {
				j.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: 2000, MemoryMB: 8000 - 256}
			})
			must.Eq(w.t, 1, w.apply(w.plan(w.snapshot(), w.eval(rest))))
			more := w.job("more", func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = 1 })
			must.Nil(w.t, w.plan(w.snapshot(), w.eval(more)), must.Sprint("nothing else fits"))
		},
		"the allocation before stops": func(w *pairWorld, alloc *structs.Allocation) {
			before := alloc.Copy()
			before.ID, before.DesiredStatus = uuid.Generate(), structs.AllocDesiredStatusStop
			before.NextAllocation = alloc.ID
			must.NoError(w.t, w.state.UpsertAllocs(structs.MsgTypeTestSetup, w.next(), []*structs.Allocation{before}))
		},
		"smaller than what runs": node(func(n *structs.Node) { n.NodeResources.Cpu.CpuShares, n.NodeResources.Memory.MemoryMB = 100, 100 }),
		"ineligible":             node(func(n *structs.Node) { n.SchedulingEligibility = structs.NodeSchedulingIneligible }),
		"draining": node(func(n *structs.Node) {
			n.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}
			n.SchedulingEligibility = structs.NodeSchedulingIneligible
		}),
		"without the device":  node(func(n *structs.Node) { n.NodeResources.Devices = nil }),
		"without the volumes": node(func(n *structs.Node) { n.HostVolumes, n.CSINodePlugins = nil, nil }),
		"another node pool":   node(func(n *structs.Node) { n.NodePool = "other" }),
	}
	for name, change := range cases {
		for _, late := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", after the plan was made"}[late], func(t *testing.T) {
				ci.Parallel(t)
				w := newPairWorld(t)
				w.volume("vol", writer)
				job := w.job("a", func(j *structs.Job) {
					tg := j.TaskGroups[0]
					tg.ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: structs.RescheduleInterruptedFail}
					tg.Networks = structs.Networks{{Mode: "host", ReservedPorts: []structs.Port{{Label: "p", Value: 8080}},
						DynamicPorts: []structs.Port{{Label: "d"}}}}
					tg.Volumes = csiRequest("vol", writer)
					tg.Volumes["disk"] = &structs.VolumeRequest{Name: "disk", Type: structs.VolumeTypeHost, Source: "disk"}
					tg.Tasks[0].Resources = &structs.Resources{Cores: 2, MemoryMB: 256, Devices: structs.ResourceDevices{{Name: "gpu", Count: 1}}}
				})
				must.Eq(t, 1, w.apply(w.plan(w.snapshot(), w.eval(job))))
				alloc := func() *structs.Allocation {
					allocs, err := w.state.AllocsByJob(nil, job.Namespace, job.ID, true)
					must.NoError(t, err)
					for _, a := range allocs {
						if !a.ServerTerminalStatus() {
							return a
						}
					}
					t.Fatal("nothing runs")
					return nil
				}
				running := alloc().Copy()
				running.ClientStatus = structs.AllocClientStatusRunning
				must.NoError(t, w.state.UpdateAllocsFromClient(structs.MsgTypeTestSetup, w.next(), []*structs.Allocation{running}))
				had := alloc().AllocatedResources.Copy()
				must.Len(t, 2, had.Tasks["web"].Cpu.ReservedCores)
				must.Len(t, 1, had.Tasks["web"].Devices)
				must.Len(t, 2, had.Shared.Ports)

				if !late {
					change(w, alloc())
				}
				next := job.Copy()
				next.Constraints = []*structs.Constraint{{LTarget: "${meta.rack}", RTarget: "r9", Operand: "="}}
				must.NoError(t, w.state.UpsertJob(structs.MsgTypeTestSetup, w.next(), nil, next))
				plan := w.plan(w.snapshot(), w.eval(next))
				must.NotNil(t, plan)
				must.MapEmpty(t, plan.NodeUpdate)
				if late {
					change(w, alloc())
				}
				must.Eq(t, 1, w.apply(plan))

				now := alloc()
				must.Eq(t, running.ID, now.ID)
				must.Eq(t, 1, now.Job.Version)
				must.Eq(t, had, now.AllocatedResources)
				must.Nil(t, w.plan(w.snapshot(), w.eval(next)), must.Sprint("nothing is left to do"))
			})
		}
	}
}

// The new version asks for one more allocation as well: one plan updates the first in place and
// places the second on the same node, when there is room for it.
func TestPlanApply_HeldWorkBesideNewOne(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		cpu  int
		want int
	}{"room": {1900, 2}, "no room": {2500, 1}} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			w := newPairWorld(t)
			job := w.job("a", func(j *structs.Job) {
				j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: structs.RescheduleInterruptedFail}
				j.TaskGroups[0].Tasks[0].Resources.CPU = tc.cpu
			})
			must.Eq(t, 1, w.apply(w.plan(w.snapshot(), w.eval(job))))
			next := job.Copy()
			next.TaskGroups[0].Count = 2
			must.NoError(t, w.state.UpsertJob(structs.MsgTypeTestSetup, w.next(), nil, next))
			plan := w.plan(w.snapshot(), w.eval(next))
			must.MapEmpty(t, plan.NodeUpdate)
			must.Eq(t, tc.want, w.apply(plan))
			allocs, err := w.state.AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			must.Len(t, tc.want, allocs)
			for _, a := range allocs {
				must.Eq(t, 1, a.Job.Version)
			}
		})
	}
}
