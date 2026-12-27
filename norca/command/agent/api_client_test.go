// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// waitAllocStatus waits until the client reports the status for the allocation.
func waitAllocStatus(t *testing.T, client *api.Client, allocID, status string, timeout time.Duration) *api.Allocation {
	t.Helper()
	var alloc *api.Allocation
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() (err error) {
			if alloc, _, err = client.Allocations().Info(allocID, nil); err != nil {
				return err
			}
			if alloc.ClientStatus != status {
				return fmt.Errorf("the allocation is %s, not %s", alloc.ClientStatus, status)
			}
			return nil
		}),
		wait.Timeout(timeout),
		wait.Gap(100*time.Millisecond),
	))
	return alloc
}

// The option not to wait for the shutdown_delay goes from the API client to the
// client node, for the delay of the group and for that of the task.
func TestAPIClient_StopWithoutShutdownDelay(t *testing.T) {
	ci.Parallel(t)
	ci.SkipWithoutMount(t) // the task must run

	httpTest(t, nil, func(s *TestAgent) {
		client := s.Client()
		job, group, task := lookupTestJob("slow-stop", 1)
		group.ShutdownDelay = pointer.Of(10 * time.Minute)
		task.ShutdownDelay = 10 * time.Minute
		_, _, err := client.Jobs().Register(job, nil)
		must.NoError(t, err)
		// The agent waits for the delay of the replacement when it shuts down.
		defer func() {
			_, _, err := client.Jobs().DeregisterOpts("slow-stop", &api.DeregisterOptions{NoShutdownDelay: true}, nil)
			must.NoError(t, err)
			stubs, _, err := client.Jobs().Allocations("slow-stop", true, nil)
			must.NoError(t, err)
			for _, stub := range stubs {
				waitAllocStatus(t, client, stub.ID, "complete", time.Minute)
			}
		}()
		alloc := waitAllocStatus(t, client, firstAlloc(t, client, "slow-stop").ID, "running", time.Minute)

		_, err = client.Allocations().Stop(alloc, &api.QueryOptions{Params: map[string]string{"no_shutdown_delay": "true"}})
		must.NoError(t, err)
		alloc = waitAllocStatus(t, client, alloc.ID, "complete", time.Minute)

		var events []string
		for _, e := range alloc.TaskStates["app"].Events {
			events = append(events, e.Type)
		}
		must.SliceContains(t, events, "Skipping shutdown delay")
	})
}
