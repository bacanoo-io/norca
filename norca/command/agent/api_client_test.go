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

// The calls that collect garbage on a client node work through an agent.
func TestAPIClient_CollectGarbage(t *testing.T) {
	ci.Parallel(t)
	ci.SkipWithoutMount(t) // the task must run

	httpTest(t, nil, func(s *TestAgent) {
		client := s.Client()
		nodeID := s.client.NodeID()
		for _, collect := range []struct {
			name string
			do   func(alloc *api.Allocation) error
		}{
			{name: "allocations-gc", do: func(a *api.Allocation) error { return client.Allocations().GC(a, nil) }},
			{name: "nodes-gcalloc", do: func(a *api.Allocation) error { return client.Nodes().GcAlloc(a.ID, nil) }},
			{name: "nodes-gc", do: func(a *api.Allocation) error { return client.Nodes().GC(nodeID, nil) }},
		} {
			job, _, task := lookupTestJob(collect.name, 1)
			job.Type = pointer.Of("batch")
			job.TaskGroups[0].ReschedulePolicy = nil
			task.Config = map[string]any{"run_for": "1ms"}
			_, _, err := client.Jobs().Register(job, nil)
			must.NoError(t, err)
			alloc := waitAllocStatus(t, client, firstAlloc(t, client, collect.name).ID, "complete", time.Minute)

			_, _, err = client.AllocFS().Stat(alloc, "/", nil)
			must.NoError(t, err)

			must.NoError(t, collect.do(alloc), must.Sprint(collect.name))
			must.Wait(t, wait.InitialSuccess(
				wait.ErrorFunc(func() error {
					if _, _, err := client.AllocFS().Stat(alloc, "/", nil); err == nil {
						return fmt.Errorf("%s: the files of the allocation are still there", collect.name)
					}
					return nil
				}),
				wait.Timeout(time.Minute),
				wait.Gap(100*time.Millisecond),
			))
		}
	})
}

// The word "status" after the name of a network policy is not a part of the
// name, and one in the name is not that word.
func TestAPIClient_NetworkPolicyNames(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		policies := s.Client().NetworkPolicies()
		rules := []*api.NetworkPolicyRule{{Name: "r", Action: "allow", Peers: []*api.NetworkPolicyPeer{{CIDR: []string{"10.0.0.0/8"}}}}}
		_, err := policies.Register(&api.NetworkPolicy{Name: "web", Ingress: rules}, nil)
		must.NoError(t, err)
		_, err = policies.AdminRegister(&api.AdminNetworkPolicy{Name: "web", Priority: 10, Ingress: rules}, nil)
		must.NoError(t, err)

		_, _, err = policies.Status("web", nil)
		must.NoError(t, err)
		_, _, err = policies.AdminStatus("web", nil)
		must.NoError(t, err)

		_, _, err = policies.Info("web/status", nil)
		must.ErrorContains(t, err, "network policy not found")
		_, _, err = policies.AdminInfo("web/status", nil)
		must.ErrorContains(t, err, "network policy not found")
	})
}
