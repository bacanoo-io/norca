// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	regMock "github.com/bacanoo-io/norca/norca/client/serviceregistration/mock"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	agentconsul "github.com/bacanoo-io/norca/norca/command/agent/consul"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestScriptCheckHook_GroupCheckIDFromGroupEnv makes the script check of a
// group service whose names use values of the task. The check must carry
// the ID the group service hook registered it under, which comes from the
// group's environment, or its heartbeats go to a check Consul does not know.
func TestScriptCheckHook_GroupCheckIDFromGroupEnv(t *testing.T) {
	cases := []struct {
		name, serviceName, checkName string
	}{
		{name: "plain names", serviceName: "db", checkName: "alive"},
		{name: "service name with task name", serviceName: "${NORCA_TASK_NAME}-db", checkName: "alive"},
		{name: "check name with task meta", serviceName: "db", checkName: "alive-${NORCA_META_role}"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := testlog.HCLogger(t)
			exec, cancel := newBlockingScriptExec()
			defer cancel()

			alloc := mock.Alloc()
			group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
			task := group.Tasks[0]
			task.Meta = map[string]string{"role": "primary"}
			task.Services = nil
			group.Services = []*structs.Service{{
				Name:      tc.serviceName,
				PortLabel: "http",
				Provider:  structs.ServiceProviderConsul,
				Checks: []*structs.ServiceCheck{{
					Name: tc.checkName, Type: structs.ServiceCheckScript, TaskName: task.Name,
					Command: "/bin/true", Interval: time.Minute, Timeout: time.Second,
				}},
			}}

			node := mock.Node()
			groupEnv := func(a *structs.Allocation) *taskenv.TaskEnv {
				return taskenv.NewBuilder(node, a, nil, "global").Build()
			}
			h := newScriptCheckHook(scriptCheckHookConfig{
				alloc:        alloc,
				task:         task,
				consul:       regMock.NewServiceRegistrationHandler(logger),
				logger:       logger,
				shutdownWait: time.Hour,
				groupEnv:     groupEnv,
			})
			h.taskEnv = taskenv.NewBuilder(node, alloc, task, "global").Build()
			h.driverExec = exec

			// the ID the group service hook registers the check under
			registered := taskenv.InterpolateService(groupEnv(alloc), group.Services[0])
			serviceID := serviceregistration.MakeAllocServiceID(alloc.ID, "group-"+group.Name, registered)
			want := agentconsul.MakeCheckID(serviceID, registered.Checks[0])

			checks := h.newScriptChecks()
			if len(checks) != 1 {
				t.Fatalf("%d script checks, want 1", len(checks))
			}
			if _, ok := checks[want]; !ok {
				for id := range checks {
					t.Fatalf("script check ID %s, want the registered %s", id, want)
				}
			}
		})
	}
}
