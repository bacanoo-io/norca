// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"fmt"
	"time"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// NewDriverHandle returns a handle for task operations on a specific task. task returns the
// task as the last update of the allocation has it.
func NewDriverHandle(
	driver drivers.DriverPlugin,
	taskID string,
	task func() *structs.Task,
	maxKillTimeout time.Duration,
	net *drivers.DriverNetwork) *DriverHandle {
	return &DriverHandle{
		driver:         driver,
		net:            net,
		taskID:         taskID,
		task:           task,
		maxKillTimeout: maxKillTimeout,
	}
}

// DriverHandle encapsulates a driver plugin client and task identifier and exposes
// an api to perform driver operations on the task
type DriverHandle struct {
	driver         drivers.DriverPlugin
	net            *drivers.DriverNetwork
	taskID         string
	task           func() *structs.Task
	maxKillTimeout time.Duration
	killSignal     string // instead of the one of the task, if set
}

func (h *DriverHandle) ID() string {
	return h.taskID
}

func (h *DriverHandle) WaitCh(ctx context.Context) (<-chan *drivers.ExitResult, error) {
	return h.driver.WaitTask(ctx, h.taskID)
}

// SetKillSignal allows overriding the signal sent to kill the task.
func (h *DriverHandle) SetKillSignal(signal string) {
	h.killSignal = signal
}

// Kill stops the task with the kill_timeout and the kill_signal that the job has now: an
// update in place can have changed them since the task started (Norca).
func (h *DriverHandle) Kill() error {
	task := h.task()
	signal := task.KillSignal
	if h.killSignal != "" {
		signal = h.killSignal
	}
	return h.driver.StopTask(h.taskID, min(task.KillTimeout, h.maxKillTimeout), signal)
}

func (h *DriverHandle) Stats(ctx context.Context, interval time.Duration) (<-chan *cstructs.TaskResourceUsage, error) {
	return h.driver.TaskStats(ctx, h.taskID, interval)
}

func (h *DriverHandle) Signal(s string) error {
	return h.driver.SignalTask(h.taskID, s)
}

// Exec is the handled used by client endpoint handler to invoke the appropriate task driver exec.
func (h *DriverHandle) Exec(timeout time.Duration, cmd string, args []string) ([]byte, int, error) {
	command := append([]string{cmd}, args...)
	res, err := h.driver.ExecTask(h.taskID, command, timeout)
	if err != nil {
		return nil, 0, err
	}
	return res.Stdout, res.ExitResult.ExitCode, res.ExitResult.Err
}

// ExecStreaming is the handled used by client endpoint handler to invoke the appropriate task driver exec.
// while allowing to stream input and output
func (h *DriverHandle) ExecStreaming(ctx context.Context,
	command []string,
	tty bool,
	stream drivers.ExecTaskStream) error {

	if impl, ok := h.driver.(drivers.ExecTaskStreamingRawDriver); ok {
		return impl.ExecTaskStreamingRaw(ctx, h.taskID, command, tty, stream)
	}

	d, ok := h.driver.(drivers.ExecTaskStreamingDriver)
	if !ok {
		return fmt.Errorf("task driver does not support exec")
	}

	execOpts, doneCh := drivers.StreamToExecOptions(
		ctx, command, tty, stream)

	result, err := d.ExecTaskStreaming(ctx, h.taskID, execOpts)

	execOpts.Stdout.Close()
	execOpts.Stderr.Close()

	// The caller writes to the stream next, so the copying of the output ends
	// before that. It may be stuck when the user is gone.
	var copyErr error
	select {
	case copyErr = <-doneCh:
	case <-ctx.Done():
		return fmt.Errorf("the exec session was ended: %w", ctx.Err())
	}

	if err != nil {
		return err
	}
	if copyErr != nil {
		return copyErr
	}

	return stream.Send(drivers.NewExecStreamingResponseExit(result.ExitCode))
}

func (h *DriverHandle) Network() *drivers.DriverNetwork {
	return h.net
}
