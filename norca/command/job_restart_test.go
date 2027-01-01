// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/hashicorp/go-set"
	"github.com/mitchellh/cli"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestJobRestartCommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &JobRestartCommand{}
}

func TestJobRestartCommand_parseAndValidate(t *testing.T) {
	ci.Parallel(t)

	testCases := []struct {
		name        string
		args        []string
		expectedErr string
		expectedCmd *JobRestartCommand
	}{
		{
			name:        "missing job",
			args:        []string{},
			expectedErr: "This command takes one argument",
		},
		{
			name:        "too many args",
			args:        []string{"one", "two", "three"},
			expectedErr: "This command takes one argument",
		},
		{
			name: "tasks and groups",
			args: []string{
				"-task", "my-task-1", "-task", "my-task-2",
				"-group", "my-group-1", "-group", "my-group-2",
				"my-job",
			},
			expectedCmd: &JobRestartCommand{
				jobID:     "my-job",
				groups:    set.From([]string{"my-group-1", "my-group-2"}),
				tasks:     set.From([]string{"my-task-1", "my-task-2"}),
				batchSize: 1,
			},
		},
		{
			name: "all tasks",
			args: []string{"-all-tasks", "my-job"},
			expectedCmd: &JobRestartCommand{
				jobID:     "my-job",
				allTasks:  true,
				batchSize: 1,
			},
		},
		{
			name:        "all tasks conflicts with task",
			args:        []string{"-all-tasks", "-task", "my-task", "-yes", "my-job"},
			expectedErr: "The -all-tasks option cannot be used with -task",
		},
		{
			name: "batch size as number",
			args: []string{"-batch-size", "10", "my-job"},
			expectedCmd: &JobRestartCommand{
				jobID:     "my-job",
				batchSize: 10,
			},
		},
		{
			name: "batch size as percentage",
			args: []string{"-batch-size", "10%", "my-job"},
			expectedCmd: &JobRestartCommand{
				jobID:            "my-job",
				batchSize:        10,
				batchSizePercent: true,
			},
		},
		{
			name:        "batch size not valid",
			args:        []string{"-batch-size", "not-valid", "my-job"},
			expectedErr: "Invalid -batch-size value",
		},
		{
			name:        "batch size decimal not valid",
			args:        []string{"-batch-size", "1.5", "my-job"},
			expectedErr: "Invalid -batch-size value",
		},
		{
			name:        "batch size zero",
			args:        []string{"-batch-size", "0", "my-job"},
			expectedErr: "Invalid -batch-size value",
		},
		{
			name:        "batch size decimal percent not valid",
			args:        []string{"-batch-size", "1.5%", "my-job"},
			expectedErr: "Invalid -batch-size value",
		},
		{
			name:        "batch size zero percentage",
			args:        []string{"-batch-size", "0%", "my-job"},
			expectedErr: "Invalid -batch-size value",
		},
		{
			name:        "batch size with multiple numbers and percentages",
			args:        []string{"-batch-size", "15%10%", "my-job"},
			expectedErr: "Invalid -batch-size value",
		},
		{
			name:        "batch wait ask",
			args:        []string{"-batch-wait", "ask", "my-job"},
			expectedErr: "terminal is not interactive", // Can't test non-interactive.
		},
		{
			name: "batch wait duration",
			args: []string{"-batch-wait", "10s", "my-job"},
			expectedCmd: &JobRestartCommand{
				jobID:     "my-job",
				batchSize: 1,
				batchWait: 10 * time.Second,
			},
		},
		{
			name:        "batch wait invalid",
			args:        []string{"-batch-wait", "10", "my-job"},
			expectedErr: "Invalid -batch-wait value",
		},
		{
			name: "on error fail",
			args: []string{"-on-error", "fail", "my-job"},
			expectedCmd: &JobRestartCommand{
				jobID:     "my-job",
				batchSize: 1,
				onError:   jobRestartOnErrorFail,
			},
		},
		{
			name:        "on error invalid",
			args:        []string{"-on-error", "invalid", "my-job"},
			expectedErr: "Invalid -on-error value",
		},
		{
			name: "no shutdown delay",
			args: []string{"-no-shutdown-delay", "my-job"},
			expectedCmd: &JobRestartCommand{
				jobID:           "my-job",
				batchSize:       1,
				noShutdownDelay: true,
			},
		},
		{
			name: "reschedule",
			args: []string{"-reschedule", "my-job"},
			expectedCmd: &JobRestartCommand{
				jobID:      "my-job",
				batchSize:  1,
				reschedule: true,
			},
		},
		{
			name:        "reschedule conflicts with task",
			args:        []string{"-reschedule", "-task", "my-task", "-yes", "my-job"},
			expectedErr: "The -reschedule option cannot be used with -task",
		},
		{
			name: "verbose",
			args: []string{"-verbose", "my-job"},
			expectedCmd: &JobRestartCommand{
				jobID:     "my-job",
				batchSize: 1,
				verbose:   true,
				length:    fullId,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ui := &cli.ConcurrentUi{Ui: cli.NewMockUi()}
			meta := Meta{Ui: ui}

			// Set some default values if not defined in test case.
			if tc.expectedCmd != nil {
				tc.expectedCmd.Meta = meta

				if tc.expectedCmd.length == 0 {
					tc.expectedCmd.length = shortId
				}
				if tc.expectedCmd.groups == nil {
					tc.expectedCmd.groups = set.New[string](0)
				}
				if tc.expectedCmd.tasks == nil {
					tc.expectedCmd.tasks = set.New[string](0)
				}
				if tc.expectedCmd.onError == "" {
					tc.expectedCmd.onError = jobRestartOnErrorAsk
					tc.expectedCmd.autoYes = true
					tc.args = append([]string{"-yes"}, tc.args...)
				}
			}

			cmd := &JobRestartCommand{Meta: meta}
			code, err := cmd.parseAndValidate(tc.args)

			if tc.expectedErr != "" {
				must.NonZero(t, code)
				must.ErrorContains(t, err, tc.expectedErr)
			} else {
				must.NoError(t, err)
				must.Zero(t, code)
				must.Eq(t, tc.expectedCmd, cmd, must.Cmp(cmpopts.IgnoreFields(JobRestartCommand{}, "Meta", "Meta.Ui")))
			}
		})
	}
}

