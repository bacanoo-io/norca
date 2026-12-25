// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// With interrupted = "fail" a new version with the same tasks reaches what runs in place, with
// the resources that it has, and nobody asks the node: here it has no room, and meets no
// constraint. Everything that changes the tasks or what they have replaces it. With "rerun",
// and for a service, the node is asked.
func TestGenericUpdate_HeldWork(t *testing.T) {
	ci.Parallel(t)
	group := func(change func(*structs.TaskGroup)) func(*structs.Job) {
		return func(job *structs.Job) { change(job.TaskGroups[0]) }
	}
	task := func(change func(*structs.Task)) func(*structs.Job) {
		return func(job *structs.Job) { change(job.TaskGroups[0].Tasks[0]) }
	}
	resources := func(change func(*structs.Resources)) func(*structs.Job) {
		return task(func(task *structs.Task) { change(task.Resources) })
	}
	never := []*structs.Constraint{{LTarget: "${attr.kernel.name}", RTarget: "other", Operand: "="}}
	rule := []*structs.AllocAffinity{{Selector: map[string]string{"app": "x"}, Scope: "${node.unique.id}", Required: true}}

	cases := []struct {
		name    string
		change  func(*structs.Job)
		inPlace bool
	}{
		// They choose a node, and what runs has one
		{"job constraint", func(job *structs.Job) { job.Constraints = never }, true},
		{"group constraint", group(func(tg *structs.TaskGroup) { tg.Constraints = never }), true},
		{"task constraint", task(func(task *structs.Task) { task.Constraints = never }), true},
		{"datacenters", func(job *structs.Job) { job.Datacenters = []string{"other"} }, true},
		{"node pool", func(job *structs.Job) { job.NodePool = "other" }, true},
		{"colocate", group(func(tg *structs.TaskGroup) { tg.Colocate = rule }), true},
		{"separate", group(func(tg *structs.TaskGroup) { tg.Separate = rule }), true},
		{"affinity", func(job *structs.Job) {
			job.Affinities = []*structs.Affinity{{LTarget: "${node.datacenter}", RTarget: "dc2", Operand: "=", Weight: 50}}
		}, true},
		{"spread", func(job *structs.Job) {
			job.Spreads = []*structs.Spread{{Attribute: "${node.datacenter}", Weight: 50}}
		}, true},
		{"device affinity", resources(func(r *structs.Resources) {
			r.Devices[0].Affinities = structs.Affinities{{LTarget: "${device.model}", RTarget: "x", Operand: "=", Weight: 50}}
		}), true},
		// They are of the group or of what comes after the allocation
		{"priority", func(job *structs.Job) { job.Priority++ }, true},
		{"count", group(func(tg *structs.TaskGroup) { tg.Count++ }), true},
		{"sticky and migrate of the disk", group(func(tg *structs.TaskGroup) { tg.EphemeralDisk.Sticky, tg.EphemeralDisk.Migrate = true, true }), true},
		{"max_client_disconnect", group(func(tg *structs.TaskGroup) { tg.MaxClientDisconnect = pointer.Of(time.Hour) }), true},
		{"preemptible", group(func(tg *structs.TaskGroup) { tg.Preemptible = pointer.Of(false) }), true},
		{"kill_exit_done", task(func(task *structs.Task) { task.KillExitDone = true }), true},

		// They change what the allocation has
		{"disk size", group(func(tg *structs.TaskGroup) { tg.EphemeralDisk.SizeMB-- }), false},
		{"network mode", group(func(tg *structs.TaskGroup) { tg.Networks[0].Mode = "bridge" }), false},
		{"static port", group(func(tg *structs.TaskGroup) { tg.Networks[0].ReservedPorts[0].Value++ }), false},
		{"new dynamic port", group(func(tg *structs.TaskGroup) {
			tg.Networks[0].DynamicPorts = append(tg.Networks[0].DynamicPorts, structs.Port{Label: "more"})
		}), false},
		{"host network of a port", group(func(tg *structs.TaskGroup) { tg.Networks[0].ReservedPorts[0].HostNetwork = "public" }), false},
		{"no network", group(func(tg *structs.TaskGroup) { tg.Networks = nil }), false},
		{"volume source", group(func(tg *structs.TaskGroup) { tg.Volumes["data"].Source = "other" }), false},
		{"volume read only", group(func(tg *structs.TaskGroup) { tg.Volumes["data"].ReadOnly = true }), false},
		{"new volume", group(func(tg *structs.TaskGroup) {
			tg.Volumes["more"] = &structs.VolumeRequest{Name: "more", Type: structs.VolumeTypeHost, Source: "more"}
		}), false},
		{"volume mount", task(func(task *structs.Task) {
			task.VolumeMounts = []*structs.VolumeMount{{Volume: "data", Destination: "/d"}}
		}), false},
		{"less cpu", resources(func(r *structs.Resources) { r.CPU-- }), false},
		{"cores", resources(func(r *structs.Resources) { r.Cores++ }), false},
		{"less memory", resources(func(r *structs.Resources) { r.MemoryMB-- }), false},
		{"memory_max", resources(func(r *structs.Resources) { r.MemoryMaxMB = 4096 }), false},
		{"device count", resources(func(r *structs.Resources) { r.Devices[0].Count++ }), false},
		{"env", task(func(task *structs.Task) { task.Env = map[string]string{"a": "b"} }), false},
	}
	for _, tc := range cases {
		for name, kind := range map[string]struct {
			jobType, interrupted string
			holds                bool
		}{
			"fail":    {structs.JobTypeBatch, structs.RescheduleInterruptedFail, true},
			"rerun":   {structs.JobTypeBatch, structs.RescheduleInterruptedRerun, false},
			"service": {structs.JobTypeService, structs.RescheduleInterruptedFail, false},
		} {
			t.Run(tc.name+", "+name, func(t *testing.T) {
				state, ctx := testContext(t)
				node := mock.Node()
				node.NodeResources.Cpu.CpuShares, node.Attributes["kernel.name"] = 1, "none"
				must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))

				job := mock.BatchJob()
				job.Type = kind.jobType
				tg := job.TaskGroups[0]
				tg.ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: kind.interrupted}
				tg.Networks = structs.Networks{{Mode: "host", ReservedPorts: []structs.Port{{Label: "main", Value: 8000}}}}
				tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeHost, Source: "data"}}
				tg.Tasks[0].Resources = &structs.Resources{CPU: 500, MemoryMB: 256, Devices: structs.ResourceDevices{{Name: "gpu", Count: 1}}}
				job.Canonicalize()
				alloc := mock.BatchAlloc()
				alloc.Job, alloc.JobID, alloc.NodeID, alloc.TaskGroup = job, job.ID, node.ID, tg.Name
				alloc.ClientStatus = structs.AllocClientStatusRunning
				must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 101, []*structs.Allocation{alloc}))

				next := job.Copy()
				tc.change(next)
				next.Version, next.JobModifyIndex = job.Version+1, job.JobModifyIndex+1
				next.SetWorkVersions(job, false)
				ctx.Plan().Job = next
				evalID := uuid.Generate()
				update := genericAllocUpdateFn(ctx, NewGenericStack(true, ctx), evalID)
				ignore, destructive, updated := update(alloc, next, next.TaskGroups[0])

				must.False(t, ignore)
				must.Eq(t, !kind.holds || !tc.inPlace, destructive)
				must.True(t, ctx.Plan().IsNoOp())
				if destructive {
					return
				}
				must.Eq(t, evalID, updated.EvalID)
				must.Nil(t, updated.Job, must.Sprint("it gets the job of the plan"))
				must.Eq(t, alloc.AllocatedResources, updated.AllocatedResources)
				must.True(t, structs.AllocsUseNoMore([]*structs.Allocation{alloc}, []*structs.Allocation{updated}))
				must.Eq(t, job.Version, alloc.Job.Version, must.Sprint("the one of the state does not change"))

				alloc = alloc.Copy()
				alloc.ClientStatus = structs.AllocClientStatusComplete
				ignore, _, _ = update(alloc, next, next.TaskGroups[0])
				must.True(t, ignore, must.Sprint("one that ended gets no other version"))
			})
		}
	}
}
