// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/resources"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/mitchellh/go-ps"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestScanPids(t *testing.T) {
	ci.Parallel(t)
	p1 := NewFakeProcess(2, 5)
	p2 := NewFakeProcess(10, 2)
	p3 := NewFakeProcess(15, 6)
	p4 := NewFakeProcess(3, 10)
	p5 := NewFakeProcess(20, 18)

	nomadPids, err := scanPids(5, []ps.Process{p1, p2, p3, p4, p5})
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if len(nomadPids) != 4 {
		t.Fatalf("expected: 4, actual: %v", len(nomadPids))
	}
}

// TestPidCollector_NotTheExecutor checks that the usage of a task has its own
// processes only. The executor is the parent of the task and in its cgroup, so
// both ways to find the processes name it too.
func TestPidCollector_NotTheExecutor(t *testing.T) {
	ci.Parallel(t)

	executor, task := os.Getpid(), os.Getppid()
	c := newPidCollector(testlog.HCLogger(t))
	stopCh := make(chan interface{})
	defer close(stopCh)
	go c.collectPids(stopCh, func() (resources.PIDs, error) {
		return scanPids(executor, []ps.Process{NewFakeProcess(task, executor)})
	})

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			usage, err := c.pidStats()
			must.NoError(t, err)
			must.MapNotContainsKey(t, usage, strconv.Itoa(executor))
			return len(usage) == 1
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(10*time.Millisecond),
	))
}

type FakeProcess struct {
	pid  int
	ppid int
}

func (f FakeProcess) Pid() int {
	return f.pid
}

func (f FakeProcess) PPid() int {
	return f.ppid
}

func (f FakeProcess) Executable() string {
	return "fake"
}

func NewFakeProcess(pid int, ppid int) ps.Process {
	return FakeProcess{pid: pid, ppid: ppid}
}
