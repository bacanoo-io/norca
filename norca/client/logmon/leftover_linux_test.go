// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package logmon

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
)

// The log process of a task whose address is lost is found by its command line, and that of
// another task stays.
func TestStopLeftover(t *testing.T) {
	ci.Parallel(t)
	dir, logger := t.TempDir(), testlog.HCLogger(t)
	_, lost, err := LaunchLogMon(logger, dir, "web", nil)
	must.NoError(t, err)
	defer lost.Kill()
	_, other, err := LaunchLogMon(logger, dir, "web-2", nil)
	must.NoError(t, err)
	defer other.Kill()

	must.NoError(t, StopLeftover(context.Background(), logger, dir, "web"))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(lost.Exited), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
	must.False(t, other.Exited())
	must.NoError(t, StopLeftover(context.Background(), logger, dir, "web"))
}
