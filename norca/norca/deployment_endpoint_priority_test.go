// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestDeploymentEndpoint_EvalPriority registers versions of a job, some with a
// priority for their evaluations. The deployment remembers it, so the
// evaluations that carry the deployment on have it as well: a rollout that is
// urgent does not wait behind others after its first step.
func TestDeploymentEndpoint_EvalPriority(t *testing.T) {
	ci.Parallel(t)
	w := newWaitServer(t)

	job := affJob("web")
	job.Priority = 13
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.TaskGroups[0].Update.Canary = 1
	write := structs.WriteRequest{Region: "global", Namespace: job.Namespace}

	// deploy registers the next version, and returns its deployment and the
	// allocation that the deployment placed.
	deploy := func(release string, priority int) (*structs.Deployment, *structs.Allocation) {
		t.Helper()
		next := job.Copy()
		next.Meta = map[string]string{"release": release}
		var resp structs.JobRegisterResponse
		must.NoError(t, w.s.RPC("Job.Register", &structs.JobRegisterRequest{
			Job: next, EvalPriority: priority, WriteRequest: write,
		}, &resp))

		var deployment *structs.Deployment
		var alloc *structs.Allocation
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			stored, err := w.s.State().JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			deployment, err = w.s.State().LatestDeploymentByJobID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			if deployment == nil || deployment.JobVersion != stored.Version {
				return fmt.Errorf("version %d has no deployment: %v", stored.Version, deployment)
			}
			allocs, err := w.s.State().AllocsByDeployment(nil, deployment.ID)
			must.NoError(t, err)
			if len(allocs) != 1 {
				return fmt.Errorf("the deployment has %d allocations, not 1", len(allocs))
			}
			alloc = allocs[0]
			return nil
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
		return deployment, alloc
	}
	// change calls the endpoint, and checks the evaluation that it made.
	change := func(method string, req any, d *structs.Deployment, priority int) {
		t.Helper()
		var resp structs.DeploymentUpdateResponse
		must.NoError(t, w.s.RPC(method, req, &resp))
		eval, err := w.s.State().EvalByID(nil, resp.EvalID)
		must.NoError(t, err)
		must.NotNil(t, eval, must.Sprintf("%s made no evaluation", method))
		must.Eq(t, structs.EvalTriggerDeploymentWatcher, eval.TriggeredBy)
		must.Eq(t, d.ID, eval.DeploymentID)
		must.Eq(t, priority, eval.Priority, must.Sprint(method))
		// The deployment of the next version gets the priority of the evaluation
		// that creates it, so this one must be done before.
		w.settled(job)
	}
	healthy := func(d *structs.Deployment, alloc *structs.Allocation) *structs.DeploymentAllocHealthRequest {
		return &structs.DeploymentAllocHealthRequest{
			DeploymentID: d.ID, HealthyAllocationIDs: []string{alloc.ID}, WriteRequest: write,
		}
	}

	first, alloc := deploy("first", 80)
	change("Deployment.SetAllocHealth", healthy(first, alloc), first, 80)

	// The second version has a canary, and a priority below the one of the job.
	second, canary := deploy("second", 7)
	change("Deployment.SetAllocHealth", healthy(second, canary), second, 7)
	change("Deployment.Promote", &structs.DeploymentPromoteRequest{
		DeploymentID: second.ID, All: true, WriteRequest: write,
	}, second, 7)

	// The third has none, and gets the one of the job, not of a version before.
	third, _ := deploy("third", 0)
	change("Deployment.Fail", &structs.DeploymentFailRequest{DeploymentID: third.ID, WriteRequest: write}, third, 13)
}
