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
