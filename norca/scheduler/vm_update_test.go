// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"maps"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// vmNodeAttributes are what the driver says of a node with a pool, once it is open.
var vmNodeAttributes = map[string]string{"driver.vm.hypervisor.qemu": "1", "driver.vm.pool.fast": "1", "unique.driver.vm.pool.fast.total_bytes": "1000"}

func isSet(attribute string) *structs.Constraint {
	return &structs.Constraint{LTarget: "${attr." + attribute + "}", Operand: structs.ConstraintAttributeIsSet}
}

// vmUpdate is a job with a VM that runs on a node whose agent has just started: the driver does
// not say yet what the node can do.
type vmUpdate struct {
	t     *testing.T
	h     *Harness
	job   *structs.Job
	node  *structs.Node
	alloc *structs.Allocation
}

func newVMUpdate(t *testing.T, jobType string, change func(*structs.Job)) *vmUpdate {
	u := &vmUpdate{t: t, h: NewHarness(t)}
	u.job = mock.Job()
	if jobType != structs.JobTypeService {
		u.job = mock.SystemJob()
		u.job.Type = jobType
	}
	tg := u.job.TaskGroups[0]
	tg.Count = 1
	tg.Networks = nil
	tg.Tasks[0].Driver = structs.VMDriver
	tg.Tasks[0].Resources.Networks = nil
	for name := range vmNodeAttributes {
		tg.Constraints = append(tg.Constraints, isSet(name))
	}
	change(u.job)
	u.writeJob(u.job)

	u.node = u.addNode(func(n *structs.Node) {
		for name := range vmNodeAttributes {
			delete(n.Attributes, name)
		}
		n.Drivers[structs.VMDriver] = &structs.DriverInfo{Detected: true, HealthDescription: "the pools are being opened"}
	})
	u.alloc = mock.AllocForNode(u.node)
	u.alloc.Job, u.alloc.JobID, u.alloc.TaskGroup = u.job, u.job.ID, tg.Name
	u.alloc.Name = structs.AllocName(u.job.ID, tg.Name, 0)
	u.alloc.AllocatedResources.Tasks = map[string]*structs.AllocatedTaskResources{tg.Tasks[0].Name: {
		Cpu: structs.AllocatedCpuResources{CpuShares: 500}, Memory: structs.AllocatedMemoryResources{MemoryMB: 256}}}
	u.alloc.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, u.h.State.UpsertAllocs(structs.MsgTypeTestSetup, u.h.NextIndex(), []*structs.Allocation{u.alloc}))
	return u
}

func (u *vmUpdate) writeJob(job *structs.Job) {
	must.NoError(u.t, u.h.State.UpsertJob(structs.MsgTypeTestSetup, u.h.NextIndex(), nil, job))
	stored, err := u.h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(u.t, err)
	u.job = stored
}

func (u *vmUpdate) addNode(change func(*structs.Node)) *structs.Node {
	n := mock.Node()
	n.Attributes["driver.vm"] = "1"
	maps.Copy(n.Attributes, vmNodeAttributes)
	n.Drivers[structs.VMDriver] = &structs.DriverInfo{Detected: true, Healthy: true}
	change(n)
	must.NoError(u.t, n.ComputeClass())
	must.NoError(u.t, u.h.State.UpsertNode(structs.MsgTypeTestSetup, u.h.NextIndex(), n))
	return n
}

