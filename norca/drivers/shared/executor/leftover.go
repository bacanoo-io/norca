// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// StopLeftover stops the executor of an interrupted start of a task, and the processes that it
// started. It does the work of drivers.LeftoverStopper for the drivers with an executor.
//
// The executor is found by its command line, which names a file in the directory of the task.
// When the executor has ended as well, the cgroup of the task leads to its processes. Without
// a cgroup of its own (all but Linux with cgroups v2) such processes are not found: when the
// client has lost its state, the answer is ErrLeftoverUnknown then. Windows ends the task with
// its executor.
func StopLeftover(ctx context.Context, logger hclog.Logger, start *drivers.TaskStart, timeout time.Duration, signal string) (bool, error) {
	logger = logger.With("alloc_id", start.AllocID, "task", start.Name)
	cgroup := leftover.TaskCgroup(start)
	found, err := leftover.Search{
		Owner:  func(args []string) bool { return isExecutorOf(args, start.TaskDir) },
		Cgroup: cgroup,
	}.Stop(ctx, logger, timeout, signal)
	if err != nil {
		return found, err
	}
	known, stopped, err := removeContainers(logger, start.TaskDir)
	if err != nil {
		return found || stopped, err
	}
	if start.StateLost && !found && !known && cgroup == "" && runtime.GOOS != "windows" {
		return false, drivers.ErrLeftoverUnknown
	}
	return found || stopped, nil
}

// StopOrphans stops what is left of a task whose executor is gone: it crashed, was killed or
// cannot be reached any more. Else the processes would go on beside the next run of the task.
// trace is empty for a task in a container, whose saved state leads to its processes. When the
// executor ended in the right way, nothing is left.
func StopOrphans(logger hclog.Logger, cfg *drivers.TaskConfig, trace leftover.Trace) error {
	start := drivers.NewTaskStart(cfg)
	// also the one that a task has when the client gave none
	start.CgroupPath = CgroupResources(cfg).LinuxResources.CpusetCgroupPath
	logger = logger.With("alloc_id", start.AllocID, "task", start.Name)
	cgroup := leftover.TaskCgroup(start)
	if cgroup == "" {
		cgroup = trace.Cgroup
	}
	found, err := leftover.Search{
		Owner:  func(args []string) bool { return isExecutorOf(args, start.TaskDir) },
		Cgroup: cgroup,
		Main:   trace.Main,
	}.Stop(context.Background(), logger, 0, "")
	if err == nil {
		var stopped bool
		_, stopped, err = removeContainers(logger, start.TaskDir)
		found = found || stopped
	}
	if err != nil {
		logger.Error("failed to stop the processes of a task whose executor is gone; some may be left", "error", err)
		return fmt.Errorf("failed to stop the processes of a task whose executor is gone: %w", err)
	}
	if found {
		logger.Warn("the executor of the task was gone; the processes that were left are stopped")
	}
	return nil
}

// isExecutorOf tells whether the arguments are those of CreateExecutor for the task that has
// the directory.
func isExecutorOf(args []string, taskDir string) bool {
	if len(args) < 3 || args[1] != "executor" {
		return false
	}
	var config ExecutorConfig
	if err := json.Unmarshal([]byte(strings.Join(args[2:], " ")), &config); err != nil {
		return false
	}
	return config.LogFile != "" && filepath.Dir(config.LogFile) == filepath.Clean(taskDir)
}
