// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package cgutil

import (
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

func TestCgroupInitSchedule_Total(t *testing.T) {
	ci.Parallel(t)

	// The default tries for about 10 s, not longer.
	must.Eq(t, 9750*time.Millisecond, defaultCgroupInitSchedule.total())
}

func TestRetryCgroupInit(t *testing.T) {
	ci.Parallel(t)

	sched := cgroupInitSchedule{base: time.Millisecond, limit: 4 * time.Millisecond, attempts: 4}
	notReady := &CgroupInitError{Path: "/sys/fs/cgroup/nomad.slice", Step: "create the parent cgroup", Err: errors.New("no such file or directory")}

	t.Run("ready on a later try", func(t *testing.T) {
		calls := 0
		m, err := retryCgroupInit(sched, testlog.HCLogger(t), func() (CpusetManager, error) {
			calls++
			if calls < 3 {
				return nil, notReady
			}
			return new(NoopCpusetManager), nil
		})
		must.NoError(t, err)
		must.NotNil(t, m)
		must.Eq(t, 3, calls)
	})

	t.Run("never ready", func(t *testing.T) {
		calls := 0
		m, err := retryCgroupInit(sched, testlog.HCLogger(t), func() (CpusetManager, error) {
			calls++
			return nil, notReady
		})
		must.Nil(t, m)
		must.Eq(t, 4, calls)
		must.ErrorContains(t, err, "cgroup /sys/fs/cgroup/nomad.slice: failed to create the parent cgroup: no such file or directory")
		must.ErrorContains(t, err, "after 4 tries")
		var initErr *CgroupInitError
		must.True(t, errors.As(err, &initErr))
	})
}
