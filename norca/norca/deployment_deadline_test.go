// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// A healthy allocation of a rolling update is lost. The number of healthy ones
// reaches the count with the others, but the replacement does not get healthy. The
// deployment fails at its progress deadline, and the job goes back to the version
// before.
func TestDeployment_DeadlineAfterLostHealthy(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()
	for range 10 { // no client reports what stopped, so that keeps its node
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, gateNextIndex(t, store), mock.Node()))
	}

	job := mock.Job()
	job.Constraints = append(job.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
	tg := job.TaskGroups[0]
	tg.Count, tg.Tasks[0].KillTimeout = 3, time.Second
	tg.Update = structs.DefaultUpdateStrategy.Copy()
	tg.Update.MaxParallel, tg.Update.AutoRevert = 3, true
	tg.Update.MinHealthyTime, tg.Update.HealthyDeadline, tg.Update.ProgressDeadline = time.Second, 2*time.Second, 3*time.Second

	// live waits until the version has three allocations that run
	live := func(version uint64) (allocs []*structs.Allocation) {
		t.Helper()
		testutil.WaitForResult(func() (bool, error) {
			allocs = nil
			all, err := store.AllocsByJob(nil, job.Namespace, job.ID, true)
			for _, a := range all {
				if a.Job.Version == version && !a.TerminalStatus() {
					allocs = append(allocs, a)
				}
			}
			return len(allocs) == 3, err
		}, func(err error) { t.Fatalf("version %d has %d allocations: %v", version, len(allocs), err) })
		return allocs
	}
	report := func(healthy bool, allocs ...*structs.Allocation) {
		t.Helper()
		var updates []*structs.Allocation
		for _, a := range allocs {
			a = a.Copy()
			a.ClientStatus = structs.AllocClientStatusRunning
			if healthy {
				a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: time.Now()}
			}
			updates = append(updates, a)
		}
		must.NoError(t, store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, gateNextIndex(t, store), updates))
	}
	status := func(want string) func(*structs.Deployment) bool {
		return func(d *structs.Deployment) bool { return d.Status == want }
	}

	v0 := registerGateJob(t, s, job, "")
	report(true, live(v0.Version)...)
	waitDeploymentOf(t, s, v0, v0.Version, status(structs.DeploymentStatusSuccessful))

	next := v0.Copy()
	next.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "1"}
	v1 := registerGateJob(t, s, next, "")
	allocs := live(v1.Version)
	report(true, allocs[0], allocs[1])

	must.NoError(t, s.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{
		NodeID: allocs[1].NodeID, Status: structs.NodeStatusDown, WriteRequest: structs.WriteRequest{Region: "global"},
	}, &structs.NodeUpdateResponse{}))
	for _, a := range live(v1.Version) {
		switch a.ID {
		case allocs[0].ID:
		case allocs[2].ID:
			report(true, a)
		default:
			report(false, a)
		}
	}
	d := waitDeploymentOf(t, s, v1, v1.Version, status(structs.DeploymentStatusFailed))
	must.StrContains(t, d.StatusDescription, structs.DeploymentStatusDescriptionProgressDeadline)
	must.Eq(t, 3, d.TaskGroups["web"].HealthyAllocs)

	reverted, err := store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, v1.Version+1, reverted.Version)
	must.Eq(t, v0.TaskGroups[0].Tasks[0].Env, reverted.TaskGroups[0].Tasks[0].Env)
}
