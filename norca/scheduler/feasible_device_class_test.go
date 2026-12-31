// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestDevices_NodesOfOneClass: nodes of one computed class with other numbers of
// healthy devices are checked one by one. A job gets the node that has enough,
// and when none has, its blocked evaluation waits for the class.
func TestDevices_NodesOfOneClass(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name    string
		request *structs.RequestedDevice
		class   bool // the class of the nodes is eligible
	}{
		{name: "by number", request: &structs.RequestedDevice{Name: "gpu", Count: 2}, class: true},
		{
			name: "by ID",
			request: &structs.RequestedDevice{Name: "gpu", Count: 1, Constraints: structs.Constraints{
				{LTarget: "${device.ids}", Operand: "set_contains", RTarget: "a-1"},
			}},
			class: true,
		},
		{name: "no such device", request: &structs.RequestedDevice{Name: "acme/gpu/b", Count: 1}},
		{
			name: "constraint of the model",
			request: &structs.RequestedDevice{Name: "gpu", Count: 1, Constraints: structs.Constraints{
				{LTarget: "${device.model}", Operand: "=", RTarget: "b"},
			}},
		},
	} {
		for _, scheduler := range []struct {
			name    string
			job     func() *structs.Job
			factory Factory
		}{
			{name: "service", job: mock.Job, factory: NewServiceScheduler},
			{name: "system", job: mock.SystemJob, factory: NewSystemScheduler},
		} {
			for _, healthy := range []bool{true, false} {
				name := tc.name + "/" + scheduler.name + "/all broken"
				if healthy {
					name = tc.name + "/" + scheduler.name + "/one whole"
				}
				t.Run(name, func(t *testing.T) {
					h := NewHarness(t)
					// One node has two devices, on the others the second is broken
					var whole *structs.Node
					class := ""
					for i := range 6 {
						node := modelNode("a", 2)
						node.NodeResources.Devices[0].Instances[1].Healthy = healthy && i == 3
						must.NoError(t, node.ComputeClass())
						if healthy && i == 3 {
							whole = node
						}
						must.True(t, class == "" || class == node.ComputedClass, must.Sprint("the nodes share no class"))
						class = node.ComputedClass
						must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
					}

					job := scheduler.job()
					job.Constraints = nil
					tg := job.TaskGroups[0]
					tg.Count, tg.Networks = 1, nil
					tg.Tasks[0].Resources = &structs.Resources{CPU: 100, MemoryMB: 64,
						Devices: []*structs.RequestedDevice{tc.request}}
					must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
					eval := &structs.Evaluation{
						ID: uuid.Generate(), Namespace: job.Namespace, JobID: job.ID, Type: job.Type, Priority: job.Priority,
						TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending,
					}
					must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
					must.NoError(t, h.Process(scheduler.factory, eval))

					if whole != nil && tc.class {
						must.Len(t, 1, h.Plans)
						must.Len(t, 1, h.Plans[0].NodeAllocation[whole.ID])
						return
					}
					must.SliceEmpty(t, h.Plans)
					if job.Type == structs.JobTypeService {
						must.Len(t, 1, h.CreateEvals)
						must.Eq(t, map[string]bool{class: tc.class}, h.CreateEvals[0].ClassEligibility)
					}
				})
			}
		}
	}
}

// TestDevices_ShortClasses: the blocked evaluation names the classes whose nodes
// have too few healthy devices, in use or not. Only those: an allocation that
// ends on a node of another class can make room.
func TestDevices_ShortClasses(t *testing.T) {
	ci.Parallel(t)

	// A node has gpus devices, broken of them unhealthy; full is one whose
	// devices are all in use.
	type node struct {
		gpus, broken int
		full         bool
	}
	group := func(gpus uint64, cpu int) *structs.TaskGroup {
		tg := mock.Job().TaskGroups[0]
		tg.Count, tg.Networks = 1, nil
		tg.Tasks[0].Resources = &structs.Resources{CPU: cpu, MemoryMB: 64}
		if gpus > 0 {
			tg.Tasks[0].Resources.Devices = []*structs.RequestedDevice{{Name: "gpu", Count: gpus}}
		}
		return tg
	}
	for _, tc := range []struct {
		name   string
		nodes  []node
		groups []*structs.TaskGroup
		escape bool
		short  bool
	}{
		{name: "too few", nodes: []node{{gpus: 4}, {gpus: 6}}, groups: []*structs.TaskGroup{group(8, 100)}, short: true},
		{name: "too few healthy ones", nodes: []node{{gpus: 8, broken: 1}}, groups: []*structs.TaskGroup{group(8, 100)}, short: true},
		{name: "one node is full", nodes: []node{{gpus: 4}, {gpus: 8, full: true}}, groups: []*structs.TaskGroup{group(8, 100)}},
		{name: "another group waits for room", nodes: []node{{gpus: 4}}, groups: []*structs.TaskGroup{group(8, 100), group(0, 50000)}},
		{name: "another group too", nodes: []node{{gpus: 4}}, groups: []*structs.TaskGroup{group(8, 100), group(5, 100)}, short: true},
		{name: "too few, escaped", nodes: []node{{gpus: 4}}, groups: []*structs.TaskGroup{group(8, 100)}, escape: true, short: true},
		{name: "one node is full, escaped", nodes: []node{{gpus: 4}, {gpus: 8, full: true}}, groups: []*structs.TaskGroup{group(8, 100)}, escape: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			class := ""
			for _, n := range tc.nodes {
				stored := modelNode("a", n.gpus)
				device := stored.NodeResources.Devices[0]
				for _, instance := range device.Instances[:n.broken] {
					instance.Healthy = false
				}
				must.NoError(t, stored.ComputeClass())
				must.True(t, class == "" || class == stored.ComputedClass, must.Sprint("the nodes share no class"))
				class = stored.ComputedClass
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), stored))
				if !n.full {
					continue
				}
				used := &structs.AllocatedDeviceResource{Vendor: device.Vendor, Type: device.Type, Name: device.Name}
				for _, instance := range device.Instances {
					used.DeviceIDs = append(used.DeviceIDs, instance.ID)
				}
				alloc := runningAlloc(stored, mock.Job(), 50, 100)
				alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{used}
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))
			}

			job := mock.Job()
			job.Constraints, job.TaskGroups = nil, nil
			if tc.escape {
				job.Constraints = []*structs.Constraint{{LTarget: "${node.unique.name}", Operand: "!=", RTarget: "nobody"}}
			}
			for i, tg := range tc.groups {
				tg = tg.Copy()
				tg.Name = string(rune('a' + i))
				job.TaskGroups = append(job.TaskGroups, tg)
			}
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
			eval := &structs.Evaluation{
				ID: uuid.Generate(), Namespace: job.Namespace, JobID: job.ID, Type: job.Type, Priority: job.Priority,
				TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending,
			}
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
			must.NoError(t, h.Process(NewServiceScheduler, eval))

			var want []string
			if tc.short {
				want = []string{class}
			}
			must.Len(t, 1, h.CreateEvals)
			must.Eq(t, want, h.CreateEvals[0].DeviceShortClasses)
		})
	}
}
