// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package ci

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Freeze stops a process with SIGSTOP and returns when all of its threads
// stand still. The signal alone is not enough: it returns before the threads
// stop, and on a busy machine one of them can still answer a request.
func Freeze(t testing.TB, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("process %d cannot be stopped: %v", pid, err)
	}
	for end := time.Now().Add(10 * time.Second); !standsStill(pid); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("process %d still runs 10 seconds after SIGSTOP", pid)
		}
	}
}

// standsStill reports whether every thread of a process is stopped.
func standsStill(pid int) bool {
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
