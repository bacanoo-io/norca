// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// The task of a system job fails on its node, and the restart block allows no restart. The
// servers place a new allocation on the node after the first wait, without any other event.
func TestClient_SystemJobIsTriedAgain(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanupS1 := testServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)
	c1, cleanupC1 := TestClient(t, func(c *config.Config) { c.RPCHandler = s1 })
	defer cleanupC1()
	waitTilNodeReady(c1, t)

	job := mock.SystemJob()
	job.Constraints = nil
	group := job.TaskGroups[0]
	group.Constraints = nil
	group.RestartPolicy = &structs.RestartPolicy{Attempts: 0, Interval: time.Minute, Delay: time.Second, Mode: structs.RestartPolicyModeFail}
	task := group.Tasks[0]
	task.Driver = "mock_driver"
	task.Config = map[string]any{"run_for": "100ms", "exit_code": 1}
	task.RestartPolicy = group.RestartPolicy
	task.Services = nil
	task.Resources = &structs.Resources{CPU: 100, MemoryMB: 64}
	must.NoError(t, s1.RPC("Job.Register", &structs.JobRegisterRequest{Job: job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &structs.JobRegisterResponse{}))

	// attempts waits until n allocations of the job have failed.
	attempts := func(n int, timeout time.Duration) map[string]*structs.Allocation {
		t.Helper()
		byPrevious := map[string]*structs.Allocation{}
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			allocs, err := s1.State().AllocsByJob(nil, job.Namespace, job.ID, true)
			if err != nil {
				return err
			}
			failed := 0
			for _, a := range allocs {
				byPrevious[a.PreviousAllocation] = a
				if a.ClientStatus == structs.AllocClientStatusFailed {
					failed++
				}
			}
			if len(allocs) != n || failed != n {
				return fmt.Errorf("%d allocations, %d of them failed, want %d", len(allocs), failed, n)
			}
			return nil
		}), wait.Timeout(timeout), wait.Gap(100*time.Millisecond)))
		return byPrevious
	}
	first := attempts(1, 20*time.Second)[""]
	must.NotNil(t, first)
	second := attempts(2, structs.SystemJobReschedulePolicy.Delay+20*time.Second)[first.ID]
	must.NotNil(t, second)
	must.Eq(t, first.NodeID, second.NodeID)
	must.Len(t, 1, second.RescheduleTracker.Events)
	waited := time.Unix(0, second.CreateTime).Sub(first.LastEventTime())
	must.GreaterEq(t, structs.SystemJobReschedulePolicy.Delay-time.Second, waited)
}
