// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// EndedCh tells the successor that it may have the data. That is after the last poststop task,
// though the allocation counts as failed before, and never because the client shuts down.
func TestAllocRunner_EndedCh(t *testing.T) {
	ci.Parallel(t)
	start := func(t *testing.T, poststop time.Duration) *allocRunner {
		alloc := mock.BatchAlloc()
		group := alloc.Job.TaskGroups[0]
		main := group.Tasks[0]
		main.Driver, main.Config = "mock_driver", map[string]any{"run_for": "10ms", "exit_code": 1}
		main.RestartPolicy = &structs.RestartPolicy{Mode: structs.RestartPolicyModeFail}
		after := main.Copy()
		after.Name, after.Config = "poststop", map[string]any{"run_for": poststop.String()}
		after.Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPoststop}
		group.Tasks = append(group.Tasks, after)
		alloc.AllocatedResources.Tasks[after.Name] = alloc.AllocatedResources.Tasks[main.Name]
		conf, cleanup := testAllocRunnerConfig(t, alloc)
		t.Cleanup(cleanup)
		ar, err := NewAllocRunner(conf)
		must.NoError(t, err)
		t.Cleanup(func() { destroy(ar) })
		go ar.Run()
		return ar.(*allocRunner)
	}
	ended := func(ar *allocRunner) bool {
		select {
		case <-ar.EndedCh():
			return true
		default:
			return false
		}
	}

	t.Run("poststop", func(t *testing.T) {
		ar := start(t, 2*time.Second)
		WaitForClientState(t, ar, structs.AllocClientStatusFailed)
		must.False(t, ended(ar))
		<-ar.EndedCh()
		must.Eq(t, structs.TaskStateDead, ar.AllocState().TaskStates["poststop"].State)
	})
	t.Run("shutdown", func(t *testing.T) {
		ar := start(t, time.Minute)
		WaitForClientState(t, ar, structs.AllocClientStatusFailed)
		ar.Shutdown()
		<-ar.WaitCh()
		must.False(t, ended(ar))
	})
}