func TestJobRestartCommand_Run(t *testing.T) {
	ci.Parallel(t)

	// Create a job with multiple tasks, groups, and allocations.
	prestartTask := api.NewTask("prestart", "mock_driver").
		SetConfig("run_for", "100ms").
		SetConfig("exit_code", 0).
		SetLifecycle(&api.TaskLifecycle{
			Hook:    api.TaskLifecycleHookPrestart,
			Sidecar: false,
		})
	sidecarTask := api.NewTask("sidecar", "mock_driver").
		SetConfig("run_for", "1m").
		SetConfig("exit_code", 0).
		SetLifecycle(&api.TaskLifecycle{
			Hook:    api.TaskLifecycleHookPoststart,
			Sidecar: true,
		})
	mainTask := api.NewTask("main", "mock_driver").
		SetConfig("run_for", "1m").
		SetConfig("exit_code", 0)

	batchJob := api.NewBatchJob("test_job_batch", "test_job_batch", "global", 1).
		AddDatacenter("dc1").
		AddTaskGroup(
			api.NewTaskGroup("single_task", 3).
				AddTask(mainTask),
		).
		AddTaskGroup(
			api.NewTaskGroup("multiple_tasks", 2).
				AddTask(prestartTask).
				AddTask(sidecarTask).
				AddTask(mainTask),
		)
	serviceJob := api.NewServiceJob("test_job_service", "test_job_service", "global", 1).
		AddDatacenter("dc1").
		AddTaskGroup(
			api.NewTaskGroup("single_task", 3).
				AddTask(mainTask),
		).
		AddTaskGroup(
			api.NewTaskGroup("multiple_tasks", 2).
				AddTask(prestartTask).
				AddTask(sidecarTask).
				AddTask(mainTask),
		)

	testCases := []struct {
		name         string
		args         []string // Job arg is added automatically.
		expectedCode int
		validateFn   func(*testing.T, *api.Client, []*api.AllocationListStub, string, string)
	}{
		{
			name: "restart only running tasks in all groups by default",
			args: []string{"-batch-size", "100%"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  true,
						"main":     true,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"single_task", "multiple_tasks"}, "main")
				must.Len(t, 5, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")

			},
		},
		{
			name: "restart specific task in all groups",
			args: []string{"-batch-size", "100%", "-task", "main"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  false,
						"main":     true,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"single_task", "multiple_tasks"}, "main")
				must.Len(t, 5, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")
			},
		},
		{
			name: "restart multiple tasks in all groups",
			args: []string{"-batch-size", "100%", "-task", "main", "-task", "sidecar"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  true,
						"main":     true,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"single_task", "multiple_tasks"}, "main")
				must.Len(t, 5, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")
			},
		},
		{
			name: "restart all tasks in all groups",
			args: []string{"-batch-size", "100%", "-all-tasks"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": true,
						"sidecar":  true,
						"main":     true,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"single_task", "multiple_tasks"}, "main")
				must.Len(t, 5, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")
			},
		},
		{
			name: "restart running tasks in specific group",
			args: []string{"-batch-size", "100%", "-group", "single_task"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  false,
						"main":     false,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"single_task"}, "main")
				must.Len(t, 3, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")

			},
		},
		{
			name: "restart specific task that is not running",
			args: []string{"-batch-size", "100%", "-task", "prestart"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": false,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  false,
						"main":     false,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"single_task"}, "main")
				must.Len(t, 3, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")

				// Check that we have an error message.
				must.StrContains(t, stderr, "Task not running")
			},
			expectedCode: 1,
		},
		{
			name: "restart specific task in specific group",
			args: []string{"-batch-size", "100%", "-task", "main", "-group", "single_task"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  false,
						"main":     false,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"single_task"}, "main")
				must.Len(t, 3, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")
			},
		},
		{
			name: "restart multiple tasks in specific group",
			args: []string{"-batch-size", "100%", "-task", "main", "-task", "sidecar", "-group", "multiple_tasks"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": false,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  true,
						"main":     true,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"multiple_tasks"}, "main")
				must.Len(t, 2, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")
			},
		},
		{
			name: "restart all tasks in specific group",
			args: []string{"-batch-size", "100%", "-all-tasks", "-group", "multiple_tasks"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": false,
					},
					"multiple_tasks": {
						"prestart": true,
						"sidecar":  true,
						"main":     true,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"multiple_tasks"}, "main")
				must.Len(t, 2, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")
			},
		},
		{
			name: "restart in batches",
			args: []string{"-batch-size", "3", "-batch-wait", "3s", "-task", "main"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  false,
						"main":     true,
					},
				})

				// Check that allocations were properly batched.
				batches := getRestartBatches(restarted, []string{"multiple_tasks", "single_task"}, "main")

				must.Len(t, 3, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch of 3 allocations")

				must.Len(t, 2, batches[1])
				must.StrContains(t, stdout, "Restarting 2nd batch of 2 allocations")

				// Check that we only waited between batches.
				waitMsgCount := strings.Count(stdout, "Waiting 3s before restarting the next batch")
				must.Eq(t, 1, waitMsgCount)

				// Check that batches waited the expected time.
				batch1Restart := batches[0][0].TaskStates["main"].LastRestart
				batch2Restart := batches[1][0].TaskStates["main"].LastRestart
				diff := batch2Restart.Sub(batch1Restart)
				must.Between(t, 3*time.Second, diff, 4*time.Second)
			},
		},
		{
			name: "restart in percent batch",
			args: []string{"-batch-size", "50%", "-batch-wait", "3s", "-task", "main"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  false,
						"main":     true,
					},
				})

				// Check that allocations were properly batched.
				batches := getRestartBatches(restarted, []string{"multiple_tasks", "single_task"}, "main")

				must.Len(t, 3, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch of 3 allocations")

				must.Len(t, 2, batches[1])
				must.StrContains(t, stdout, "Restarting 2nd batch of 2 allocations")

				// Check that we only waited between batches.
				waitMsgCount := strings.Count(stdout, "Waiting 3s before restarting the next batch")
				must.Eq(t, 1, waitMsgCount)

				// Check that batches waited the expected time.
				batch1Restart := batches[0][0].TaskStates["main"].LastRestart
				batch2Restart := batches[1][0].TaskStates["main"].LastRestart
				diff := batch2Restart.Sub(batch1Restart)
				must.Between(t, 3*time.Second, diff, 4*time.Second)
			},
		},
		{
			name: "restart in batch ask with yes",
			args: []string{"-batch-size", "100%", "-batch-wait", "ask", "-yes", "-group", "single_task"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				restarted := waitTasksRestarted(t, client, allocs, map[string]map[string]bool{
					"single_task": {
						"main": true,
					},
					"multiple_tasks": {
						"prestart": false,
						"sidecar":  false,
						"main":     false,
					},
				})

				// Check that allocations restarted in a single batch.
				batches := getRestartBatches(restarted, []string{"single_task"}, "main")
				must.Len(t, 3, batches[0])
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")
			},
		},
		{
			name: "reschedule in batches",
			args: []string{"-reschedule", "-batch-size", "3"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				// Expect all allocations were rescheduled.
				reschedules := map[string]bool{}
				for _, alloc := range allocs {
					reschedules[alloc.ID] = true
				}
				waitAllocsRescheduled(t, client, reschedules)

				// Check that allocations were properly batched.
				must.StrContains(t, stdout, "Restarting 1st batch of 3 allocations")
				must.StrContains(t, stdout, "Restarting 2nd batch of 2 allocations")
				must.StrNotContains(t, stdout, "Waiting")
			},
		},
		{
			name: "reschedule specific group",
			args: []string{"-reschedule", "-batch-size", "100%", "-group", "single_task"},
			validateFn: func(t *testing.T, client *api.Client, allocs []*api.AllocationListStub, stdout string, stderr string) {
				// Expect that only allocs for the single_task group were
				// rescheduled.
				reschedules := map[string]bool{}
				for _, alloc := range allocs {
					if alloc.TaskGroup == "single_task" {
						reschedules[alloc.ID] = true
					}
				}
				waitAllocsRescheduled(t, client, reschedules)

				// Check that allocations restarted in a single batch.
				must.StrContains(t, stdout, "Restarting 1st batch")
				must.StrNotContains(t, stdout, "restarting the next batch")
			},
		},
	}

	for _, job := range []*api.Job{batchJob, serviceJob} {
		for _, tc := range testCases {
			tc := tc
			t.Run(fmt.Sprintf("%s/%s", *job.Type, tc.name), func(t *testing.T) {
				// Run each test case in parallel because they are fairly slow.
				ci.Parallel(t)

				// Initialize UI and command.
				ui := cli.NewMockUi()
				cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

				// Start client and server and wait for node to be ready.
				// User separate cluster for each test case so they can run in
				// parallel without affecting each other.
				srv, client, url := testServer(t, true, nil)
				defer srv.Shutdown()

				waitForNodes(t, client)

				// Register test job and wait for its allocs to be running.
				resp, _, err := client.Jobs().Register(job, nil)
				must.NoError(t, err)

				code := waitForSuccess(ui, client, fullId, t, resp.EvalID)
				must.Zero(t, code, must.Sprintf(
					"stdout: %s\n\nstderr: %s\n",
					ui.OutputWriter.String(),
					ui.ErrorWriter.String()),
				)

				allocStubs, _, err := client.Jobs().Allocations(*job.ID, true, nil)
				must.NoError(t, err)
				for _, alloc := range allocStubs {
					waitForAllocRunning(t, client, alloc.ID)
				}

				// Fetch allocations before the restart so we know which ones are
				// supposed to be affected in case the test reschedules allocs.
				allocStubs, _, err = client.Jobs().Allocations(*job.ID, true, nil)
				must.NoError(t, err)

				// Prepend server URL and append job ID to the test case command.
				args := []string{"-address", url, "-yes"}
				args = append(args, tc.args...)
				args = append(args, *job.ID)

				// Run job restart command.
				code = cmd.Run(args)
				must.Eq(t, code, tc.expectedCode)

				// Run test case validation function.
				if tc.validateFn != nil {
					tc.validateFn(t, client, allocStubs, ui.OutputWriter.String(), ui.ErrorWriter.String())
				}
			})
		}
	}
}

func TestJobRestartCommand_Run_system_reschedule(t *testing.T) {
	ci.Parallel(t)

	// Create a system job.
	job := api.NewSystemJob("test_job", "test_job", "global", 100).
		AddDatacenter("dc1").
		AddTaskGroup(
			api.NewTaskGroup("group", 1).
				AddTask(
					api.NewTask("task", "mock_driver").
						SetConfig("run_for", "1m").
						SetConfig("exit_code", 0),
				),
		)

	// Start a server and 3 clients.
	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()

	srvRPCAddr := srv.GetConfig().AdvertiseAddrs.RPC
	testClient(t, "client1", newClientAgentConfigFunc("", "", srvRPCAddr))
	testClient(t, "client2", newClientAgentConfigFunc("", "", srvRPCAddr))
	testClient(t, "client3", newClientAgentConfigFunc("", "", srvRPCAddr))

	waitForNodes(t, client)

	// Initialize UI and command.
	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

	// Register test job and wait for its allocs to be running.
	resp, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)

	code := waitForSuccess(ui, client, fullId, t, resp.EvalID)
	must.Zero(t, code, must.Sprintf(
		"stdout: %s\n\nstderr: %s\n",
		ui.OutputWriter.String(),
		ui.ErrorWriter.String()),
	)

	allocStubs, _, err := client.Jobs().Allocations(*job.ID, true, nil)
	must.NoError(t, err)
	for _, alloc := range allocStubs {
		waitForAllocRunning(t, client, alloc.ID)
	}

	// Run job restart command.
	args := []string{"-address", url, "-yes", "-verbose", "-reschedule", *job.ID}
	code = cmd.Run(args)
	must.Eq(t, code, 0)

	reschedules := map[string]bool{}
	for _, alloc := range allocStubs {
		reschedules[alloc.ID] = true
	}
	waitAllocsRescheduled(t, client, reschedules)

	// Check that allocations were rescheduled properly.
	stdout := ui.OutputWriter.String()
	must.StrContains(t, stdout, "Restarting 3 allocations")
	for _, alloc := range allocStubs {
		must.StrContains(t, stdout, fmt.Sprintf(`Rescheduling allocation "%s"`, alloc.ID))
		must.StrContains(t, stdout, fmt.Sprintf(`Allocation "%s" replaced by`, alloc.ID))
	}
}

