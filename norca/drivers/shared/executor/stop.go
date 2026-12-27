// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"errors"
	"fmt"
	"time"

	"github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// shutdownTime is how long an executor may take to answer Shutdown, beside the grace period of
// the task. It waits up to 15 seconds for the end of a task that it killed, and removes the
// container after that.
var shutdownTime = time.Minute

// StopTask stops a task through its executor, for drivers.DriverPlugin.StopTask. An executor
// that does not answer in time is killed, and what is left of the task is stopped, as when the
// executor was gone: else the stop of the task would wait for ever. trace is that of
// StopOrphans.
func StopTask(logger hclog.Logger, executor Executor, client *plugin.Client, cfg *drivers.TaskConfig, trace leftover.Trace,
	signal string, grace time.Duration) error {
	err := executor.Shutdown(signal, grace)
	switch {
	case err == nil || client.Exited():
		return nil
	case status.Code(err) == codes.DeadlineExceeded:
		logger.Error("the executor of the task does not answer, killing it", "alloc_id", cfg.AllocID, "task", cfg.Name)
		ended := pluginutils.Kill(client)
		if err := StopOrphans(logger, cfg, trace); err != nil || ended {
			return err
		}
		return errors.New("the executor of the task did not end when it was killed")
	}
	return fmt.Errorf("executor Shutdown failed: %v", err)
}

// DestroyTask ends the executor of a task, and what is left of the task when the executor is
// gone or could not stop it, for drivers.DriverPlugin.DestroyTask.
func DestroyTask(logger hclog.Logger, executor Executor, client *plugin.Client, cfg *drivers.TaskConfig, trace leftover.Trace) error {
	supervised := !client.Exited()
	if supervised {
		if err := executor.Shutdown("", 0); err != nil {
			logger.Error("destroying executor failed", "error", err)
			supervised = false
		}
		pluginutils.Kill(client)
	}
	if supervised {
		return nil
	}
	return StopOrphans(logger, cfg, trace)
}
