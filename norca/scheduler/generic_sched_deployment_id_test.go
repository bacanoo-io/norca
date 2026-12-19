// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-version"
)

// refusingPlanner applies no plan: each result only asks for a state
// refresh, the answer of the plan applier to a plan it cannot apply. It
// keeps the evaluation updates.
type refusingPlanner struct {
	h     *Harness
	evals []*structs.Evaluation
}

func (p *refusingPlanner) SubmitPlan(*structs.Plan) (*structs.PlanResult, State, error) {
	return &structs.PlanResult{RefreshIndex: p.h.NextIndex()}, p.h.Snapshot(), nil
}

func (p *refusingPlanner) UpdateEval(eval *structs.Evaluation) error {
	p.evals = append(p.evals, eval)
	return nil
}

func (p *refusingPlanner) CreateEval(*structs.Evaluation) error  { return nil }
func (p *refusingPlanner) ReblockEval(*structs.Evaluation) error { return nil }
func (p *refusingPlanner) ServersMeetMinimumVersion(*version.Version, bool) bool {
	return true
}

// TestGenericSched_EvalNamesSavedDeployment checks the deployment ID an
// evaluation records when its status is set.
func TestGenericSched_EvalNamesSavedDeployment(t *testing.T) {
	cases := []struct {
		name string
		// stored puts a deployment of the job's version in the state
		// before the evaluation.
		stored  bool
		refused bool
		// want is "stored", "planned" (the one the plan made) or "".
		want string
	}{
		{name: "plans refused, no deployment before", refused: true, want: ""},
		{name: "plans refused, deployment before", stored: true, refused: true, want: "stored"},
		{name: "plan applied", want: "planned"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			for range 2 {
				mustUpsertNode(t, h, mock.Node())
			}
			job := mock.Job()
			job.TaskGroups[0].Count = 2
			update := *structs.DefaultUpdateStrategy
			job.TaskGroups[0].Update = &update
			if err := h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job); err != nil {
				t.Fatal(err)
			}

			var stored *structs.Deployment
			if tc.stored {
				stored = structs.NewDeployment(job, job.Priority)
				stored.TaskGroups[job.TaskGroups[0].Name] = &structs.DeploymentState{DesiredTotal: 2}
				if err := h.State.UpsertDeployment(h.NextIndex(), stored); err != nil {
					t.Fatal(err)
				}
			}

			eval := &structs.Evaluation{
				Namespace: job.Namespace, ID: uuid.Generate(), Priority: job.Priority,
				TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID,
				Status: structs.EvalStatusPending, Type: structs.JobTypeService,
			}
			if err := h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}); err != nil {
				t.Fatal(err)
			}

			var updates []*structs.Evaluation
			if tc.refused {
				planner := &refusingPlanner{h: h}
				sched := NewServiceScheduler(testlog.HCLogger(t), nil, h.Snapshot(), planner)
				if err := sched.Process(eval); err != nil {
					t.Fatal(err)
				}
				updates = planner.evals
			} else {
				if err := h.Process(NewServiceScheduler, eval); err != nil {
					t.Fatal(err)
				}
				updates = h.Evals
			}
			if len(updates) != 1 {
				t.Fatalf("%d evaluation updates, want 1", len(updates))
			}
			got := updates[0].DeploymentID
			if tc.refused && updates[0].Status != structs.EvalStatusFailed {
				t.Fatalf("evaluation status %q, want %q", updates[0].Status, structs.EvalStatusFailed)
			}

			var want string
			switch tc.want {
			case "stored":
				want = stored.ID
			case "planned":
				latest, err := h.State.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
				if err != nil || latest == nil {
					t.Fatalf("no deployment saved: %v", err)
				}
				want = latest.ID
			}
			if got != want {
				t.Fatalf("evaluation names deployment %q, want %q", got, want)
			}
			if got != "" {
				if d, err := h.State.DeploymentByID(nil, got); err != nil || d == nil {
					t.Fatalf("evaluation names deployment %q the state does not have", got)
				}
			}
		})
	}
}