// TestJobRestartCommand_Run_system_standingFailure: a rule keeps the system job off one
// node, which is a failed placement as long as it lasts. The allocation of the other
// node is replaced, so its restart does not fail.
func TestJobRestartCommand_Run_system_standingFailure(t *testing.T) {
	ci.Parallel(t)

	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()
	srvRPCAddr := srv.GetConfig().AdvertiseAddrs.RPC
	testClient(t, "client1", newClientAgentConfigFunc("", "db", srvRPCAddr))
	testClient(t, "client2", newClientAgentConfigFunc("", "", srvRPCAddr))
	waitForNodes(t, client)

	group := func() *api.TaskGroup {
		return api.NewTaskGroup("group", 1).AddTask(
			api.NewTask("task", "mock_driver").SetConfig("run_for", "10m").SetConfig("exit_code", 0))
	}
	run := func(job *api.Job) string {
		_, _, err := client.Jobs().Register(job, nil)
		must.NoError(t, err)
		var id string
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool {
				allocs, _, err := client.Jobs().Allocations(*job.ID, true, nil)
				if err != nil || len(allocs) != 1 || allocs[0].ClientStatus != api.AllocClientStatusRunning {
					return false
				}
				id = allocs[0].ID
				return true
			}),
			wait.Timeout(time.Minute),
			wait.Gap(100*time.Millisecond),
		))
		return id
	}
	// Both jobs ask for the same port, so the system job has no room beside the service job
	port := []*api.NetworkResource{{ReservedPorts: []api.Port{{Label: "web", Value: 21346}}}}
	service, system := group(), group()
	service.Networks, system.Networks = port, port
	run(api.NewServiceJob("db", "db", "global", 50).AddDatacenter("dc1").
		Constrain(api.NewConstraint("${node.class}", "=", "db")).AddTaskGroup(service))
	stopped := run(api.NewSystemJob("sys", "sys", "global", 50).AddDatacenter("dc1").SetMeta("app", "sys").AddTaskGroup(system))

	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}
	code := cmd.Run([]string{"-address", url, "-yes", "-reschedule", "sys"})
	must.Zero(t, code, must.Sprintf("stdout: %s\nstderr: %s", ui.OutputWriter.String(), ui.ErrorWriter.String()))
	waitAllocsRescheduled(t, client, map[string]bool{stopped: true})

	// No node can enforce a policy for allocations in the network of the host, and what runs
	// goes on: now the replacement is what fails
	_, err := client.NetworkPolicies().Register(&api.NetworkPolicy{Name: "deny", Selector: map[string]string{"app": "sys"},
		DefaultDeny: []string{"ingress"}, Enforcement: "required"}, nil)
	must.NoError(t, err)
	code = cmd.Run([]string{"-address", url, "-yes", "-reschedule", "sys"})
	must.One(t, code)
	must.StrContains(t, ui.ErrorWriter.String(), "has placement failures")
}

// TestJobRestartCommand_Run_system_staticPort: the allocation that is stopped holds its
// port until its task has ended. Its replacement is placed at once and starts after that,
// and the command waits for it.
func TestJobRestartCommand_Run_system_staticPort(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	group := api.NewTaskGroup("group", 1).
		AddTask(api.NewTask("task", "mock_driver").SetConfig("run_for", "10m").SetConfig("kill_after", "1s"))
	group.Networks = []*api.NetworkResource{{ReservedPorts: []api.Port{{Label: "web", Value: 21345}}}}
	job := api.NewSystemJob("sys", "sys", "global", 50).AddDatacenter("dc1").AddTaskGroup(group)
	_, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)
	var stopped string
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			allocs, _, err := client.Jobs().Allocations("sys", true, nil)
			if err != nil || len(allocs) != 1 || allocs[0].ClientStatus != api.AllocClientStatusRunning {
				return false
			}
			stopped = allocs[0].ID
			return true
		}),
		wait.Timeout(time.Minute),
		wait.Gap(100*time.Millisecond),
	))

	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}
	code := cmd.Run([]string{"-address", url, "-yes", "-reschedule", "sys"})
	must.Zero(t, code, must.Sprintf("stdout: %s\nstderr: %s", ui.OutputWriter.String(), ui.ErrorWriter.String()))
	old := waitAllocsRescheduled(t, client, map[string]bool{stopped: true})[0]
	next, _, err := client.Allocations().Info(old.NextAllocation, nil)
	must.NoError(t, err)
	must.Eq(t, api.AllocClientStatusRunning, next.ClientStatus)
	must.Eq(t, api.AllocClientStatusComplete, old.ClientStatus)
	must.False(t, next.TaskStates["task"].StartedAt.Before(old.TaskStates["task"].FinishedAt),
		must.Sprint("the replacement started beside the stopped allocation"))
}

// TestJobRestartCommand_Run_neverReplaced: before the restart, or while the stopped
// allocation ends, something happens that keeps its replacement away for good. The command
// says so and ends. The replacement of a system job is there as soon as the allocation is
// stopped, so an ineligible node does not keep it away then.
func TestJobRestartCommand_Run_neverReplaced(t *testing.T) {
	ci.Parallel(t)
	stop := func(t *testing.T, client *api.Client, _ string) {
		_, _, err := client.Jobs().Deregister("test", false, nil)
		must.NoError(t, err)
	}
	purge := func(t *testing.T, client *api.Client, _ string) {
		_, _, err := client.Jobs().Deregister("test", true, nil)
		must.NoError(t, err)
	}
	ineligible := func(t *testing.T, client *api.Client, node string) {
		_, err := client.Nodes().ToggleEligibility(node, false, nil)
		must.NoError(t, err)
	}
	for _, tc := range []struct {
		name, jobType  string
		before, during func(*testing.T, *api.Client, string)
		want           string // the error, none when the restart succeeds
	}{
		{"service job stopped", api.JobTypeService, nil, stop, `Job "test" was stopped`},
		{"service job purged", api.JobTypeService, nil, purge, `Job "test" was stopped`},
		{"system job stopped", api.JobTypeSystem, nil, stop, `Job "test" was stopped`},
		{"system job on an ineligible node", api.JobTypeSystem, ineligible, nil, "is ineligible"},
		{"system job, ineligible after the stop", api.JobTypeSystem, nil, ineligible, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			srv, client, url := testServer(t, true, nil)
			defer srv.Shutdown()
			waitForNodes(t, client)

			group := api.NewTaskGroup("group", 1).
				AddTask(api.NewTask("task", "mock_driver").SetConfig("run_for", "10m").SetConfig("kill_after", "3s"))
			job := api.NewServiceJob("test", "test", "global", 50)
			job.Update = &api.UpdateStrategy{MaxParallel: pointer.Of(0)} // no deployment to wait for
			if tc.jobType == api.JobTypeSystem {
				group.Networks = []*api.NetworkResource{{ReservedPorts: []api.Port{{Label: "web", Value: 21345}}}}
				job = api.NewSystemJob("test", "test", "global", 50)
			}
			_, _, err := client.Jobs().Register(job.AddDatacenter("dc1").AddTaskGroup(group), nil)
			must.NoError(t, err)
			find := func(check func(*api.AllocationListStub) bool) *api.AllocationListStub {
				var found *api.AllocationListStub
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
					allocs, _, err := client.Jobs().Allocations("test", true, nil)
					must.NoError(t, err)
					for _, a := range allocs {
						if check(a) {
							found = a
							return true
						}
					}
					return false
				}), wait.Timeout(time.Minute), wait.Gap(50*time.Millisecond)))
				return found
			}
			running := find(func(a *api.AllocationListStub) bool { return a.ClientStatus == api.AllocClientStatusRunning })
			if tc.before != nil {
				tc.before(t, client, running.NodeID)
			}

			ui := cli.NewMockUi()
			cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}
			codeCh := make(chan int, 1)
			go func() { codeCh <- cmd.Run([]string{"-address", url, "-yes", "-reschedule", "test"}) }()
			stopped := find(func(a *api.AllocationListStub) bool { return a.DesiredStatus == api.AllocDesiredStatusStop })
			if tc.during != nil {
				tc.during(t, client, stopped.NodeID)
			}

			select {
			case code := <-codeCh:
				must.Eq(t, map[bool]int{true: 1}[tc.want != ""], code, must.Sprint(ui.ErrorWriter.String()))
				must.StrContains(t, ui.ErrorWriter.String(), tc.want)
			case <-time.After(20 * time.Second):
				t.Fatal("the command still waits")
			}
		})
	}
}

// TestJobRestartCommand_monitorSystemPlacement: the allocations of one batch share the
// evaluation after their end. What it says is the answer for all of them.
func TestJobRestartCommand_monitorSystemPlacement(t *testing.T) {
	ci.Parallel(t)
	for _, failed := range []bool{true, false} {
		t.Run(fmt.Sprintf("failure %v", failed), func(t *testing.T) {
			ci.Parallel(t)
			srv, client, _ := testServer(t, false, func(c *agent.Config) { c.Server.NumSchedulers = pointer.Of(0) })
			defer srv.Shutdown()
			state := srv.Agent.Server().State()
			system := api.NewSystemJob("sys", "sys", "global", 50).AddDatacenter("dc1").AddTaskGroup(
				api.NewTaskGroup("group", 1).AddTask(api.NewTask("task", "mock_driver")))
			_, _, err := client.Jobs().Register(system, nil)
			must.NoError(t, err)
			job, err := state.JobByID(nil, "default", "sys")
			must.NoError(t, err)
			index, err := state.LatestIndex()
			must.NoError(t, err)

			cmd := &JobRestartCommand{Meta: Meta{Ui: cli.NewMockUi()}, client: client, length: fullId}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 6)
			ended := make([]*structs.Allocation, 6)
			for i := range ended {
				a := mock.Alloc()
				a.Job, a.JobID, a.TaskGroup = job, job.ID, "group"
				a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete
				ended[i] = a
			}
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, index, ended))
			monitor := func(a *structs.Allocation) {
				go cmd.monitorSystemPlacement(ctx, AllocationListStubWithJob{Job: system, AllocationListStub: &api.AllocationListStub{
					ID: a.ID, JobID: "sys", TaskGroup: "group", NodeID: a.NodeID}}, errCh)
			}
			after := func() []*structs.Evaluation {
				evals, err := state.EvalsByJob(nil, "default", "sys")
				must.NoError(t, err)
				return slices.DeleteFunc(evals, func(e *structs.Evaluation) bool { return e.CreateIndex <= index })
			}
			for _, a := range ended[:5] {
				monitor(a)
			}
			time.Sleep(2500 * time.Millisecond)
			must.Len(t, 1, after())

			done := after()[0].Copy()
			done.Status = structs.EvalStatusComplete
			if failed {
				done.FailedTGAllocs = map[string]*structs.AllocMetric{"group": {NodesExhausted: 1}}
			}
			must.NoError(t, state.UpsertEvals(structs.MsgTypeTestSetup, done.ModifyIndex+1, []*structs.Evaluation{done}))
			monitor(ended[5]) // later, after the same evaluation
			for range ended {
				select {
				case err := <-errCh:
					must.Eq(t, failed, errors.Is(err, ErrJobRestartPlacementFailure{}), must.Sprint(err))
					if !failed {
						must.StrContains(t, err.Error(), "is not replaced")
					}
				case <-time.After(10 * time.Second):
					t.Fatal("an allocation still waits")
				}
			}
			must.Len(t, 1, after())
		})
	}
}

