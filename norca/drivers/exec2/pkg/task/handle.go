// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package task

import (
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/shim"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"oss.indeed.com/go/libtime"
)

type latestStats struct {
	timestamp   time.Time
	utilization *resources.Utilization
}

// A Handle is used by the driver plugin to keep track of active tasks.
//
// Handle must be comletetly thread-safe; all operations must go through
// the lock.
type Handle struct {
	lock sync.RWMutex

	runner    shim.ExecTwo
	config    *drivers.TaskConfig
	state     drivers.TaskState
	started   time.Time
	completed time.Time
	result    *drivers.ExitResult
	clock     libtime.Clock
	pid       int
	done      chan struct{}
	stats     latestStats
}

// NewHandle returns the handle of a task that runs since started, or has
// ended while nobody waited for it.
func NewHandle(runner shim.ExecTwo, config *drivers.TaskConfig, started time.Time) *Handle {
	h := &Handle{
		pid:     runner.Process().PID,
		runner:  runner,
		config:  config,
		state:   drivers.TaskStateRunning,
		clock:   libtime.SystemClock(),
		started: started,
		done:    make(chan struct{}),
	}
	go h.wait()
	return h
}

// wait is the only one that gets the result of the runner.
func (h *Handle) wait() {
	result := <-h.runner.WaitCh()

	h.lock.Lock()
	defer h.lock.Unlock()
	h.state = drivers.TaskStateExited
	if result.Err != nil {
		h.state = drivers.TaskStateUnknown
	}
	h.result = result
	h.completed = h.clock.Now()
	close(h.done)
}

// Done is closed when the task has ended; Status has the result then.
func (h *Handle) Done() <-chan struct{} {
	return h.done
}

func (h *Handle) Stats() *resources.Utilization {
	const cacheTTL = 10 * time.Second

	h.lock.Lock()
	defer h.lock.Unlock()

	elapsed := time.Since(h.stats.timestamp)
	if h.stats.utilization == nil || elapsed > cacheTTL {
		h.stats.utilization = h.runner.Stats()
		h.stats.timestamp = time.Now()
	}

	return h.stats.utilization
}

func (h *Handle) IsRunning() bool {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.state == drivers.TaskStateRunning
}

func (h *Handle) Status() *drivers.TaskStatus {
	h.lock.RLock()
	defer h.lock.RUnlock()

	return &drivers.TaskStatus{
		ID:          h.config.ID,
		Name:        h.config.Name,
		State:       h.state,
		StartedAt:   h.started,
		CompletedAt: h.completed,
		ExitResult:  h.result,
		DriverAttributes: map[string]string{
			"pid": strconv.Itoa(h.pid),
		},
	}
}

func (h *Handle) Signal(s syscall.Signal) error {
	return h.runner.Signal(s)
}

func (h *Handle) Kill() error {
	return h.runner.Kill()
}

func (h *Handle) Stop(signal syscall.Signal, timeout time.Duration) error {
	return h.runner.Stop(signal, timeout)
}
