// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkSystemSched_Preemption is one evaluation of a system job that preempts on every
// node: the plan has the victims of all nodes before. It asks for a port and for GPUs, and
// for so little CPU that each victim is tried again. The nodes are full: they have 8
// allocations with a GPU each, which all go, or 100, of which 50 go.
func BenchmarkSystemSched_Preemption(b *testing.B) {
	for _, shape := range []struct{ allocs, victims int }{{8, 8}, {100, 50}} {
		for _, nodes := range []int{300, 1000, 3000} {
			b.Run(fmt.Sprintf("victims=%d/nodes=%d", shape.victims, nodes), func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					h, eval := fullCluster(b, nodes, shape.allocs, shape.victims)
					b.StartTimer()
					must.NoError(b, h.Process(NewSystemScheduler, eval))
					b.StopTimer()
					victims := 0
					for _, allocs := range h.Plans[0].NodePreemptions {
						victims += len(allocs)
					}
					must.Eq(b, nodes*shape.victims, victims)
					b.StartTimer()
				}
			})
		}
	}
}

// fullCluster returns a cluster without a free GPU, and the evaluation of a system job that
// asks for gpus of them.
func fullCluster(b *testing.B, nodes, allocsPerNode, gpus int) (*Harness, *structs.Evaluation) {
	h := NewHarness(b)
	must.NoError(b, h.State.SchedulerSetConfig(h.NextIndex(), &structs.SchedulerConfiguration{
		PreemptionConfig: structs.PreemptionConfig{SystemSchedulerEnabled: true}}))
	fillers := make([]*structs.Job, 5)
	for i := range fillers {
		fillers[i] = mock.Job()
		fillers[i].Priority = 10 + 10*i
	}
	for range nodes {
		node := modelNode("a", allocsPerNode)
		node.ReservedResources, node.Reserved = nil, nil
		node.NodeResources.Cpu.CpuShares = int64(100 * allocsPerNode)
		node.NodeResources.Memory.MemoryMB = int64(256 * allocsPerNode)
		must.NoError(b, node.ComputeClass())
		must.NoError(b, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
		var allocs []*structs.Allocation
		for i := range allocsPerNode {
			filler := fillers[i%len(fillers)]
			alloc := runningAlloc(node, filler, filler.Priority, 100)
			withPorts(alloc, false, "default", 1000+i)
			alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{{
				Vendor: "acme", Type: "gpu", Name: "a", DeviceIDs: []string{node.NodeResources.Devices[0].Instances[i].ID},
			}}
			allocs = append(allocs, alloc)
		}
		must.NoError(b, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
	}

	job := mock.SystemJob()
	job.Constraints, job.Priority = nil, placingPriority
	group := job.TaskGroups[0]
	group.Constraints, group.Services = nil, nil
	group.Networks = structs.Networks{{Mode: "host", ReservedPorts: []structs.Port{{Label: "http", Value: 1004, HostNetwork: "default"}}}}
	task := group.Tasks[0]
	task.Constraints, task.Services = nil, nil
	task.Resources = &structs.Resources{CPU: 10, MemoryMB: 64, Devices: []*structs.RequestedDevice{{Name: "gpu", Count: uint64(gpus)}}}
	must.NoError(b, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	eval := mock.Eval()
	eval.JobID, eval.Type, eval.Priority, eval.TriggeredBy = job.ID, job.Type, job.Priority, structs.EvalTriggerJobRegister
	must.NoError(b, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	return h, eval
}