// TestJobRestartCommand_Run_largeBatch: an agent takes 100 connections of one client. The
// allocations of a batch of 40 that wait at the same time stay below that.
func TestJobRestartCommand_Run_largeBatch(t *testing.T) {
	ci.Parallel(t)
	const count = 40
	srv, client, url := testServer(t, true, func(c *agent.Config) { c.Limits.HTTPMaxConnsPerClient = pointer.Of(100) })
	defer srv.Shutdown()
	waitForNodes(t, client)

	task := api.NewTask("task", "mock_driver").SetConfig("run_for", "10m").SetConfig("kill_after", "3s").
		Require(&api.Resources{CPU: pointer.Of(20), MemoryMB: pointer.Of(10)})
	task.LogConfig = &api.LogConfig{Disabled: pointer.Of(true), MaxFiles: pointer.Of(1), MaxFileSizeMB: pointer.Of(1)} // no log plugin for each
	group := api.NewTaskGroup("group", count).AddTask(task).RequireDisk(&api.EphemeralDisk{SizeMB: pointer.Of(10)})
	job := api.NewServiceJob("test", "test", "global", 50).AddDatacenter("dc1").AddTaskGroup(group)
	job.Update = &api.UpdateStrategy{MaxParallel: pointer.Of(0)} // no deployment to wait for
	_, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		allocs, _, err := client.Jobs().Allocations("test", true, nil)
		running := 0
		for _, a := range allocs {
			if a.ClientStatus == api.AllocClientStatusRunning {
				running++
			}
		}
		if err == nil && running != count {
			err = fmt.Errorf("%d allocations run", running)
		}
		return err
	}), wait.Timeout(time.Minute), wait.Gap(200*time.Millisecond)))

	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: &cli.ConcurrentUi{Ui: ui}}}
	code := cmd.Run([]string{"-address", url, "-yes", "-reschedule", "-batch-size", fmt.Sprint(count), "test"})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	must.Eq(t, "", ui.ErrorWriter.String(), must.Sprint("the agent refused a connection"))
}

// TestJobRestartCommand_monitorSystemPlacement_laterEvaluation: an evaluation that is due
// later does not decide about an allocation that has ended now.
func TestJobRestartCommand_monitorSystemPlacement_laterEvaluation(t *testing.T) {
	ci.Parallel(t)
	srv, client, _ := testServer(t, false, func(c *agent.Config) { c.Server.NumSchedulers = pointer.Of(0) })
	defer srv.Shutdown()
	state := srv.Agent.Server().State()
	system := api.NewSystemJob("sys", "sys", "global", 50).AddDatacenter("dc1").AddTaskGroup(
		api.NewTaskGroup("group", 1).AddTask(api.NewTask("task", "mock_driver")))
	_, _, err := client.Jobs().Register(system, nil)
	must.NoError(t, err)
	job, err := state.JobByID(nil, "default", "sys")
	must.NoError(t, err)
	index, err := state.LatestIndex()
	must.NoError(t, err)

	ended := mock.Alloc()
	ended.Job, ended.JobID, ended.TaskGroup = job, job.ID, "group"
	ended.DesiredStatus, ended.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{ended}))
	waits, until := mock.Eval(), mock.Eval()
	waits.Wait, until.WaitUntil = time.Hour, time.Now().Add(time.Hour)
	for _, eval := range []*structs.Evaluation{waits, until} {
		eval.JobID, eval.Type, eval.Status = "sys", structs.JobTypeSystem, structs.EvalStatusPending
	}
	must.NoError(t, state.UpsertEvals(structs.MsgTypeTestSetup, index+1, []*structs.Evaluation{waits, until}))

	cmd := &JobRestartCommand{Meta: Meta{Ui: cli.NewMockUi()}, client: client, length: fullId}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cmd.monitorSystemPlacement(ctx, AllocationListStubWithJob{Job: system, AllocationListStub: &api.AllocationListStub{
		ID: ended.ID, JobID: "sys", TaskGroup: "group", NodeID: ended.NodeID}}, make(chan error, 1))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		evals, err := state.EvalsByJob(nil, "default", "sys")
		must.NoError(t, err)
		return slices.ContainsFunc(evals, func(e *structs.Evaluation) bool {
			return e.CreateIndex > index && e.Wait == 0 && e.WaitUntil.IsZero()
		})
	}), wait.Timeout(5*time.Second), wait.Gap(50*time.Millisecond)))
}

// TestJobRestartCommand_monitorSystemPlacement_purged: the job is purged just when the
// allocation ends. That is a stopped job, not an error that others may not have.
func TestJobRestartCommand_monitorSystemPlacement_purged(t *testing.T) {
	ci.Parallel(t)
	srv, client, _ := testServer(t, false, nil)
	defer srv.Shutdown()
	state := srv.Agent.Server().State()
	index, err := state.LatestIndex()
	must.NoError(t, err)
	ended := mock.SystemAlloc()
	ended.DesiredStatus, ended.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{ended}))

	cmd := &JobRestartCommand{Meta: Meta{Ui: cli.NewMockUi()}, client: client, length: fullId}
	errCh := make(chan error, 1)
	cmd.monitorSystemPlacement(context.Background(), AllocationListStubWithJob{
		Job: &api.Job{ID: pointer.Of(ended.JobID)},
		AllocationListStub: &api.AllocationListStub{
			ID: ended.ID, JobID: ended.JobID, TaskGroup: ended.TaskGroup, NodeID: ended.NodeID}}, errCh)
	err = <-errCh
	must.ErrorIs(t, err, ErrJobRestartJobStopped{})
	must.False(t, cmd.isErrorRecoverable(err))
}

// TestJobRestartCommand_stopAlloc_purged: a system job that was purged between two batches
// is a stopped job, so the command does not go on with each of the other allocations.
func TestJobRestartCommand_stopAlloc_purged(t *testing.T) {
	ci.Parallel(t)
	srv, client, _ := testServer(t, false, nil)
	defer srv.Shutdown()
	state := srv.Agent.Server().State()
	index, err := state.LatestIndex()
	must.NoError(t, err)
	alloc := mock.SystemAlloc()
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))

	cmd := &JobRestartCommand{Meta: Meta{Ui: cli.NewMockUi()}, client: client, length: fullId}
	err = cmd.stopAlloc(AllocationListStubWithJob{
		Job:                &api.Job{ID: pointer.Of(alloc.JobID), Type: pointer.Of(api.JobTypeSystem)},
		AllocationListStub: &api.AllocationListStub{ID: alloc.ID, JobID: alloc.JobID, TaskGroup: alloc.TaskGroup}})
	must.ErrorIs(t, err, ErrJobRestartJobStopped{})
	must.False(t, cmd.isErrorRecoverable(err))
}

func TestJobRestartCommand_Run_rescheduleNotSupported(t *testing.T) {
	ci.Parallel(t)

	// Create a sysbatch job.
	sysbatchJob := api.NewSysbatchJob("test_sysbatch_job", "test_sysbatch_job", "global", 100).
		AddDatacenter("dc1").
		AddTaskGroup(
			api.NewTaskGroup("group", 1).
				AddTask(
					api.NewTask("task", "mock_driver").
						SetConfig("run_for", "1m").
						SetConfig("exit_code", 0),
				),
		)

	// Start a server and a client.
	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()

	srvRPCAddr := srv.GetConfig().AdvertiseAddrs.RPC
	testClient(t, "client1", newClientAgentConfigFunc("", "", srvRPCAddr))
	waitForNodes(t, client)

	testCases := []struct {
		name string
		job  *api.Job
	}{
		{
			name: "sysbatch job",
			job:  sysbatchJob,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Initialize UI and command.
			ui := cli.NewMockUi()
			cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

			// Register test job and wait for its allocs to be running.
			resp, _, err := client.Jobs().Register(tc.job, nil)
			must.NoError(t, err)

			code := waitForSuccess(ui, client, fullId, t, resp.EvalID)
			must.Zero(t, code, must.Sprintf(
				"stdout: %s\n\nstderr: %s\n",
				ui.OutputWriter.String(),
				ui.ErrorWriter.String()),
			)

			allocStubs, _, err := client.Jobs().Allocations(*tc.job.ID, true, nil)
			must.NoError(t, err)
			for _, alloc := range allocStubs {
				waitForAllocRunning(t, client, alloc.ID)
			}

			// Run job restart command and expect error.
			args := []string{"-address", url, "-yes", "-verbose", "-reschedule", *tc.job.ID}
			code = cmd.Run(args)
			must.Eq(t, code, 1)

			stderr := ui.ErrorWriter.String()
			must.StrContains(t, stderr, "not allowed to be rescheduled")
		})
	}
}

