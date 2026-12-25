// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Without interrupted = "fail" a batch allocation that ended without the servers has failed when
// its client says so, whatever failed in it: it uses an attempt after the delay, and the
// new one knows the old one's node. The states of the tasks are those of real clients.
func TestBatchSched_EndsByDefault(t *testing.T) {
	ci.Parallel(t)
	var ends []struct {
		Name, Work, Client string
		Tasks              []struct {
			Name, Hook, State                string
			Sidecar, Leader, Started, Failed bool
			Events                           []string
		}
	}
	raw, err := os.ReadFile("../norca/structs/testdata/task_ends.json")
	must.NoError(t, err)
	must.NoError(t, json.Unmarshal(raw, &ends))
	policies := map[string]*structs.ReschedulePolicy{
		"no attempts":        {},
		"1 attempt":          {Attempts: 1, Interval: 24 * time.Hour, DelayFunction: "constant"},
		"1 attempt, later":   {Attempts: 1, Interval: 24 * time.Hour, DelayFunction: "constant", Delay: time.Hour},
		"unlimited":          {Unlimited: true, DelayFunction: "constant"},
		"unlimited, in time": {Unlimited: true, DelayFunction: "constant", Delay: time.Hour},
	}
	for _, end := range ends {
		for kind, policy := range policies {
			t.Run(end.Name+", "+kind, func(t *testing.T) {
				ci.Parallel(t)
				b := newBatchStop(t, func(tg *structs.TaskGroup) {
					tg.ReschedulePolicy = policy
					tg.StopAfterClientDisconnect = pointer.Of(time.Minute)
					first := tg.Tasks[0]
					tg.Tasks = nil
					for _, told := range end.Tasks {
						task := first.Copy()
						task.Name, task.Leader = told.Name, told.Leader
						if told.Hook != "" {
							task.Lifecycle = &structs.TaskLifecycleConfig{Hook: told.Hook, Sidecar: told.Sidecar}
						}
						if len(tg.Tasks) > 0 {
							task.Resources = &structs.Resources{CPU: 10, MemoryMB: 10}
						}
						tg.Tasks = append(tg.Tasks, task)
					}
				})
				b.addNode()
				b.addNode()
				web1 := b.at(1)
				states := map[string]*structs.TaskState{}
				for _, told := range end.Tasks {
					state := &structs.TaskState{State: told.State, Failed: told.Failed, FinishedAt: time.Now()}
					if told.Started {
						state.StartedAt = time.Now()
					}
					for _, kind := range told.Events {
						event := structs.NewTaskEvent(kind)
						if code, ok := strings.CutPrefix(kind, structs.TaskTerminated+" "); ok {
							event = structs.NewTaskEvent(structs.TaskTerminated)
							_, err := fmt.Sscan(code, &event.ExitCode)
							must.NoError(t, err)
						}
						state.Events = append(state.Events, event)
					}
					states[told.Name] = state
				}
				b.report(web1, end.Client, states)
				created := len(b.h.CreateEvals)
				b.eval()
				waits := len(b.h.CreateEvals) - created
				b.eval()

				old, err := b.h.State.AllocByID(nil, web1.ID)
				must.NoError(t, err)
				allocs, err := b.h.State.AllocsByJob(nil, b.job.Namespace, b.job.ID, true)
				must.NoError(t, err)
				var next *structs.Allocation
				for _, a := range allocs {
					if a.Name == web1.Name && a.ID != web1.ID {
						must.Nil(t, next)
						next = a
					}
				}
				switch {
				case end.Client == structs.AllocClientStatusFailed && policy.Delay > 0:
					must.Nil(t, next)
					must.Eq(t, 1, waits)
					must.False(t, b.h.CreateEvals[created].WaitUntil.Before(time.Now().Add(50*time.Minute)))
				case end.Client == structs.AllocClientStatusFailed && (policy.Unlimited || policy.Attempts > 0):
					must.NotNil(t, next)
					must.Len(t, 1, next.RescheduleTracker.Events)
					must.Eq(t, web1.NodeID, next.RescheduleTracker.Events[0].PrevNodeID)
					must.NotEq(t, web1.NodeID, next.NodeID)
					must.Eq(t, 0, waits)
				case end.Client == structs.AllocClientStatusFailed || end.Work == "done":
					must.Nil(t, next)
					must.Eq(t, 0, waits)
					must.Eq(t, structs.AllocDesiredStatusRun, old.DesiredStatus)
				default:
					must.NotNil(t, next)
					must.Nil(t, next.RescheduleTracker)
					must.Eq(t, 0, waits)
					must.Eq(t, allocStoppedByClient, old.DesiredDescription)
				}
			})
		}
	}
}
