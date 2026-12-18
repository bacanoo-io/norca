// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package cgutil

import (
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/hashicorp/go-hclog"
)

// CgroupInitError is a failure to set up the cgroup in which the client runs
// its tasks. It names the cgroup path, the step and the cause.
type CgroupInitError struct {
	Path string
	Step string
	Err  error
}

func (e *CgroupInitError) Error() string {
	return fmt.Sprintf("cgroup %s: failed to %s: %v", e.Path, e.Step, e.Err)
}

func (e *CgroupInitError) Unwrap() error { return e.Err }

// cgroupInitSchedule bounds the tries of the cgroup setup at client start.
type cgroupInitSchedule struct {
	base     time.Duration
	limit    time.Duration
	attempts int
}

// defaultCgroupInitSchedule tries 8 times, waiting 0.25, 0.5, 1, 2, 2, 2
// and 2 seconds in between: under 10 seconds in all. At boot the cgroup
// hierarchy, its controllers or the systemd slice of the parent may appear
// shortly after the agent starts.
var defaultCgroupInitSchedule = cgroupInitSchedule{
	base:     250 * time.Millisecond,
	limit:    2 * time.Second,
	attempts: 8,
}

// total returns the time the schedule waits in all when every try fails.
func (s cgroupInitSchedule) total() time.Duration {
	var d time.Duration
	for i := 0; i < s.attempts-1; i++ {
		d += helper.Backoff(s.base, s.limit, uint64(i))
	}
	return d
}

// retryCgroupInit runs setup until it succeeds or the schedule runs out, and
// returns the error of the last try.
func retryCgroupInit(sched cgroupInitSchedule, logger hclog.Logger, setup func() (CpusetManager, error)) (CpusetManager, error) {
	var err error
	for attempt := 0; attempt < sched.attempts; attempt++ {
		if attempt > 0 {
			wait := helper.Backoff(sched.base, sched.limit, uint64(attempt-1))
			logger.Warn("cgroup setup failed, trying again", "error", err,
				"attempt", attempt, "attempts", sched.attempts, "wait", wait)
			time.Sleep(wait)
		}
		var m CpusetManager
		if m, err = setup(); err == nil {
			return m, nil
		}
	}
	return nil, fmt.Errorf("cgroup setup failed after %d tries in %s: %w",
		sched.attempts, sched.total(), err)
}