func TestJobRestartCommand_jobPrefixAndNamespace(t *testing.T) {
	ci.Parallel(t)

	ui := cli.NewMockUi()

	// Start client and server and wait for node to be ready.
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()

	waitForNodes(t, client)

	// Create non-default namespace.
	_, err := client.Namespaces().Register(&api.Namespace{Name: "prod"}, nil)
	must.NoError(t, err)

	// Register job with same name in both namespaces.
	evalIDs := []string{}

	jobDefault := testJob("test_job_restart")
	resp, _, err := client.Jobs().Register(jobDefault, nil)
	must.NoError(t, err)
	evalIDs = append(evalIDs, resp.EvalID)

	jobProd := testJob("test_job_restart")
	jobProd.Namespace = pointer.Of("prod")
	resp, _, err = client.Jobs().Register(jobProd, nil)
	must.NoError(t, err)
	evalIDs = append(evalIDs, resp.EvalID)

	jobUniqueProd := testJob("test_job_restart_prod_ns")
	jobUniqueProd.Namespace = pointer.Of("prod")
	resp, _, err = client.Jobs().Register(jobUniqueProd, nil)
	must.NoError(t, err)
	evalIDs = append(evalIDs, resp.EvalID)

	// Wait for evals to be processed.
	for _, evalID := range evalIDs {
		code := waitForSuccess(ui, client, fullId, t, evalID)
		must.Eq(t, 0, code)
	}
	ui.OutputWriter.Reset()

	testCases := []struct {
		name        string
		args        []string
		expectedErr string
	}{
		{
			name: "prefix match in default namespace",
			args: []string{"test_job"},
		},
		{
			name:        "invalid job",
			args:        []string{"not-valid"},
			expectedErr: "No job(s) with prefix or ID",
		},
		{
			name:        "prefix matches multiple jobs",
			args:        []string{"-namespace", "prod", "test_job"},
			expectedErr: "matched multiple jobs",
		},
		{
			name:        "prefix matches multiple jobs across namespaces",
			args:        []string{"-namespace", "*", "test_job"},
			expectedErr: "matched multiple jobs",
		},
		{
			name: "unique prefix match across namespaces",
			args: []string{"-namespace", "*", "test_job_restart_prod"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				ui.OutputWriter.Reset()
				ui.ErrorWriter.Reset()
			}()

			cmd := &JobRestartCommand{
				Meta: Meta{Ui: &cli.ConcurrentUi{Ui: ui}},
			}
			args := append([]string{"-address", url, "-yes"}, tc.args...)
			code := cmd.Run(args)

			if tc.expectedErr != "" {
				must.NonZero(t, code, must.Sprintf(
					"stdout: %s\n\nstderr: %s\n",
					ui.OutputWriter.String(),
					ui.ErrorWriter.String()),
				)
				must.StrContains(t, ui.ErrorWriter.String(), tc.expectedErr)
			} else {
				must.Zero(t, code, must.Sprintf(
					"stdout: %s\n\nstderr: %s\n",
					ui.OutputWriter.String(),
					ui.ErrorWriter.String()),
				)
			}
		})
	}
}

func TestJobRestartCommand_noAllocs(t *testing.T) {
	ci.Parallel(t)

	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

	// Start client and server and wait for node to be ready.
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()

	waitForNodes(t, client)

	// Register test job with impossible constraint so it doesn't get allocs.
	jobID := "test_job_restart_no_allocs"
	job := testJob(jobID)
	job.Datacenters = []string{"invalid"}

	resp, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)

	code := waitForSuccess(ui, client, fullId, t, resp.EvalID)
	must.Eq(t, 2, code) // Placement is expected to fail so exit code is not 0.
	ui.OutputWriter.Reset()

	// Run job restart command and expect it to exit without restarts.
	code = cmd.Run([]string{
		"-address", url,
		"-yes",
		jobID,
	})
	must.Zero(t, code, must.Sprintf(
		"stdout: %s\n\nstderr: %s\n",
		ui.OutputWriter.String(),
		ui.ErrorWriter.String()),
	)
	must.StrContains(t, ui.OutputWriter.String(), "No allocations to restart")
}

func TestJobRestartCommand_rescheduleFail(t *testing.T) {
	ci.Parallel(t)

	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

	// Start client and server and wait for node to be ready.
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()

	waitForNodes(t, client)

	// Register test job with 3 allocs.
	jobID := "test_job_restart_reschedule_fail"
	job := testJob(jobID)
	job.Type = pointer.Of(api.JobTypeService)
	job.TaskGroups[0].Count = pointer.Of(3)
	job.TaskGroups[0].Tasks[0].Config = map[string]any{"run_for": "10m"}

	resp, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)

	code := waitForSuccess(ui, client, fullId, t, resp.EvalID)
	must.Zero(t, code, must.Sprintf(
		"stdout: %s\n\nstderr: %s\n",
		ui.OutputWriter.String(),
		ui.ErrorWriter.String()),
	)
	ui.OutputWriter.Reset()

	// Wait for allocs to be running.
	allocs, _, err := client.Jobs().Allocations(jobID, true, nil)
	must.NoError(t, err)
	for _, alloc := range allocs {
		waitForAllocRunning(t, client, alloc.ID)
	}

	// Mark node as ineligible to prevent allocs from being replaced.
	nodeID := srv.Agent.Client().NodeID()
	client.Nodes().ToggleEligibility(nodeID, false, nil)

	// Run job restart command and expect it to fail.
	code = cmd.Run([]string{
		"-address", url,
		"-batch-size", "2",
		"-reschedule",
		"-yes",
		jobID,
	})
	must.One(t, code)
	must.StrContains(t, ui.ErrorWriter.String(), "No nodes were eligible for evaluation")
}

func TestJobRestartCommand_monitorReplacementAlloc(t *testing.T) {
	ci.Parallel(t)

	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

	srv, client, _ := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	// Register test job and update it twice so we end up with three
	// allocations, one replacing the next one.
	jobID := "test_job_restart_monitor_replacement"
	job := testJob(jobID)

	for i := 1; i <= 3; i++ {
		job.TaskGroups[0].Tasks[0].Config["run_for"] = fmt.Sprintf("%ds", i)
		resp, _, err := client.Jobs().Register(job, nil)
		must.NoError(t, err)

		code := waitForSuccess(ui, client, fullId, t, resp.EvalID)
		must.Zero(t, code, must.Sprintf(
			"stdout: %s\n\nstderr: %s\n",
			ui.OutputWriter.String(),
			ui.ErrorWriter.String()),
		)
	}
	ui.OutputWriter.Reset()

	// Prepare the command internals. We want to run a specific function and
	// target a specific allocation, so we can't run the full command.
	cmd.client = client
	cmd.verbose = true
	cmd.length = fullId

	// Fetch, sort, and monitor the oldest allocation.
	allocs, _, err := client.Jobs().Allocations(jobID, true, nil)
	must.NoError(t, err)
	sort.Slice(allocs, func(i, j int) bool {
		return allocs[i].CreateIndex < allocs[j].CreateIndex
	})
	allocs[0].NextAllocation = "" // the command read it before it was replaced

	errCh := make(chan error)
	go cmd.monitorReplacementAlloc(context.Background(), AllocationListStubWithJob{
		AllocationListStub: allocs[0],
		Job:                job,
	}, errCh)

	// Make sure the command doesn't get stuck and that we traverse the
	// follow-up allocations properly.
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			select {
			case err := <-errCh:
				return err
			default:
				return fmt.Errorf("waiting for response")
			}
		}),
		wait.Timeout(time.Duration(testutil.TestMultiplier()*3)*time.Second),
	))
	must.StrContains(t, ui.OutputWriter.String(), fmt.Sprintf("%q replaced by %q", allocs[0].ID, allocs[1].ID))
	must.StrContains(t, ui.OutputWriter.String(), fmt.Sprintf("%q replaced by %q", allocs[1].ID, allocs[2].ID))
	must.StrContains(t, ui.OutputWriter.String(), fmt.Sprintf("%q is %q", allocs[2].ID, api.AllocClientStatusRunning))
}

// TestJobRestartCommand_monitorReplacementAlloc_returned: the allocation named a stopped
// replacement when it was stopped. The command waits for the new one.
func TestJobRestartCommand_monitorReplacementAlloc_returned(t *testing.T) {
	ci.Parallel(t)
	for _, status := range []string{"running", "failed"} {
		t.Run(status, func(t *testing.T) {
			srv, client, _ := testServer(t, false, nil)
			defer srv.Shutdown()
			state := srv.Agent.Server().State()
			job := mock.Job()
			alloc := func(desired, status string) *structs.Allocation {
				a := mock.Alloc()
				a.Job, a.JobID, a.DesiredStatus, a.ClientStatus = job, job.ID, desired, status
				return a
			}
			upsert := func(allocs ...*structs.Allocation) {
				index, err := state.LatestIndex()
				must.NoError(t, err)
				must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, index+10, allocs))
			}
			returned, old := alloc("run", status), alloc("stop", "complete")
			returned.NextAllocation = old.ID
			upsert(returned, old)
			stub := AllocationListStubWithJob{AllocationListStub: &api.AllocationListStub{
				ID: returned.ID, DesiredStatus: "run", ClientStatus: status, NextAllocation: old.ID}}

			ui := cli.NewMockUi()
			cmd := &JobRestartCommand{Meta: Meta{Ui: ui}, client: client, length: fullId}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go cmd.monitorReplacementAlloc(ctx, stub, errCh)
			select {
			case err := <-errCh:
				t.Fatalf("ended before the replacement: %v", err)
			case <-time.After(500 * time.Millisecond):
			}

			next := alloc("run", "running")
			next.PreviousAllocation = returned.ID
			upsert(next)
			select {
			case err := <-errCh:
				must.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatalf("the new replacement was not found: %s", ui.OutputWriter.String())
			}
			must.StrContains(t, ui.OutputWriter.String(), fmt.Sprintf("%q replaced by %q", returned.ID, next.ID))
			must.StrNotContains(t, ui.OutputWriter.String(), old.ID)
		})
	}
}

