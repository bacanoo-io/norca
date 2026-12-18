// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package qemu

import (
	"bufio"
	"context"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/shared/executor"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// vmExecutor is the executor of a VM that exits when its guest powers off.
type vmExecutor struct {
	executor.Executor
	exited chan struct{}

	mu        sync.Mutex
	shutdowns []time.Duration
}

func (e *vmExecutor) Wait(ctx context.Context) (*executor.ProcessState, error) {
	select {
	case <-e.exited:
		return &executor.ProcessState{Time: time.Now()}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *vmExecutor) Shutdown(_ string, grace time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.shutdowns = append(e.shutdowns, grace)
	return nil
}

// fakeMonitor is a QEMU monitor socket whose guest takes powerOff to power
// off after system_powerdown; a negative powerOff never powers off.
func fakeMonitor(t *testing.T, powerOff time.Duration, exited chan struct{}) string {
	path := filepath.Join(t.TempDir(), qemuMonitorSocketName)
	l, err := net.Listen("unix", path)
	must.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, _ := bufio.NewReader(conn).ReadString('\n')
		if line == qemuGracefulShutdownMsg && powerOff >= 0 {
			time.Sleep(powerOff)
			close(exited)
		}
	}()
	return path
}

func TestQemuDriver_StopTask_GracefulShutdown(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name          string
		powerOff      time.Duration
		wantShutdowns []time.Duration
	}{
		{name: "guest powers off in the kill timeout", powerOff: 300 * time.Millisecond, wantShutdowns: nil},
		{name: "guest does not power off", powerOff: -1, wantShutdowns: []time.Duration{0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			d := NewQemuDriver(ctx, testlog.HCLogger(t)).(*Driver)

			exec := &vmExecutor{exited: make(chan struct{})}
			h := &taskHandle{
				exec:        exec,
				pid:         42,
				logger:      testlog.HCLogger(t),
				monitorPath: fakeMonitor(t, tc.powerOff, exec.exited),
				taskConfig:  &drivers.TaskConfig{ID: "vm"},
				procState:   drivers.TaskStateRunning,
			}
			d.tasks.Set("vm", h)

			must.NoError(t, d.StopTask("vm", time.Second, "SIGINT"))
			exec.mu.Lock()
			defer exec.mu.Unlock()
			must.Eq(t, tc.wantShutdowns, exec.shutdowns)
		})
	}
}
