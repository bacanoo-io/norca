// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// gpuNode returns a node with one GPU model of n instances, named gpu-0,
// gpu-1, and so on.
func gpuNode(n int) *structs.Node {
	node := mock.Node()
	dev := &structs.NodeDeviceResource{Vendor: "acme", Type: "gpu", Name: "g1"}
	for i := range n {
		dev.Instances = append(dev.Instances, &structs.NodeDevice{ID: fmt.Sprintf("gpu-%d", i), Healthy: true})
	}
	node.NodeResources.Devices = []*structs.NodeDeviceResource{dev}
	_ = node.ComputeClass()
	return node
}

func gpuOffer(ids ...string) *structs.AllocatedDeviceResource {
	return &structs.AllocatedDeviceResource{Vendor: "acme", Type: "gpu", Name: "g1", DeviceIDs: ids}
}

// gpuAlloc returns an allocation of a job of the priority that holds the
// GPU instances on node.
func gpuAlloc(node *structs.Node, priority int, ids ...string) *structs.Allocation {
	job := mock.Job()
	job.ID = uuid.Generate()
	job.Priority = priority
	return &structs.Allocation{
		ID:            uuid.Generate(),
		EvalID:        uuid.Generate(),
		Namespace:     job.Namespace,
		JobID:         job.ID,
		Job:           job,
		TaskGroup:     "web",
		NodeID:        node.ID,
		DesiredStatus: structs.AllocDesiredStatusRun,
		ClientStatus:  structs.AllocClientStatusRunning,
		AllocatedResources: &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{
				"web": {
					Cpu:     structs.AllocatedCpuResources{CpuShares: 100},
					Memory:  structs.AllocatedMemoryResources{MemoryMB: 64},
					Devices: []*structs.AllocatedDeviceResource{gpuOffer(ids...)},
				},
			},
		},
	}
}

func TestDeviceAllocatorAfterPreemption(t *testing.T) {
	node := gpuNode(4)
	cases := []struct {
		name     string
		proposed []string // instances held by allocations left on the node
		earlier  []string // instances offered to earlier tasks of the group
		current  []string // instances offered to the current task
		wantFree int
	}{
		{name: "nothing held", wantFree: 4},
		{name: "allocations left", proposed: []string{"gpu-0"}, wantFree: 3},
		{name: "earlier task", earlier: []string{"gpu-1"}, wantFree: 3},
		{name: "current task", current: []string{"gpu-2"}, wantFree: 3},
		{
			name:     "all three",
			proposed: []string{"gpu-0"}, earlier: []string{"gpu-1"}, current: []string{"gpu-2"},
			wantFree: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ctx := testContext(t)
			var proposed []*structs.Allocation
			if len(tc.proposed) > 0 {
				proposed = append(proposed, gpuAlloc(node, 10, tc.proposed...))
			}
			total := &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{}}
			if len(tc.earlier) > 0 {
				total.Tasks["first"] = &structs.AllocatedTaskResources{
					Devices: []*structs.AllocatedDeviceResource{gpuOffer(tc.earlier...)},
				}
			}
			var current []*structs.AllocatedDeviceResource
			if len(tc.current) > 0 {
				current = append(current, gpuOffer(tc.current...))
			}

			d := deviceAllocatorAfterPreemption(ctx, node, proposed, total, current)
			inst := d.Devices[*gpuOffer().ID()]
			if inst == nil {
				t.Fatal("allocator has no instance of the node's GPU")
			}
			if got := inst.FreeCount(); got != tc.wantFree {
				t.Fatalf("free instances = %d, want %d", got, tc.wantFree)
			}
		})
	}
}

// TestBinPackIterator_GroupPreemptsForDevicesOfTwoTasks places a group of two
// tasks that each ask for one GPU on a node whose two GPUs are held by
// allocations of lower priority. Each task must get its own GPU. The node
// is ranked many times because the instance an allocator offers first
// depends on map order.
func TestBinPackIterator_GroupPreemptsForDevicesOfTwoTasks(t *testing.T) {
	node := gpuNode(2)
	task := func(name string) *structs.Task {
		return &structs.Task{
			Name:   name,
			Driver: "exec",
			Resources: &structs.Resources{
				CPU: 100, MemoryMB: 64,
				Devices: []*structs.RequestedDevice{{Name: "acme/gpu", Count: 1}},
			},
		}
	}
	group := &structs.TaskGroup{
		Name:          "train",
		EphemeralDisk: &structs.EphemeralDisk{SizeMB: 10},
		Tasks:         []*structs.Task{task("a"), task("b")},
	}
	job := mock.Job()
	job.Priority = 90

	for i := range 30 {
		state, ctx := testContext(t)
		if err := state.UpsertNode(structs.MsgTypeTestSetup, 100, node); err != nil {
			t.Fatal(err)
		}
		held := []*structs.Allocation{gpuAlloc(node, 10, "gpu-0"), gpuAlloc(node, 10, "gpu-1")}
		if err := state.UpsertAllocs(structs.MsgTypeTestSetup, 101, held); err != nil {
			t.Fatal(err)
		}

		iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{{Node: node}}), true, job.Priority)
		iter.SetJob(job)
		iter.SetTaskGroup(group)
		option := iter.Next()
		if option == nil {
			t.Fatalf("run %d: node not ranked", i)
		}

		got := map[string]string{}
		for name, tr := range option.TaskResources {
			if len(tr.Devices) != 1 || len(tr.Devices[0].DeviceIDs) != 1 {
				t.Fatalf("run %d: task %s got devices %+v", i, name, tr.Devices)
			}
			id := tr.Devices[0].DeviceIDs[0]
			if other, dup := got[id]; dup {
				t.Fatalf("run %d: tasks %s and %s both got %s", i, other, name, id)
			}
			got[id] = name
		}
		if len(option.PreemptedAllocs) != 2 {
			t.Fatalf("run %d: %d allocations preempted, want 2", i, len(option.PreemptedAllocs))
		}
	}
}