func TestJobRestartCommand_activeDeployment(t *testing.T) {
	ci.Parallel(t)

	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	// Register test job and update it once to trigger a deployment.
	jobID := "test_job_restart_deployment"
	job := testJob(jobID)
	job.Type = pointer.Of(api.JobTypeService)
	job.Update = &api.UpdateStrategy{
		Canary:      pointer.Of(1),
		AutoPromote: pointer.Of(false),
	}

	_, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)

	_, _, err = client.Jobs().Register(job, nil)
	must.NoError(t, err)

	// Wait for a deployment to be running.
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			deployments, _, err := client.Jobs().Deployments(jobID, true, nil)
			if err != nil {
				return err
			}
			for _, d := range deployments {
				if d.Status == api.DeploymentStatusRunning {
					return nil
				}
			}
			return fmt.Errorf("no running deployments")
		}),
		wait.Timeout(time.Duration(testutil.TestMultiplier()*3)*time.Second),
	))

	// Run job restart command and expect it to fail.
	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

	code := cmd.Run([]string{
		"-address", url,
		"-on-error", jobRestartOnErrorFail,
		"-verbose",
		jobID,
	})
	must.One(t, code)
	must.RegexMatch(t, regexp.MustCompile(`Deployment .+ is "running"`), ui.ErrorWriter.String())
}

func TestJobRestartCommand_ACL(t *testing.T) {
	ci.Parallel(t)

	// Start server with ACL enabled.
	srv, client, url := testServer(t, true, func(c *agent.Config) {
		c.ACL.Enabled = true
	})
	defer srv.Shutdown()

	rootTokenOpts := &api.WriteOptions{
		AuthToken: srv.RootToken.SecretID,
	}

	// Register test job.
	jobID := "test_job_restart_acl"
	job := testJob(jobID)
	_, _, err := client.Jobs().Register(job, rootTokenOpts)
	must.NoError(t, err)

	// Wait for allocs to be running.
	waitForJobAllocsStatus(t, client, jobID, api.AllocClientStatusRunning, srv.RootToken.SecretID)

	testCases := []struct {
		name        string
		jobPrefix   bool
		aclPolicy   string
		expectedErr string
	}{
		{
			name:        "no token",
			aclPolicy:   "",
			expectedErr: api.PermissionDeniedErrorContent,
		},
		{
			name: "alloc-lifecycle not enough",
			aclPolicy: `
namespace "default" {
	capabilities = ["alloc-lifecycle"]
}
`,
			expectedErr: api.PermissionDeniedErrorContent,
		},
		{
			name: "read-job not enough",
			aclPolicy: `
namespace "default" {
	capabilities = ["read-job"]
}
`,
			expectedErr: api.PermissionDeniedErrorContent,
		},
		{
			name: "alloc-lifecycle and read-job allowed",
			aclPolicy: `
namespace "default" {
	capabilities = ["alloc-lifecycle", "read-job"]
}
`,
		},
		{
			name: "job prefix requires list-jobs",
			aclPolicy: `
namespace "default" {
	capabilities = ["alloc-lifecycle", "read-job"]
}
`,
			jobPrefix:   true,
			expectedErr: "job not found",
		},
		{
			name: "job prefix works with list-jobs",
			aclPolicy: `
namespace "default" {
	capabilities = ["list-jobs", "alloc-lifecycle", "read-job"]
}
`,
			jobPrefix: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ui := cli.NewMockUi()
			cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}
			args := []string{
				"-address", url,
				"-yes",
			}

			if tc.aclPolicy != "" {
				// Create ACL token with test case policy.
				policy := &api.ACLPolicy{
					Name:  nonAlphaNum.ReplaceAllString(tc.name, "-"),
					Rules: tc.aclPolicy,
				}
				_, err := client.ACLPolicies().Upsert(policy, rootTokenOpts)
				must.NoError(t, err)

				token := &api.ACLToken{
					Type:     "client",
					Policies: []string{policy.Name},
				}
				token, _, err = client.ACLTokens().Create(token, rootTokenOpts)
				must.NoError(t, err)

				// Set token in command args.
				args = append(args, "-token", token.SecretID)
			}

			// Add job ID or job ID prefix to the command.
			if tc.jobPrefix {
				args = append(args, jobID[0:3])
			} else {
				args = append(args, jobID)
			}

			// Run command.
			code := cmd.Run(args)
			if tc.expectedErr == "" {
				must.Zero(t, code, must.Sprintf(
					"stdout: %s\n\nstderr: %s\n",
					ui.OutputWriter.String(),
					ui.ErrorWriter.String()),
				)
			} else {
				must.One(t, code, must.Sprintf(
					"stdout: %s\n\nstderr: %s\n",
					ui.OutputWriter.String(),
					ui.ErrorWriter.String()),
				)
				must.StrContains(t, ui.ErrorWriter.String(), tc.expectedErr)
			}
		})
	}
}

// TestJobRestartCommand_ACL_system: only an evaluation replaces a stopped allocation of
// a system job. A token that may not evaluate the job stops nothing.
func TestJobRestartCommand_ACL_system(t *testing.T) {
	ci.Parallel(t)

	srv, client, url := testServer(t, true, func(c *agent.Config) {
		c.ACL.Enabled = true
	})
	defer srv.Shutdown()
	root := srv.RootToken.SecretID

	jobID := "test_job_restart_acl_system"
	job := testJob(jobID)
	job.Type = pointer.Of(api.JobTypeSystem)
	job.TaskGroups[0].Count = nil
	job.TaskGroups[0].ReschedulePolicy = nil
	_, _, err := client.Jobs().Register(job, &api.WriteOptions{AuthToken: root})
	must.NoError(t, err)
	waitForJobAllocsStatus(t, client, jobID, api.AllocClientStatusRunning, root)

	q := &api.QueryOptions{AuthToken: root}
	before, _, err := client.Jobs().Allocations(jobID, true, q)
	must.NoError(t, err)
	must.Len(t, 1, before)

	for _, tc := range []struct {
		capabilities string
		code, allocs int
	}{
		{`"alloc-lifecycle", "read-job"`, 1, 1},
		{`"alloc-lifecycle", "read-job", "submit-job"`, 0, 2},
	} {
		policy := &api.ACLPolicy{
			Name:  fmt.Sprintf("restart-%d", tc.allocs),
			Rules: fmt.Sprintf(`namespace "default" { capabilities = [%s] }`, tc.capabilities),
		}
		_, err := client.ACLPolicies().Upsert(policy, &api.WriteOptions{AuthToken: root})
		must.NoError(t, err)
		token, _, err := client.ACLTokens().Create(&api.ACLToken{Type: "client", Policies: []string{policy.Name}}, &api.WriteOptions{AuthToken: root})
		must.NoError(t, err)

		ui := cli.NewMockUi()
		cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run([]string{"-address", url, "-yes", "-reschedule", "-token", token.SecretID, jobID})
		output := must.Sprintf("stdout: %s\n\nstderr: %s\n", ui.OutputWriter.String(), ui.ErrorWriter.String())
		must.Eq(t, tc.code, code, output)
		if tc.code != 0 {
			must.StrContains(t, ui.ErrorWriter.String(), api.PermissionDeniedErrorContent)
		}

		after, _, err := client.Jobs().Allocations(jobID, true, q)
		must.NoError(t, err)
		must.Len(t, tc.allocs, after, output)
		if tc.allocs == 1 {
			must.Eq(t, api.AllocDesiredStatusRun, after[0].DesiredStatus, must.Sprint("the allocation was stopped"))
			info, _, err := client.Allocations().Info(after[0].ID, q)
			must.NoError(t, err)
			must.False(t, info.DesiredTransition.ShouldMigrate(), must.Sprint("the allocation was asked to stop"))
		}
	}
}

// TODO(luiz): update once alloc restart supports -no-shutdown-delay.
func TestJobRestartCommand_shutdownDelay_reschedule(t *testing.T) {
	ci.Parallel(t)

	// Start client and server and wait for node to be ready.
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()

	waitForNodes(t, client)

	testCases := []struct {
		name          string
		args          []string
		shutdownDelay bool
	}{
		{
			name:          "job reschedule with shutdown delay by default",
			args:          []string{"-reschedule"},
			shutdownDelay: true,
		},
		{
			name:          "job reschedule no shutdown delay",
			args:          []string{"-reschedule", "-no-shutdown-delay"},
			shutdownDelay: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ui := cli.NewMockUi()
			cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

			// Register job with 2 allocations and shutdown_delay.
			shutdownDelay := 3 * time.Second
			jobID := nonAlphaNum.ReplaceAllString(tc.name, "-")

			job := testJob(jobID)
			job.Type = pointer.Of(api.JobTypeService)
			job.TaskGroups[0].Count = pointer.Of(2)
			job.TaskGroups[0].Tasks[0].Config = map[string]any{"run_for": "10m"}
			job.TaskGroups[0].Tasks[0].ShutdownDelay = shutdownDelay
			job.TaskGroups[0].Tasks[0].Services = []*api.Service{{
				Name:     "service",
				Provider: "nomad",
			}}

			resp, _, err := client.Jobs().Register(job, nil)
			must.NoError(t, err)

			code := waitForSuccess(ui, client, fullId, t, resp.EvalID)
			must.Zero(t, code, must.Sprintf(
				"stdout:\n%s\n\nstderr:\n%s\n",
				ui.OutputWriter.String(),
				ui.ErrorWriter.String()),
			)
			ui.OutputWriter.Reset()

			// Wait for alloc to be running.
			allocStubs, _, err := client.Jobs().Allocations(jobID, true, nil)
			must.NoError(t, err)
			for _, alloc := range allocStubs {
				waitForAllocRunning(t, client, alloc.ID)
			}

			// Add address and job ID to the command and run.
			args := []string{
				"-address", url,
				"-batch-size", "1",
				"-batch-wait", "0",
				"-yes",
			}
			args = append(args, tc.args...)
			args = append(args, jobID)

			code = cmd.Run(args)
			must.Zero(t, code, must.Sprintf(
				"stdout:\n%s\n\nstderr:\n%s\n",
				ui.OutputWriter.String(),
				ui.ErrorWriter.String()),
			)

			// Wait for all allocs to restart.
			reschedules := map[string]bool{}
			for _, alloc := range allocStubs {
				reschedules[alloc.ID] = true
			}
			allocs := waitAllocsRescheduled(t, client, reschedules)

			// Check that allocs have shutdown delay event.
			for _, alloc := range allocs {
				for _, s := range alloc.TaskStates {
					var killedEv *api.TaskEvent
					var killingEv *api.TaskEvent
					for _, ev := range s.Events {
						if strings.Contains(ev.Type, "Killed") {
							killedEv = ev
						}
						if strings.Contains(ev.Type, "Killing") {
							killingEv = ev
						}
					}

					diff := killedEv.Time - killingEv.Time
					if tc.shutdownDelay {
						must.GreaterEq(t, shutdownDelay, time.Duration(diff))
					} else {
						// The delay is skipped; what is left is the shutdown
						// time of the task.
						must.Less(t, time.Second, time.Duration(diff))
					}
				}
			}
		})
	}
}

