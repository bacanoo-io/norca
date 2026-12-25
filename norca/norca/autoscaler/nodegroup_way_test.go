// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// The provider refuses the machines of a, and b has stopped and tries a node, which is slow.
// While it is to join nobody asks a, so nothing says any more that a is refused. The work stays
// with b until its node has joined or failed, and then a is asked, once more before b.
func TestWay_ATryIsNotBrokenOff(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setSpec("workers-b", "replicas", float64(2)) // a is the smaller one
	c.objects.setStatus("workers-b", map[string]any{"replicas": float64(2)})
	c.setWork(bigWork(3, "dc-a"))
	c.setJoin("workers-b", "TooManyFailures", 50*time.Minute)
	c.looks(1)
	must.Eq(t, int64(4), c.scale("workers-a"))
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("False", "Quota")})
	c.looks(8)
	must.Eq(t, int64(4), c.scale("workers-a"))

	c.setJoin("workers-b", reasonRetryDue, time.Hour)
	c.looks(1)
	must.Eq(t, int64(5), c.scale("workers-b"))
	must.Eq(t, int64(1), c.scale("workers-a"))
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("True", "Requested")})
	c.setJoin("workers-b", reasonWaitingForJoin, 0)
	for i := range 2 * 17 { // 17 minutes
		if i == 10 {
			c.setStopped("workers-b", reasonWaitingForJoin, 0, true)
		}
		c.looks(1)
		must.Eq(t, int64(5), c.scale("workers-b"), must.Sprintf("look %d", i))
		must.Eq(t, int64(1), c.scale("workers-a"), must.Sprintf("look %d", i))
	}
	c.setJoin("workers-b", "TooManyFailures", 0)
	c.looks(1)
	must.Eq(t, int64(4), c.scale("workers-a"))
	must.Eq(t, int64(2), c.scale("workers-b"))
}

// Only a try that began before the time of the refused group came holds it up, so groups that
// try nodes one after the other do not keep it from being asked for good.
func TestWay_ALaterTryDoesNotHold(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b", "workers-c")
	c.setWork(nil)
	c.setJoin("workers-b", "TooManyFailures", 0)
	c.setJoin("workers-c", "TooManyFailures", 0)
	c.setWork(bigWork(3, "dc-a"))
	c.looks(1)
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("False", "Quota")})
	c.looks(8)
	c.setWork(nil)
	c.looks(1)
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("True", "Requested")})

	// b tries from now on, and c from the eighth minute, 5 minutes after it: both for themselves.
	isRefused := func() bool { return c.h.runner.refused["workers-a"] != nil }
	c.setJoin("workers-b", reasonWaitingForJoin, 0)
	c.looks(24)
	c.setJoin("workers-c", reasonWaitingForJoin, 0)
	c.looks(14)
	must.True(t, isRefused())
	c.setJoin("workers-b", "TooManyFailures", 0)
	c.looks(1)
	must.False(t, isRefused())
}
