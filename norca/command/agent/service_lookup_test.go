// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// lookupTestJob is a job of one group with one mock driver task; the caller
// adds the services, the lookup and the template.
func lookupTestJob(id string, count int) (*api.Job, *api.TaskGroup, *api.Task) {
	task := &api.Task{
		Name:   "app",
		Driver: "mock_driver",
		Config: map[string]any{"run_for": "10m"},
		Resources: &api.Resources{
			CPU:      pointer.Of(100),
			MemoryMB: pointer.Of(64),
		},
	}
	group := &api.TaskGroup{
		Name:     pointer.Of("g"),
		Count:    pointer.Of(count),
		Networks: []*api.NetworkResource{{DynamicPorts: []api.Port{{Label: "http"}}}},
		// a failed task stays failed, so the test sees the hook error
		RestartPolicy:    &api.RestartPolicy{Attempts: pointer.Of(0), Mode: pointer.Of("fail")},
		ReschedulePolicy: &api.ReschedulePolicy{Attempts: pointer.Of(0), Unlimited: pointer.Of(false)},
		Tasks:            []*api.Task{task},
	}
	job := &api.Job{
		ID:          pointer.Of(id),
		Name:        pointer.Of(id),
		Type:        pointer.Of("service"),
		Datacenters: []string{"dc1"},
		TaskGroups:  []*api.TaskGroup{group},
	}
	return job, group, task
}

// lookupConsumer is a job whose task waits for service p and writes the
// value of ${service.p.addresses} into local/addrs.txt.
func lookupConsumer(id string, min int, timeout time.Duration) *api.Job {
	job, _, task := lookupTestJob(id, 1)
	task.ServiceLookups = []*api.ServiceLookup{{
		Label:   "p",
		Service: "p",
		Min:     pointer.Of(min),
		Timeout: pointer.Of(timeout),
	}}
	task.Env = map[string]string{"ADDRS": "${service.p.addresses}"}
	task.Templates = []*api.Template{{
		EmbeddedTmpl: pointer.Of(`{{ env "ADDRS" }}`),
		DestPath:     pointer.Of("local/addrs.txt"),
	}}
	return job
}

// firstAlloc returns the only allocation of the job once there is one.
func firstAlloc(t *testing.T, client *api.Client, jobID string) *api.Allocation {
	t.Helper()
	var alloc *api.Allocation
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			stubs, _, err := client.Jobs().Allocations(jobID, true, nil)
			if err != nil {
				return err
			}
			if len(stubs) != 1 {
				return fmt.Errorf("%d allocations of %s", len(stubs), jobID)
			}
			alloc, _, err = client.Allocations().Info(stubs[0].ID, nil)
			return err
		}),
		wait.Timeout(60*time.Second),
		wait.Gap(250*time.Millisecond),
	))
	return alloc
}

// taskEvents returns the events of the task "app" of the allocation.
func taskEvents(t *testing.T, client *api.Client, allocID string) (string, []*api.TaskEvent) {
	t.Helper()
	alloc, _, err := client.Allocations().Info(allocID, nil)
	must.NoError(t, err)
	state := alloc.TaskStates["app"]
	if state == nil {
		return "", nil
	}
	return state.State, state.Events
}

// TestAgent_ServiceLookupWaitsForProducer runs a consumer whose task waits for
// three healthy instances of a service produced by another job: the task
// stays pending with a Service event, starts once the three producers run and
// sees their three addresses; a consumer asking for four instances fails with
// the timeout text.
func TestAgent_ServiceLookupWaitsForProducer(t *testing.T) {
	ci.Parallel(t)
	ci.SkipWithoutMount(t) // the tasks must run to register their services

	httpTest(t, nil, func(s *TestAgent) {
		client := s.Client()

		// the consumers are registered first: no producer exists yet
		_, _, err := client.Jobs().Register(lookupConsumer("consumer", 3, 5*time.Minute), nil)
		must.NoError(t, err)
		_, _, err = client.Jobs().Register(lookupConsumer("consumer-4", 4, 2*time.Second), nil)
		must.NoError(t, err)

		consumer := firstAlloc(t, client, "consumer")
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error {
				state, events := taskEvents(t, client, consumer.ID)
				if state != "pending" {
					return fmt.Errorf("task state %q", state)
				}
				for _, e := range events {
					if e.Type == "Service" && strings.Contains(e.DisplayMessage, "waiting for p: 0 of 3 healthy") {
						return nil
					}
				}
				return fmt.Errorf("no waiting event yet: %d events", len(events))
			}),
			wait.Timeout(60*time.Second),
			wait.Gap(250*time.Millisecond),
		))

		// the consumer asking for four instances times out
		consumer4 := firstAlloc(t, client, "consumer-4")
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error {
				state, events := taskEvents(t, client, consumer4.ID)
				for _, e := range events {
					if e.Type == "Task hook failed" && strings.Contains(e.DisplayMessage, "of 4 healthy within 2s") {
						if state != "dead" {
							return fmt.Errorf("task state %q after the hook failure", state)
						}
						return nil
					}
				}
				return fmt.Errorf("no timeout event yet in state %q", state)
			}),
			wait.Timeout(60*time.Second),
			wait.Gap(250*time.Millisecond),
		))

		// three producers of a group service without checks: ready once running
		producer, group, _ := lookupTestJob("producer", 3)
		group.Services = []*api.Service{{Name: "p", PortLabel: "http", Provider: "nomad"}}
		_, _, err = client.Jobs().Register(producer, nil)
		must.NoError(t, err)

		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error {
				state, _ := taskEvents(t, client, consumer.ID)
				if state != "running" {
					return fmt.Errorf("consumer task state %q", state)
				}
				return nil
			}),
			wait.Timeout(60*time.Second),
			wait.Gap(250*time.Millisecond),
		))

		// the task environment holds the three addresses of the producers
		regs, _, err := client.Services().Get("p", nil)
		must.NoError(t, err)
		must.Len(t, 3, regs)
		want := map[string]bool{}
		for _, r := range regs {
			want[fmt.Sprintf("%s:%d", r.Address, r.Port)] = true
		}

		var got string
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error {
				r, err := client.AllocFS().Cat(consumer, "app/local/addrs.txt", nil)
				if err != nil {
					return err
				}
				defer r.Close()
				data, err := io.ReadAll(r)
				if err != nil {
					return err
				}
				got = string(data)
				if got == "" {
					return fmt.Errorf("addrs.txt is empty")
				}
				return nil
			}),
			wait.Timeout(60*time.Second),
			wait.Gap(250*time.Millisecond),
		))
		addrs := strings.Split(got, ",")
		must.Len(t, 3, addrs, must.Sprintf("addresses %q", got))
		for _, a := range addrs {
			must.True(t, want[a], must.Sprintf("address %q is not a producer address of %v", a, want))
		}
	})
}