func TestJobRestartCommand_filterAllocs(t *testing.T) {
	ci.Parallel(t)

	task1 := api.NewTask("task_1", "mock_driver")
	task2 := api.NewTask("task_2", "mock_driver")
	task3 := api.NewTask("task_3", "mock_driver")

	jobV1 := api.NewServiceJob("example", "example", "global", 1).
		AddTaskGroup(
			api.NewTaskGroup("group_1", 1).
				AddTask(task1),
		).
		AddTaskGroup(
			api.NewTaskGroup("group_2", 1).
				AddTask(task1).
				AddTask(task2),
		).
		AddTaskGroup(
			api.NewTaskGroup("group_3", 1).
				AddTask(task3),
		)
	jobV1.Version = pointer.Of(uint64(1))

	jobV2 := api.NewServiceJob("example", "example", "global", 1).
		AddTaskGroup(
			api.NewTaskGroup("group_1", 1).
				AddTask(task1),
		).
		AddTaskGroup(
			api.NewTaskGroup("group_2", 1).
				AddTask(task2),
		)
	jobV2.Version = pointer.Of(uint64(2))

	allAllocs := []AllocationListStubWithJob{}
	allocs := map[string]AllocationListStubWithJob{}
	for _, job := range []*api.Job{jobV1, jobV2} {
		for _, tg := range job.TaskGroups {
			for _, desired := range []string{api.AllocDesiredStatusRun, api.AllocDesiredStatusStop} {
				for _, client := range []string{api.AllocClientStatusRunning, api.AllocClientStatusComplete} {
					key := fmt.Sprintf("job_v%d_%s_%s_%s", *job.Version, *tg.Name, desired, client)
					alloc := AllocationListStubWithJob{
						AllocationListStub: &api.AllocationListStub{
							ID:            key,
							JobVersion:    *job.Version,
							TaskGroup:     *tg.Name,
							DesiredStatus: desired,
							ClientStatus:  client,
						},
						Job: job,
					}
					allocs[key] = alloc
					allAllocs = append(allAllocs, alloc)

					// Allocations with a replacement must always be skipped.
					replacedAlloc := AllocationListStubWithJob{
						AllocationListStub: &api.AllocationListStub{
							ID:             key,
							JobVersion:     *job.Version,
							TaskGroup:      *tg.Name,
							DesiredStatus:  desired,
							ClientStatus:   client,
							NextAllocation: alloc.ID,
						},
						Job: job,
					}
					allocs[key+"_replaced"] = replacedAlloc
					allAllocs = append(allAllocs, replacedAlloc)
				}
			}
		}
	}

	testCases := []struct {
		name           string
		args           []string
		expectedAllocs []AllocationListStubWithJob
	}{
		{
			name: "skip by group",
			args: []string{"-group", "group_1"},
			expectedAllocs: []AllocationListStubWithJob{
				allocs["job_v1_group_1_run_running"],
				allocs["job_v1_group_1_run_complete"],
				allocs["job_v1_group_1_stop_running"],
				allocs["job_v2_group_1_run_running"],
				allocs["job_v2_group_1_run_complete"],
				allocs["job_v2_group_1_stop_running"],
			},
		},
		{
			name: "skip by old group",
			args: []string{"-group", "group_3"},
			expectedAllocs: []AllocationListStubWithJob{
				allocs["job_v1_group_3_run_running"],
				allocs["job_v1_group_3_run_complete"],
				allocs["job_v1_group_3_stop_running"],
			},
		},
		{
			name: "skip by task",
			args: []string{"-task", "task_2"},
			expectedAllocs: []AllocationListStubWithJob{
				allocs["job_v1_group_2_run_running"],
				allocs["job_v1_group_2_run_complete"],
				allocs["job_v1_group_2_stop_running"],
				allocs["job_v2_group_2_run_running"],
				allocs["job_v2_group_2_run_complete"],
				allocs["job_v2_group_2_stop_running"],
			},
		},
		{
			name: "skip by old task",
			args: []string{"-task", "task_3"},
			expectedAllocs: []AllocationListStubWithJob{
				allocs["job_v1_group_3_run_running"],
				allocs["job_v1_group_3_run_complete"],
				allocs["job_v1_group_3_stop_running"],
			},
		},
		{
			name: "skip by group and task",
			args: []string{
				"-group", "group_1",
				"-group", "group_2",
				"-task", "task_2",
			},
			// Only group_2 has task_2 in all job versions.
			expectedAllocs: []AllocationListStubWithJob{
				allocs["job_v1_group_2_run_running"],
				allocs["job_v1_group_2_run_complete"],
				allocs["job_v1_group_2_stop_running"],
				allocs["job_v2_group_2_run_running"],
				allocs["job_v2_group_2_run_complete"],
				allocs["job_v2_group_2_stop_running"],
			},
		},
		{
			name: "skip by status",
			args: []string{},
			expectedAllocs: []AllocationListStubWithJob{
				allocs["job_v1_group_1_run_running"],
				allocs["job_v1_group_1_run_complete"],
				allocs["job_v1_group_1_stop_running"],
				allocs["job_v1_group_2_run_running"],
				allocs["job_v1_group_2_run_complete"],
				allocs["job_v1_group_2_stop_running"],
				allocs["job_v1_group_3_run_running"],
				allocs["job_v1_group_3_run_complete"],
				allocs["job_v1_group_3_stop_running"],
				allocs["job_v2_group_1_run_running"],
				allocs["job_v2_group_1_run_complete"],
				allocs["job_v2_group_1_stop_running"],
				allocs["job_v2_group_2_run_running"],
				allocs["job_v2_group_2_run_complete"],
				allocs["job_v2_group_2_stop_running"],
			},
		},
		{
			name:           "no matches by group",
			args:           []string{"-group", "group_404"},
			expectedAllocs: []AllocationListStubWithJob{},
		},
		{
			name:           "no matches by task",
			args:           []string{"-task", "task_404"},
			expectedAllocs: []AllocationListStubWithJob{},
		},
		{
			name: "no matches by task with group",
			args: []string{
				"-group", "group_1",
				"-task", "task_2", // group_1 never has task_2.
			},
			expectedAllocs: []AllocationListStubWithJob{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ui := cli.NewMockUi()
			cmd := &JobRestartCommand{
				Meta: Meta{Ui: &cli.ConcurrentUi{Ui: ui}},
			}

			args := append(tc.args, "-verbose", "-yes", "example")
			code, err := cmd.parseAndValidate(args)
			must.NoError(t, err)
			must.Zero(t, code, must.Sprintf(
				"stdout: %s\n\nstderr: %s\n",
				ui.OutputWriter.String(),
				ui.ErrorWriter.String()),
			)

			got := cmd.filterAllocs(allAllocs)
			must.SliceEqFunc(t, tc.expectedAllocs, got, func(a, b AllocationListStubWithJob) bool {
				return a.ID == b.ID
			})

			expected := set.FromFunc(tc.expectedAllocs, func(a AllocationListStubWithJob) string {
				return a.ID
			})
			for _, a := range allAllocs {
				if !expected.Contains(a.ID) {
					must.StrContains(t, ui.OutputWriter.String(), fmt.Sprintf("Skipping allocation %q", a.ID))
				}
			}
		})
	}
}

