// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestSystemSched_FilteredNodesWithKeptAllocs runs a system or sysbatch job
// whose constraint only one of two nodes meets, and checks when the
// evaluation reports the group as failed to place.
func TestSystemSched_FilteredNodesWithKeptAllocs(t *testing.T) {
	cases := []struct {
		name    string
		job     func() *structs.Job
		factory Factory
		// existing is the client status of the group's allocation on the
		// node that meets the constraint; "" for none.
		existing  string
		noMatch   bool // neither node meets the constraint
		wantFails bool
	}{
		{
			name: "system group runs on the node it may run on",
			job:  mock.SystemJob, factory: NewSystemScheduler,
			existing: structs.AllocClientStatusRunning,
		},
		{
			name: "sysbatch group finished on the node it may run on",
			job:  mock.SystemBatchJob, factory: NewSysBatchScheduler,
			existing: structs.AllocClientStatusComplete,
		},
		{
			name: "system group placed by this evaluation",
			job:  mock.SystemJob, factory: NewSystemScheduler,
		},
		{
			name: "no node meets the constraint",
			job:  mock.SystemJob, factory: NewSystemScheduler,
			noMatch: true, wantFails: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)

			match, other := mock.Node(), mock.Node()
			match.Meta["tier"] = "edge"
			other.Meta["tier"] = "core"
			if tc.noMatch {
				match.Meta["tier"] = "core"
			}
			// The class of a node depends on its meta, and the stack
			// caches feasibility by class.
			for _, n := range []*structs.Node{match, other} {
				if err := n.ComputeClass(); err != nil {
					t.Fatal(err)
				}
			}
			mustUpsertNode(t, h, match)
			mustUpsertNode(t, h, other)

			job := tc.job()
			job.Constraints = append(job.Constraints, &structs.Constraint{
				LTarget: "${meta.tier}", RTarget: "edge", Operand: "=",
			})
			if err := h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job); err != nil {
				t.Fatal(err)
			}
			stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
			if err != nil {
				t.Fatal(err)
			}

			if tc.existing != "" {
				a := mock.Alloc()
				a.Job = stored
				a.JobID = job.ID
				a.TaskGroup = job.TaskGroups[0].Name
				a.Name = structs.AllocName(job.Name, a.TaskGroup, 0)
				a.NodeID = match.ID
				a.ClientStatus = tc.existing
				mustUpsertAllocs(t, h, a)
			}

			eval := &structs.Evaluation{
				Namespace: job.Namespace, ID: uuid.Generate(), Priority: job.Priority,
				TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID,
				Status: structs.EvalStatusPending, Type: job.Type, AnnotatePlan: true,
			}
			if err := h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}); err != nil {
				t.Fatal(err)
			}
			if err := h.Process(tc.factory, eval); err != nil {
				t.Fatal(err)
			}

			// The allocation the group has stays where it is.
			for _, plan := range h.Plans {
				if stops := plan.NodeUpdate[match.ID]; len(stops) != 0 {
					t.Fatalf("allocation on the matching node stopped: %q", stops[0].DesiredDescription)
				}
			}

			if len(h.Evals) != 1 {
				t.Fatalf("%d evaluation updates, want 1", len(h.Evals))
			}
			_, failed := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
			if failed != tc.wantFails {
				t.Fatalf("group reported failed = %v, want %v (failed: %v)",
					failed, tc.wantFails, h.Evals[0].FailedTGAllocs)
			}
		})
	}
}
