// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestInplaceUpdate_NeighboursInConflict: two allocations of other jobs run with the
// same port or core, with a port that the node reserved later, or with cores that
// their node does not report any more. They keep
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
		{"one group port twice", func(node *structs.Node, a, b *structs.Allocation) {
			taskPort(a, node, 9000)
			taskPort(b, node, 9000)
			a.AllocatedResources.Tasks["web"].Networks, b.AllocatedResources.Tasks["web"].Networks = nil, nil
		}},
		{"one task port twice, no group ports", func(node *structs.Node, a, b *structs.Allocation) {
			taskPort(a, node, 0)
			taskPort(b, node, 0)
			a.AllocatedResources.Shared.Ports, b.AllocatedResources.Shared.Ports = nil, nil
		}},
		{"a group port reserved later", func(node *structs.Node, a, _ *structs.Allocation) {
			taskPort(a, node, 9000)
			a.AllocatedResources.Tasks["web"].Networks = nil
			node.ReservedResources.Networks.ReservedHostPorts = "22,9000"
		}},
		{"a task port reserved later", func(node *structs.Node, a, _ *structs.Allocation) {
			taskPort(a, node, 0)
			a.AllocatedResources.Shared.Ports = nil
			node.ReservedResources.Networks.ReservedHostPorts = "22,9000"
		}},
		{"one core twice", func(node *structs.Node, a, b *structs.Allocation) {
			node.NodeResources.Cpu.ReservableCpuCores = []uint16{0, 1, 2, 3}
			a.AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{1}
			b.AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{1}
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

				if strings.Contains(tc.name, "port") {
					other := affinityJob("other", 1)
					other.TaskGroups[0].Networks = []*structs.NetworkResource{{
						Mode: "host", ReservedPorts: []structs.Port{{Label: "p", Value: 9000, HostNetwork: "default"}}}}
					registerAndProcess(t, h, other)
					must.Len(t, 2, h.Plans)
				}
			})
		}
	}
}

// TestInplaceUpdate_NodeHasLess: a node has less than its allocations use, or lost
// what one of them has. A change that is made in place uses nothing more, so it is
// still made in place. The constraints of the job are still checked.
func TestInplaceUpdate_NodeHasLess(t *testing.T) {
	ci.Parallel(t)

	device := func(job *structs.Job) {
		job.TaskGroups[0].Tasks[0].Resources.Devices = []*structs.RequestedDevice{{Name: "nvidia/gpu", Count: 1}}
	}
	cores := func(job *structs.Job) {
		job.TaskGroups[0].Tasks[0].Resources.Cores = 1
	}
	port := func(job *structs.Job) {
		job.TaskGroups[0].Networks = []*structs.NetworkResource{{
			Mode: "host", ReservedPorts: []structs.Port{{Label: "p", Value: 9000, HostNetwork: "default"}}}}
	}
	restart := func(job *structs.Job) { job.TaskGroups[0].RestartPolicy.Attempts++ }
	cases := []struct {
		name   string
		job    func(*structs.Job)
		less   func(*structs.Node)
		change func(*structs.Job)
		moves  bool
	}{
		{name: "nothing"},
		{name: "cpu", less: func(n *structs.Node) { n.NodeResources.Cpu.CpuShares = 200 }},
		{name: "memory", less: func(n *structs.Node) { n.NodeResources.Memory.MemoryMB = 64 }},
		{name: "disk", less: func(n *structs.Node) { n.NodeResources.Disk.DiskMB = 1 }},
		{name: "its device failed", job: device, less: func(n *structs.Node) {
			for _, instance := range n.NodeResources.Devices[0].Instances {
				instance.Healthy = false
			}
		}},
		{name: "its device is gone", job: device, less: func(n *structs.Node) { n.NodeResources.Devices = nil }},
		{name: "its core is gone", job: cores, less: func(n *structs.Node) { n.NodeResources.Cpu.ReservableCpuCores = nil }},
		{name: "the cores are reserved", less: func(n *structs.Node) {
			n.ReservedResources.Cpu.ReservedCpuCores = []uint16{0, 1, 2, 3}
		}},
		{name: "its core is reserved", job: cores, less: func(n *structs.Node) {
			n.ReservedResources.Cpu.ReservedCpuCores = []uint16{0, 1, 2, 3}
		}},
		{name: "its port is reserved", job: port, less: func(n *structs.Node) {
			n.ReservedResources.Networks.ReservedHostPorts = "9000"
		}},
		{name: "its driver is not healthy", less: func(n *structs.Node) { n.Drivers["exec"].Healthy = false }},
		{name: "its host network is gone", job: port, less: func(n *structs.Node) { n.NodeResources.NodeNetworks = nil }},
		{name: "a constraint does not hold", moves: true, change: func(job *structs.Job) {
			restart(job)
			job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${attr.kernel.name}", RTarget: "other", Operand: "="})
		}},
		{name: "more memory than there is", moves: true, less: func(n *structs.Node) { n.NodeResources.Memory.MemoryMB = 64 },
			change: func(job *structs.Job) { job.TaskGroups[0].Tasks[0].Resources.MemoryMB *= 2 }},
	}
	for _, tc := range cases {
		for _, jobType := range []string{structs.JobTypeService, structs.JobTypeSystem} {
			t.Run(tc.name+"/"+jobType, func(t *testing.T) {
				h := NewHarness(t)
				node := mock.NvidiaNode()
				node.NodeResources.Cpu = structs.NodeCpuResources{
					CpuShares: 4000, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3},
				}
				must.NoError(t, node.ComputeClass())
				neighbour := runningAlloc(node, mock.Job(), 50, 1000)
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{neighbour}))

				job := affinityJob("web", 1)
				job.Type = jobType
				if tc.job != nil {
					tc.job(job)
				}
				registerAndProcess(t, h, job)
				ran, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
				must.NoError(t, err)
				must.Len(t, 1, ran, must.Sprintf("%+v", h.Evals[0].FailedTGAllocs["web"]))

				if tc.less != nil {
					node = node.Copy()
					tc.less(node)
					must.NoError(t, node.ComputeClass())
					must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
				}
				next := job.Copy()
				if tc.change != nil {
					tc.change(next)
				} else {
					restart(next)
				}
				registerAndProcess(t, h, next)
				var updated []*structs.Allocation
				if len(h.Plans) > 1 {
					updated = h.Plans[1].NodeAllocation[node.ID]
				}
				if tc.moves {
					must.SliceEmpty(t, updated)
					return
				}
				must.Len(t, 1, updated)
				must.MapEmpty(t, h.Plans[1].NodeUpdate)
				must.MapEmpty(t, h.Plans[1].NodePreemptions)
				must.Eq(t, ran[0].ID, updated[0].ID)
				must.Eq(t, ran[0].AllocatedResources, updated[0].AllocatedResources)
			})
		}
	}
}