// TestJobRestartCommand_filterAllocs_returned: the client of an allocation was away and
// came back. The allocation still names the replacement of that time, which was stopped.
func TestJobRestartCommand_filterAllocs_returned(t *testing.T) {
	ci.Parallel(t)
	const run, stop = api.AllocDesiredStatusRun, api.AllocDesiredStatusStop
	alloc := func(id, desired, client, next string) AllocationListStubWithJob {
		return AllocationListStubWithJob{AllocationListStub: &api.AllocationListStub{
			ID: id, DesiredStatus: desired, ClientStatus: client, NextAllocation: next}}
	}
	back := func(id string) AllocationListStubWithJob { // stopped at the return
		a := alloc(id, stop, "complete", "")
		a.DesiredDescription = allocReconnectedDescription
		return a
	}
	system := func(a AllocationListStubWithJob) AllocationListStubWithJob {
		a.JobType = api.JobTypeSystem
		return a
	}
	for _, tc := range []struct {
		name   string
		allocs []AllocationListStubWithJob
		want   []string
	}{
		{"the replacement was stopped", []AllocationListStubWithJob{alloc("a", run, "running", "b"), alloc("b", stop, "running", "")}, []string{"a", "b"}},
		{"it was stopped and ended", []AllocationListStubWithJob{alloc("a", run, "running", "b"), alloc("b", stop, "complete", "")}, []string{"a"}},
		{"it is gone", []AllocationListStubWithJob{alloc("a", run, "running", "b")}, []string{"a"}},
		{"it runs", []AllocationListStubWithJob{alloc("a", run, "running", "b"), alloc("b", run, "running", "")}, []string{"b"}},
		{"its own replacement runs", []AllocationListStubWithJob{alloc("a", run, "running", "b"), alloc("b", stop, "complete", "c"), alloc("c", run, "running", "")}, []string{"c"}},
		{"the allocation was stopped", []AllocationListStubWithJob{alloc("a", stop, "running", "b"), alloc("b", stop, "complete", "")}, nil},
		{"the client is away", []AllocationListStubWithJob{alloc("a", run, "unknown", "b"), alloc("b", stop, "complete", "")}, nil},
		{"it failed later", []AllocationListStubWithJob{alloc("a", run, "failed", "b"), back("b")}, []string{"a"}},
		{"it failed later and the replacement is gone", []AllocationListStubWithJob{alloc("a", run, "failed", "b")}, []string{"a"}},
		{"it failed later, two replacements", []AllocationListStubWithJob{alloc("a", run, "failed", "b"), alloc("b", stop, "failed", "c"), back("c")}, []string{"a"}},
		{"it failed and the replacement runs", []AllocationListStubWithJob{alloc("a", run, "failed", "b"), alloc("b", run, "running", "")}, []string{"b"}},
		{"the client is away again", []AllocationListStubWithJob{alloc("a", run, "unknown", "b"), back("b")}, []string{"a"}},
		{"the client is away again and the replacement runs", []AllocationListStubWithJob{alloc("a", run, "unknown", "b"), alloc("b", run, "running", "")}, []string{"b"}},
		{"it was stopped later", []AllocationListStubWithJob{alloc("a", stop, "running", "b"), back("b")}, []string{"a"}},
		{"a failed one of a system job", []AllocationListStubWithJob{system(alloc("a", run, "failed", "b")), system(alloc("b", stop, "complete", ""))}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &JobRestartCommand{Meta: Meta{Ui: cli.NewMockUi()}, groups: set.New[string](0), tasks: set.New[string](0)}
			var got []string
			for _, a := range cmd.filterAllocs(tc.allocs) {
				got = append(got, a.ID)
			}
			must.Eq(t, tc.want, got)
		})
	}
}

// TestAllocReconnectedDescription: the command knows a replacement that was stopped at the
// return of a client only by the text of the scheduler.
func TestAllocReconnectedDescription(t *testing.T) {
	ci.Parallel(t)
	source, err := os.ReadFile("../scheduler/generic_sched.go")
	must.NoError(t, err)
	must.StrContains(t, string(source), fmt.Sprintf("allocReconnected = %q", allocReconnectedDescription))
}

func TestJobRestartCommand_onErrorFail(t *testing.T) {
	ci.Parallel(t)

	ui := cli.NewMockUi()
	cmd := &JobRestartCommand{Meta: Meta{Ui: ui}}

	// Start client and server and wait for node to be ready.
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()

	parsedURL, err := neturl.Parse(url)
	must.NoError(t, err)

	waitForNodes(t, client)

	// Register a job with 3 allocations.
	jobID := "test_job_restart_command_fail_on_error"
	job := testJob(jobID)
	job.TaskGroups[0].Count = pointer.Of(3)

	resp, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)

	code := waitForSuccess(ui, client, fullId, t, resp.EvalID)
	must.Zero(t, code, must.Sprintf(
		"stdout: %s\n\nstderr: %s\n",
		ui.OutputWriter.String(),
		ui.ErrorWriter.String()),
	)
	ui.OutputWriter.Reset()

	// Create a proxy to inject an error after 2 allocation restarts.
	// Also counts how many restart requests are made so we can check that the
	// command stops after the error happens.
	var allocRestarts int32
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		ModifyResponse: func(resp *http.Response) error {
			if strings.HasSuffix(resp.Request.URL.Path, "/restart") {
				count := atomic.AddInt32(&allocRestarts, 1)
				if count == 2 {
					return fmt.Errorf("fail")
				}
			}
			return nil
		},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(parsedURL)
		},
	})
	defer proxy.Close()

	// Run command with -fail-on-error.
	// Expect only 2 restarts requests even though there are 3 allocations.
	code = cmd.Run([]string{
		"-address", proxy.URL,
		"-on-error", jobRestartOnErrorFail,
		jobID,
	})
	must.One(t, code)
	must.Eq(t, 2, allocRestarts)
}

// waitTasksRestarted blocks until the given allocations have restarted or not.
// Returns a list with updated state of the allocations.
//
// To determine if a restart happened the function looks for a "Restart
// Signaled" event in the list of task events. Allocations that are reused
// between tests may contain a restart event from a past test case, leading to
// false positives.
//
// The restarts map contains values structured as group:task:<expect restart?>.
func waitTasksRestarted(
	t *testing.T,
	client *api.Client,
	allocs []*api.AllocationListStub,
	restarts map[string]map[string]bool,
) []*api.Allocation {
	t.Helper()

	var newAllocs []*api.Allocation
	testutil.WaitForResult(func() (bool, error) {
		newAllocs = make([]*api.Allocation, 0, len(allocs))

		for _, alloc := range allocs {
			if _, ok := restarts[alloc.TaskGroup]; !ok {
				t.Fatalf("Missing group %q in restarts map", alloc.TaskGroup)
			}

			// Skip allocations that are not supposed to be running.
			if alloc.DesiredStatus != api.AllocDesiredStatusRun {
				continue
			}

			updated, _, err := client.Allocations().Info(alloc.ID, nil)
			if err != nil {
				return false, err
			}
			newAllocs = append(newAllocs, updated)

			for task, state := range updated.TaskStates {
				restarted := false
				for _, ev := range state.Events {
					if ev.Type == api.TaskRestartSignal {
						restarted = true
						break
					}
				}

				if restarted && !restarts[updated.TaskGroup][task] {
					return false, fmt.Errorf(
						"task %q in alloc %s for group %q not expected to restart",
						task, updated.ID, updated.TaskGroup,
					)
				}
				if !restarted && restarts[updated.TaskGroup][task] {
					return false, fmt.Errorf(
						"task %q in alloc %s for group %q expected to restart but didn't",
						task, updated.ID, updated.TaskGroup,
					)
				}
			}
		}
		return true, nil
	}, func(err error) {
		must.NoError(t, err)
	})

	return newAllocs
}

// waitAllocsRescheduled blocks until the given allocations have been
// rescueduled or not. Returns a list with updated state of the allocations.
//
// To determined if an allocation has been rescheduled the function looks for
// a non-empty NextAllocation field.
//
// The reschedules map maps allocation IDs to a boolean indicating if a
// reschedule is expected for that allocation.
func waitAllocsRescheduled(t *testing.T, client *api.Client, reschedules map[string]bool) []*api.Allocation {
	t.Helper()

	var newAllocs []*api.Allocation
	testutil.WaitForResult(func() (bool, error) {
		newAllocs = make([]*api.Allocation, 0, len(reschedules))

		for allocID, reschedule := range reschedules {
			alloc, _, err := client.Allocations().Info(allocID, nil)
			if err != nil {
				return false, err
			}
			newAllocs = append(newAllocs, alloc)

			wasRescheduled := alloc.NextAllocation != ""
			if wasRescheduled && !reschedule {
				return false, fmt.Errorf("alloc %s not expected to be rescheduled", alloc.ID)
			}
			if !wasRescheduled && reschedule {
				return false, fmt.Errorf("alloc %s expected to be rescheduled but wasn't", alloc.ID)
			}
		}
		return true, nil
	}, func(err error) {
		must.NoError(t, err)
	})

	return newAllocs
}

// getRestartBatches returns a list of allocations per batch of restarts.
//
// Since restarts are issued concurrently, it's expected that allocations in
// the same batch were asked to restart at fairly close times, so a 1s delay
// between them may be enough to indicate a new batch. The times are those of the
// event that waitTasksRestarted waits for: the client sets LastRestart only
// later, once the old task has ended.
func getRestartBatches(allocs []*api.Allocation, groups []string, task string) [][]*api.Allocation {
	groupsSet := set.From(groups)
	batches := [][]*api.Allocation{}

	type allocRestart struct {
		alloc   *api.Allocation
		restart time.Time
	}

	restarts := make([]allocRestart, 0, len(allocs))
	for _, alloc := range allocs {
		if !groupsSet.Contains(alloc.TaskGroup) {
			continue
		}

		r := allocRestart{alloc: alloc}
		for _, ev := range alloc.TaskStates[task].Events {
			if ev.Type == api.TaskRestartSignal {
				r.restart = time.Unix(0, ev.Time)
			}
		}
		restarts = append(restarts, r)
	}

	sort.Slice(restarts, func(i, j int) bool {
		return restarts[i].restart.Before(restarts[j].restart)
	})

	prev := restarts[0].restart
	batch := []*api.Allocation{}
	for _, r := range restarts {
		if r.restart.Sub(prev) >= time.Second {
			prev = r.restart
			batches = append(batches, batch)
			batch = []*api.Allocation{}
		}
		batch = append(batch, r.alloc)
	}
	batches = append(batches, batch)

	return batches
}

func TestJobRestartCommand_restartJobType(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "", restartJobType(nil))
	must.Eq(t, "", restartJobType(&api.Job{}))
	must.Eq(t, api.JobTypeSystem, restartJobType(&api.Job{Type: pointer.Of(api.JobTypeSystem)}))
}
