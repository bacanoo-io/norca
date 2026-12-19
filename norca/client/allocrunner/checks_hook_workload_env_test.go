// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestChecksHook_InterpolatesWithWorkloadEnv checks the path of a Nomad
// service check after Prerun and after an in-place update. The path names a
// value of the environment the service is registered with: the group's for
// a group service, the task's for a task service.
func TestChecksHook_InterpolatesWithWorkloadEnv(t *testing.T) {
	cases := []struct {
		name string
		// task is the task that has the service; "" for the group.
		task     string
		path     string
		wantPath string
	}{
		{name: "group service, job meta", path: "/${NORCA_META_owner}", wantPath: "/team"},
		{name: "task service, task name", task: "web", path: "/${NORCA_TASK_NAME}", wantPath: "/web"},
		{name: "task service, its task's meta", task: "web", path: "/${NORCA_META_role}", wantPath: "/api"},
		{name: "task service of the other task", task: "side", path: "/${NORCA_META_role}", wantPath: "/proxy"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := testlog.HCLogger(t)
			alloc := mock.Alloc()
			alloc.Job.Meta = map[string]string{"owner": "team"}
			group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
			web := group.Tasks[0]
			web.Name = "web"
			web.Meta = map[string]string{"role": "api"}
			side := web.Copy()
			side.Name = "side"
			side.Meta = map[string]string{"role": "proxy"}
			side.Services = nil
			web.Services = nil
			group.Services = nil
			group.Tasks = []*structs.Task{web, side}

			service := &structs.Service{
				Name:      "svc",
				PortLabel: "http",
				Provider:  structs.ServiceProviderNomad,
				Checks: []*structs.ServiceCheck{{
					Name: "alive", Type: structs.ServiceCheckHTTP, Path: tc.path,
					Interval: time.Hour, Timeout: time.Second,
				}},
			}
			switch tc.task {
			case "":
				group.Services = []*structs.Service{service}
			default:
				service.TaskName = tc.task
				alloc.LookupTask(tc.task).Services = []*structs.Service{service}
			}

			newEnvBuilder := func() *taskenv.Builder {
				return taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region)
			}
			h := newChecksHook(logger, alloc, makeCheckStore(logger), mock.NewNetworkStatus("127.0.0.1"), newEnvBuilder)
			if err := h.Prerun(); err != nil {
				t.Fatal(err)
			}
			defer h.PreKill()
			assertCheckPath(t, h, "after Prerun", tc.wantPath)
			before := slices.Sorted(maps.Keys(h.observers))

			// an in-place update: a new job version with the same services
			updated := alloc.Copy()
			updated.Job.Version++
			if err := h.Update(&interfaces.RunnerUpdateRequest{Alloc: updated}); err != nil {
				t.Fatal(err)
			}
			assertCheckPath(t, h, "after Update", tc.wantPath)
			if after := slices.Sorted(maps.Keys(h.observers)); !slices.Equal(before, after) {
				t.Fatalf("check IDs changed on update: %v, then %v", before, after)
			}
		})
	}
}

func assertCheckPath(t *testing.T, h *checksHook, when, want string) {
	t.Helper()
	h.lock.RLock()
	defer h.lock.RUnlock()
	if len(h.observers) != 1 {
		t.Fatalf("%s: %d observers, want 1", when, len(h.observers))
	}
	for _, o := range h.observers {
		if o.check.Path != want {
			t.Fatalf("%s: check path %q, want %q", when, o.check.Path, want)
		}
	}
}
