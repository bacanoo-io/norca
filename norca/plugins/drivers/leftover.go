// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivers

import (
	"context"
	"errors"
	"path/filepath"
	"time"
)

// ErrLeftoverUnknown is the answer of a driver that has no way to tell whether processes of a
// task are left.
var ErrLeftoverUnknown = errors.New("the driver cannot tell whether a process is left")

// TaskStart names one start of a task by what finds its processes again. The client saves
// it before the driver starts the task, so there is no handle and no process ID in it.
type TaskStart struct {
	// ID is the ID that the driver was to give the task. It is another one in each start.
	ID string

	AllocID string

	// Name is the name of the task
	Name string

	// TaskDir is the directory of the task on the host
	TaskDir string

	// CgroupPath is the CpusetCgroupPath of the task. Only with cgroups v2 is it a cgroup
	// of this task alone.
	CgroupPath string

	// StateLost is set when the client has lost all that it knew of the task: also the ID
	// is empty. The process may be of any start, and may have run for long.
	StateLost bool
}

// NewTaskStart returns the start of the task with the config.
func NewTaskStart(cfg *TaskConfig) *TaskStart {
	start := &TaskStart{
		ID:      cfg.ID,
		AllocID: cfg.AllocID,
		Name:    cfg.Name,
		TaskDir: filepath.Join(cfg.AllocDir, cfg.Name),
	}
	if cfg.Resources != nil && cfg.Resources.LinuxResources != nil {
		start.CgroupPath = cfg.Resources.LinuxResources.CpusetCgroupPath
	}
	return start
}

// LeftoverStopper is a driver that finds what an interrupted start of a task has left
// running, without a handle. It is no part of the protocol of external driver plugins.
type LeftoverStopper interface {
	// StopLeftover stops the processes of the start, as StopTask does with the timeout and
	// the signal, and returns when they are gone. found is false when there was none. It
	// may be called again for the same start, also after the client ended in the middle of
	// it. When ctx ends, it returns the error of ctx, and processes may be left.
	//
	// With StateLost, found is false only when the driver is sure that there is none. When it
	// has no way to look, it returns ErrLeftoverUnknown.
	StopLeftover(ctx context.Context, start *TaskStart, timeout time.Duration, signal string) (found bool, err error)
}
