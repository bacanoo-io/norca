// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package external

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/external/externaltest"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// isStopped reports whether every thread of the process stands still.
func isStopped(pid int) bool {
	files, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stat", pid))
	for _, file := range files {
		stat, err := os.ReadFile(file)
		if err != nil {
			return false // the thread ended meanwhile: look again
		}
		// The state follows the name of the program, which is in parentheses.
		_, state, _ := strings.Cut(string(stat), ") ")
		if !strings.HasPrefix(state, "T") {
			return false
		}
	}
	return len(files) > 0
}

// A plugin process that stands still as a whole does not answer the request to
// end either. It is killed after hungAfter timeouts and started again, no call
// waits for longer than its timeout, and the shutdown ends.
//
// Not parallel: it lowers CallTimeout.
func TestLoader_FrozenProcessIsKilled(t *testing.T) {
	old := CallTimeout
	CallTimeout = 300 * time.Millisecond
	defer func() { CallTimeout = old }()

	dir := t.TempDir()
	externaltest.InstallPlugin(t, dir, "test-apm")
	l, clock := newTestLoader(t, dir)
	apm, err := l.APM("my-apm", "test-apm", nil, nil)
	must.NoError(t, err)
	inst := started(t, apm)

	freeze := func() int {
		inst.l.Lock()
		defer inst.l.Unlock()
		pid, err := strconv.Atoi(inst.client.ID())
		must.NoError(t, err)
		must.NoError(t, syscall.Kill(pid, syscall.SIGSTOP))
		// The signal returns before the threads stop, and one that still runs can answer a call.
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return isStopped(pid) }),
			wait.Timeout(10*time.Second), wait.Gap(time.Millisecond)))
		return pid
	}
	// A call that does not return fails the test, it does not hold it.
	call := func(limit time.Duration) error {
		t.Helper()
		errs := make(chan error, 1)
		go func() { _, err := apm.Query("1", testRange()); errs <- err }()
		select {
		case err := <-errs:
			return err
		case <-time.After(limit):
			t.Fatal("the call does not return")
			return nil
		}
	}

	pid := freeze()
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) }) // when the test fails
	for range hungAfter {
		must.Error(t, call(3*time.Second))
	}
	must.ErrorContains(t, call(3*time.Second), "next start attempt")

	// The next start waits for the end of the old process.
	clock.Advance(time.Hour)
	must.NoError(t, call(15*time.Second))
	must.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)

	pid = freeze()
	ended := make(chan struct{})
	go func() { l.Shutdown(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(15 * time.Second):
		t.Fatal("the shutdown does not end")
	}
	must.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
}