// update submits the job with a change, and returns the allocations that the plan stops and
// those that it writes to each node.
func (u *vmUpdate) update(change func(*structs.Job)) (stopped []*structs.Allocation, written map[string][]*structs.Allocation) {
	u.t.Helper()
	job := u.job.Copy()
	change(job)
	u.writeJob(job)
	eval := &structs.Evaluation{Namespace: job.Namespace, ID: uuid.Generate(), Priority: job.Priority, Type: job.Type,
		TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
	must.NoError(u.t, u.h.State.UpsertEvals(structs.MsgTypeTestSetup, u.h.NextIndex(), []*structs.Evaluation{eval}))
	factory := map[string]Factory{structs.JobTypeService: NewServiceScheduler, structs.JobTypeSystem: NewSystemScheduler,
		structs.JobTypeSysBatch: NewSysBatchScheduler}[job.Type]
	must.NoError(u.t, u.h.Process(factory, eval))
	if len(u.h.Plans) == 0 {
		return nil, nil
	}
	must.Len(u.t, 1, u.h.Plans)
	for _, allocs := range u.h.Plans[0].NodeUpdate {
		stopped = append(stopped, allocs...)
	}
	return stopped, u.h.Plans[0].NodeAllocation
}

func newTag(job *structs.Job) {
	job.TaskGroups[0].Tasks[0].Services = []*structs.Service{{Name: "vm", PortLabel: "", Tags: []string{uuid.Generate()}}}
}

// After a start of its agent a node has none of the attributes of the driver for a while, and a
// running VM goes on. A change of its job that does not touch the VM must not replace it.
func TestVM_UpdateInPlaceWithoutAttributes(t *testing.T) {
	ci.Parallel(t)
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeSystem, structs.JobTypeSysBatch} {
		for name, tc := range map[string]struct {
			job, update func(*structs.Job)
			replaced    bool
		}{
			"new tag": {func(*structs.Job) {}, newTag, false},
			"new constraint of the servers": {
				func(job *structs.Job) { job.TaskGroups[0].Constraints = nil },
				func(job *structs.Job) {
					job.TaskGroups[0].Constraints = []*structs.Constraint{isSet("driver.vm.pool.fast")}
				}, false},
			"constraint of the job": {
				func(job *structs.Job) { job.Constraints = append(job.Constraints, isSet("driver.vm.hypervisor.qemu")) }, newTag, false},
			"constraint of the task": {
				func(job *structs.Job) {
					job.TaskGroups[0].Tasks[0].Constraints = []*structs.Constraint{isSet("driver.vm.pool.fast")}
				}, newTag, false},
			"right side": {func(job *structs.Job) {
				job.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "1", RTarget: "${attr.driver.vm.pool.fast}", Operand: "="}}
			}, newTag, false},

			// All else that the author asks of the node counts.
			"another attribute": {func(*structs.Job) {}, func(job *structs.Job) {
				job.TaskGroups[0].Constraints = append(job.TaskGroups[0].Constraints, isSet("driver.vmware"))
			}, true},
			"another attribute, of the job": {
				func(job *structs.Job) { job.Constraints = append(job.Constraints, isSet("driver.vm.hypervisor.qemu")) },
				func(job *structs.Job) { job.Constraints = append(job.Constraints, isSet("gpu")) }, true},
			"meta": {func(*structs.Job) {}, func(job *structs.Job) {
				job.TaskGroups[0].Constraints = append(job.TaskGroups[0].Constraints,
					&structs.Constraint{LTarget: "${meta.driver.vm.zone}", Operand: structs.ConstraintAttributeIsSet})
			}, true},
			"another VM": {func(*structs.Job) {}, func(job *structs.Job) {
				job.TaskGroups[0].Tasks[0].Config = map[string]any{"pool": "slow"}
			}, true},
		} {
			t.Run(jobType+"/"+name, func(t *testing.T) {
				u := newVMUpdate(t, jobType, tc.job)
				if jobType == structs.JobTypeService {
					u.addNode(func(n *structs.Node) { // a place for a new one
						n.Attributes["driver.vmware"], n.Attributes["gpu"], n.Meta["driver.vm.zone"] = "1", "1", "1"
					})
				}
				stopped, written := u.update(tc.update)
				if tc.replaced {
					must.Len(t, 1, stopped)
					must.Eq(t, u.alloc.ID, stopped[0].ID)
					return
				}
				must.SliceEmpty(t, stopped)
				must.MapLen(t, 1, written)
				must.Len(t, 1, written[u.node.ID])
				must.Eq(t, u.alloc.ID, written[u.node.ID][0].ID)
				must.Eq(t, u.job.JobModifyIndex, u.h.Plans[0].Job.JobModifyIndex)
			})
		}
	}
}

// A new VM still goes only to a node that has the attributes, also if the node of a VM that is
// updated in the same evaluation is of the same class as others without them.
func TestVM_UpdateInPlaceLeavesNewOnesOut(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.Job){
		"constraint of the group": func(*structs.Job) {},
		"constraint of the job": func(job *structs.Job) {
			job.Constraints, job.TaskGroups[0].Constraints = append(job.Constraints, isSet("driver.vm.pool.fast")), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			u := newVMUpdate(t, structs.JobTypeService, change)
			for range 3 { // healthy, but without the pool
				same := u.addNode(func(n *structs.Node) {
					for name := range vmNodeAttributes {
						delete(n.Attributes, name)
					}
				})
				must.Eq(t, u.node.ComputedClass, same.ComputedClass)
			}
			stopped, written := u.update(func(job *structs.Job) { newTag(job); job.TaskGroups[0].Count = 2 })
			must.SliceEmpty(t, stopped)
			must.MapLen(t, 1, written)
			must.Len(t, 1, written[u.node.ID])
			must.Eq(t, u.alloc.ID, written[u.node.ID][0].ID)

			// The other one waits for a node of another class, which this one is when it is open.
			must.Len(t, 1, u.h.CreateEvals)
			blocked := u.h.CreateEvals[0]
			must.Eq(t, structs.EvalStatusBlocked, blocked.Status)
			if !blocked.EscapedComputedClass {
				must.Eq(t, map[string]bool{u.node.ComputedClass: false}, blocked.ClassEligibility)
			}
		})
	}
}

// What a node is for an update in place is not what its class is for a new allocation, and the
// other way round, in any order.
func TestVM_UpdateInPlaceIsNoAnswerForTheClass(t *testing.T) {
	ci.Parallel(t)
	pool := []*structs.Constraint{isSet("driver.vm.pool.fast")}
	for name, change := range map[string]func(*structs.Job){
		"constraint of the group": func(job *structs.Job) { job.TaskGroups[0].Constraints = pool },
		"constraint of the job":   func(job *structs.Job) { job.Constraints, job.TaskGroups[0].Constraints = pool, nil },
	} {
		for _, jobType := range []string{structs.JobTypeService, structs.JobTypeSystem} {
			t.Run(name+"/"+jobType, func(t *testing.T) {
				u := newVMUpdate(t, jobType, change)
				node := u.node.Copy()
				node.Drivers[structs.VMDriver].Healthy = true
				_, ctx := testContext(t)
				stack := Stack(NewGenericStack(false, ctx))
				if jobType == structs.JobTypeSystem {
					stack = NewSystemStack(false, ctx)
				}
				stack.SetJob(u.job)
				for _, inPlace := range []bool{true, false, true, false} {
					options := &SelectOptions{AllocName: u.alloc.Name}
					if inPlace {
						options.Update = u.alloc
					}
					stack.SetNodes([]*structs.Node{node})
					must.Eq(t, inPlace, stack.Select(u.job.TaskGroups[0], options) != nil)
				}
				must.Eq(t, map[string]bool{node.ComputedClass: false}, ctx.Eligibility().GetClasses())
			})
		}
	}
}
