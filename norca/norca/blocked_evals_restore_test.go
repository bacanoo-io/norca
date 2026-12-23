// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// What a job waits for happens while no tracker is on, as around a change of the leader.
// The restored evaluation is tried again. When something else happened it is not.
func TestBlockedEvals_ChangedBeforeRestore(t *testing.T) {
	ci.Parallel(t)

	oversubscription := func(w *waitServer, on bool) {
		w.setConfig(func(c *structs.SchedulerConfiguration) { c.MemoryOversubscriptionEnabled = on })
	}
	// ofPool registers the node in a node pool with a setting of its own.
	ofPool := func(w *waitServer, on bool) {
		w.apply(structs.NodePoolUpsertRequestType, &structs.NodePoolUpsertRequest{NodePools: []*structs.NodePool{{
			Name: "over", SchedulerConfiguration: &structs.NodePoolSchedulerConfiguration{MemoryOversubscriptionEnabled: &on}}}})
		if w.node.NodePool != "over" {
			w.node = w.node.Copy()
			w.node.NodePool = "over"
			testRegisterNode(w.t, w.s, w.node)
		}
	}
	// memoryMax returns a job that waits for the memory_max of its quota.
	memoryMax := func(w *waitServer) *structs.Job {
		w.apply(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{{Name: "q",
			Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{MemoryMaxMB: 1000}, Allocations: pointer.Of(5)}}}}})
		w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "team", Quota: "q"}}})
		job := affJob("large")
		job.Namespace, job.NodePool = "team", w.node.NodePool
		job.TaskGroups[0].Tasks[0].Resources.MemoryMB, job.TaskGroups[0].Tasks[0].Resources.MemoryMaxMB = 500, 2000
		return job
	}
	// neighbours registers a second node in the rack of the first one, and a job with
	// the app "db" that runs there. It returns a job that a rule keeps out of the rack.
	neighbours := func(w *waitServer) *structs.Job {
		other := mock.Node()
		w.node = w.node.Copy()
		for node, role := range map[*structs.Node]string{w.node: "web", other: "db"} {
			node.Meta["role"], node.Meta["rack"] = role, "r1"
			must.NoError(w.t, node.ComputeClass())
			w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
		}
		on := func(job *structs.Job, role string) *structs.Job {
			job.Constraints = []*structs.Constraint{{LTarget: "${meta.role}", RTarget: role, Operand: "="}}
			return job
		}
		for _, app := range []string{"db", "cache"} {
			job := on(affJob(app), "db")
			job.ID = app
			job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
			for _, task := range job.TaskGroups[0].Tasks {
				task.Meta = map[string]string{"app": "task"} // not touched by the meta of the job
			}
			w.register(job)
			w.placed(job)
		}
		job := on(affJob("web"), "web")
		job.TaskGroups[0].Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${meta.rack}", Required: true}}
		return job
	}
	// end reports the allocation of the job as complete.
	end := func(w *waitServer, jobID string) {
		done := affLiveAllocs(w.t, w.s, &structs.Job{ID: jobID, Namespace: structs.DefaultNamespace})[0].Copy()
		done.ClientStatus = structs.AllocClientStatusComplete
		w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{done}})
	}

	for name, tc := range map[string]struct {
		waiting func(w *waitServer) *structs.Job // made ready to be registered
		other   func(w *waitServer)              // something that it does not wait for
		change  func(w *waitServer)              // what it waits for
	}{
		"colocate": {
			waiting: func(w *waitServer) *structs.Job {
				job := affJob("web")
				job.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
					Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
				return job
			},
			other: func(w *waitServer) {
				w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "team"}}})
				db := affJob("db")
				db.Namespace = "team"
				w.register(db)
				w.placed(db)
			},
			change: func(w *waitServer) {
				db := affJob("db")
				w.register(db)
				w.placed(db)
			},
		},
		"preemption": {
			waiting: func(w *waitServer) *structs.Job {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig = structs.PreemptionConfig{} })
				low, high := affJob("low"), affJob("high")
				low.Priority, high.Priority = 20, 80
				for _, job := range []*structs.Job{low, high} {
					job.TaskGroups[0].Tasks[0].Resources.CPU = 3000 // of 3900 MHz
				}
				w.register(low)
				w.placed(low)
				return high
			},
			other: func(w *waitServer) {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.BatchSchedulerEnabled = true })
			},
			change: func(w *waitServer) {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.ServiceSchedulerEnabled = true })
			},
		},
		"memory_max": {
			waiting: func(w *waitServer) *structs.Job {
				oversubscription(w, true)
				return memoryMax(w)
			},
			other: func(w *waitServer) {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.SchedulerAlgorithm = structs.SchedulerAlgorithmSpread })
			},
			change: func(w *waitServer) { oversubscription(w, false) },
		},
		"memory_max of a node pool": {
			waiting: func(w *waitServer) *structs.Job {
				oversubscription(w, true)
				ofPool(w, true)
				return memoryMax(w)
			},
			other:  func(w *waitServer) { ofPool(w, true) },
			change: func(w *waitServer) { ofPool(w, false) },
		},
		"end of a neighbour": {
			waiting: neighbours,
			other:   func(w *waitServer) { end(w, "cache") },
			change:  func(w *waitServer) { end(w, "db") },
		},
		"new meta of a neighbour": {
			waiting: neighbours,
			other:   func(w *waitServer) {},
			change: func(w *waitServer) {
				db := affJob("other")
				db.ID = "db"
				db.Constraints = []*structs.Constraint{{LTarget: "${meta.role}", RTarget: "db", Operand: "="}}
				db.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
				for _, task := range db.TaskGroups[0].Tasks {
					task.Meta = map[string]string{"app": "task"}
				}
				before := affLiveAllocs(w.t, w.s, db)
				w.register(db)
				w.settled(db)
				after := affLiveAllocs(w.t, w.s, db)
				must.Len(w.t, 1, after)
				must.Eq(w.t, before[0].ID, after[0].ID, must.Sprint("not updated in place"))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			w := newWaitServer(t)
			job := tc.waiting(w)
			w.register(job)
			w.blocked()

			// One that is tried again is written again when it blocks.
			index := w.s.blockedEvals.Evals()[0].ModifyIndex
			w.whileOff(func() { tc.other(w) })
			w.blocked()
			w.sleepsOn(func() {})
			must.Eq(t, index, w.s.blockedEvals.Evals()[0].ModifyIndex, must.Sprint("tried for nothing"))

			w.whileOff(func() { tc.change(w) })
			w.placed(job)
		})
	}
}
