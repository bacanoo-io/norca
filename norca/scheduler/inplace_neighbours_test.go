// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestInplaceUpdate_NeighboursInConflict: two allocations of other jobs run with the
// same port, or with cores that their node does not report any more. They keep
// running, and an update in place of a third job on the node stays one: it must
// not stop the third allocation. New work does not get the port.
func TestInplaceUpdate_NeighboursInConflict(t *testing.T) {
	ci.Parallel(t)

	taskPort := func(alloc *structs.Allocation, node *structs.Node, groupPort int) {
		ip := node.NodeResources.NodeNetworks[0].Addresses[0].Address
		alloc.AllocatedResources.Shared.Ports = structs.AllocatedPorts{{Label: "g", Value: groupPort, HostIP: ip}}
		alloc.AllocatedResources.Tasks["web"].Networks = structs.Networks{{
			Device: "eth0", IP: ip, ReservedPorts: []structs.Port{{Label: "task", Value: 9000}}}}
	}
	cases := []struct {
		name  string
		setup func(node *structs.Node, a, b *structs.Allocation)
	}{
		{"nothing", func(*structs.Node, *structs.Allocation, *structs.Allocation) {}},
		{"one task port twice", func(node *structs.Node, a, b *structs.Allocation) {
			taskPort(a, node, 8001)
			taskPort(b, node, 8002)
		}},
		{"a task port and a group port", func(node *structs.Node, a, b *structs.Allocation) {
			taskPort(a, node, 8001)
			taskPort(b, node, 9000)
		}},
		{"all cores gone", func(node *structs.Node, a, b *structs.Allocation) {
			node.NodeResources.Cpu.ReservableCpuCores = nil
			a.AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{0}
			b.AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{1}
		}},
		{"one core gone", func(node *structs.Node, a, b *structs.Allocation) {
			node.NodeResources.Cpu.ReservableCpuCores = []uint16{0, 2, 3}
			a.AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{0}
			b.AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{1}
		}},
	}
	for _, tc := range cases {
		for _, jobType := range []string{structs.JobTypeService, structs.JobTypeSystem} {
			t.Run(tc.name+"/"+jobType, func(t *testing.T) {
				h := NewHarness(t)
				node := mock.Node()
				a, b := runningAlloc(node, mock.Job(), 50, 100), runningAlloc(node, mock.Job(), 50, 100)
				tc.setup(node, a, b)
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{a, b}))

				job := affinityJob("web", 1)
				job.Type = jobType
				registerAndProcess(t, h, job)
				ran, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
				must.NoError(t, err)
				must.Len(t, 1, ran)

				next := job.Copy()
				next.TaskGroups[0].RestartPolicy.Attempts++
				registerAndProcess(t, h, next)
				must.Len(t, 2, h.Plans)
				must.MapEmpty(t, h.Plans[1].NodeUpdate)
				must.Len(t, 1, h.Plans[1].NodeAllocation[node.ID])
				must.Eq(t, ran[0].ID, h.Plans[1].NodeAllocation[node.ID][0].ID)

				if len(a.AllocatedResources.Shared.Ports) > 0 {
					other := affinityJob("other", 1)
					other.TaskGroups[0].Networks = []*structs.NetworkResource{{
						Mode: "host", ReservedPorts: []structs.Port{{Label: "p", Value: 9000}}}}
					registerAndProcess(t, h, other)
					must.Len(t, 2, h.Plans)
				}
			})
		}
	}
}
