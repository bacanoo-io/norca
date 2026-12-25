// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The tasks of the simulation end as those of a real client do: the same states, and the events
// in the same order. TestAllocRunner_TaskEnds in client/allocrunner makes the file.
func TestDeadTasks(t *testing.T) {
	var ends []struct {
		Name  string
		Tasks []struct {
			Name, Hook      string
			Sidecar         bool
			Started, Failed bool
			Events          []string
		}
	}
	raw, err := os.ReadFile("../../norca/structs/testdata/task_ends.json")
	must.NoError(t, err)
	must.NoError(t, json.Unmarshal(raw, &ends))
	left := map[string]struct {
		end  taskEnd
		exit int
	}{
		"main ends":                         {mainEnds, 0},
		"main fails":                        {mainEnds, 1},
		"main is stopped":                   {stopped, 0},
		"prestart and main end":             {mainEnds, 0},
		"prestart done, main fails":         {mainEnds, 1},
		"prestart done, main stopped":       {stopped, 0},
		"poststart and main end":            {mainEnds, 0},
		"prestart sidecar, main ends":       {mainEnds, 0},
		"prestart sidecar, main fails":      {mainEnds, 1},
		"prestart sidecar, main is stopped": {stopped, 0},
		"prestart sidecar fails, main runs": {sidecarFails, 0},

		"main is stopped before it restarts":          {stoppedBetween, 1},
		"prestart sidecar fails before main restarts": {sidecarFailsBetween, 1},
		"main ends in its shutdown_delay":             {stoppedInDelay, 0},
	}
	compared := 0
	for _, end := range ends {
		for name, how := range left {
			if end.Name != name && end.Name != name+", poststop fails" {
				continue
			}
			group := &structs.TaskGroup{Name: "web"}
			for _, told := range end.Tasks {
				task := &structs.Task{Name: told.Name}
				if told.Hook != "" {
					task.Lifecycle = &structs.TaskLifecycleConfig{Hook: told.Hook, Sidecar: told.Sidecar}
				}
				group.Tasks = append(group.Tasks, task)
			}
			a := &structs.Allocation{TaskGroup: "web", ClientStatus: structs.AllocClientStatusRunning, Job: &structs.Job{TaskGroups: []*structs.TaskGroup{group}}}
			got := deadTasks(a, how.end, how.exit)
			if end.Name != name {
				must.True(t, poststopFails(a, got))
			}
			for _, told := range end.Tasks {
				state := got[told.Name]
				var events []string
				for _, event := range state.Events {
					kind := event.Type
					if kind == structs.TaskTerminated {
						kind = fmt.Sprintf("%s %d", kind, event.ExitCode)
					}
					events = append(events, kind)
				}
				want := slices.DeleteFunc(slices.Clone(told.Events), func(kind string) bool {
					return kind == structs.TaskReceived || kind == structs.TaskSetup
				})
				must.Eq(t, want, events, must.Sprintf("%s, task %s", end.Name, told.Name))
				must.Eq(t, told.Failed, state.Failed)
				must.Eq(t, told.Started, !state.StartedAt.IsZero())
			}
			compared++
		}
	}
	must.Eq(t, 2*len(left), compared)
}
