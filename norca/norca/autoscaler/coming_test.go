// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func (c *raisedCluster) isComing() bool {
	return c.h.runner.coming.isComing(targetKey{namespace: "default", job: "web", group: "g"}, c.h.clock.Now())
}

// aged is a cluster whose leader is no new one any more.
func (c *raisedCluster) aged() *raisedCluster {
	c.t.Helper()
	work := c.h.deps.BlockedDemand
	c.h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return nil }
	c.looks(5)
	c.h.deps.BlockedDemand = work
	must.False(c.t, c.isComing())
	return c
}

// A node is coming for the work from the look that asks for it until the node is there, also
// when it is slow. Then the scheduler has the time of three looks to place the work.
func TestComing_WhileANodeJoins(t *testing.T) {
	ci.Parallel(t)
	c := newRaisedCluster(t).aged()
	c.looks(1)
	must.True(t, c.isComing())
	must.Eq(t, int64(3), specReplicas(t, c.h, "workers-a"))

	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"joining": float64(2)})
	c.looks(8)
	must.True(t, c.isComing())
	c.objects.setStatus("workers-a", map[string]any{"joining": float64(0),
		"nodes": []any{map[string]any{"instance": "i-1", "slow": true}, map[string]any{"instance": "i-2", "slow": true}}})
	c.looks(20)
	must.True(t, c.isComing(), must.Sprint("slow nodes"))

	c.h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return nil }
	c.looks(1)
	must.True(t, c.isComing(), must.Sprint("just after it"))
	c.looks(2)
	must.False(t, c.isComing())
}

// No node is coming for work that no group helps.
func TestComing_NoneForUnhelpedWork(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name   string
		change func(c *raisedCluster)
	}{
		{"the group is at its maximum", func(c *raisedCluster) { c.setSpec("workers-a", "max", float64(1)) }},
		{"a dry run", func(c *raisedCluster) { c.setSpec("workers-a", "enforce", false) }},
		{"the group has stopped", func(c *raisedCluster) { c.setStopped("workers-a", "TooManyFailures", 0, false) }},
		{"the provider makes no node", func(c *raisedCluster) {
			c.objects.setStatus("workers-a", map[string]any{"conditions": []any{map[string]any{
				"type": condProviderAvailable, "status": "False", "reason": "NoHeartbeat", "message": "no heartbeat"}}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRaisedCluster(t).aged()
			tc.change(c)
			c.looks(6)
			must.False(t, c.isComing())
		})
	}
	t.Run("a stopped group that tries a node", func(t *testing.T) {
		c := newRaisedCluster(t).aged()
		c.setSpec("workers-a", "replicas", float64(3))
		c.setStopped("workers-a", reasonWaitingForJoin, 1, false)
		c.objects.setStatus("workers-a", map[string]any{"join": map[string]any{"since": c.h.clock.Now().Format(time.RFC3339)}})
		c.looks(1)
		must.True(t, c.isComing())
	})
}

// A new leader does not know at once which nodes are coming, so it says for ownLook that one
// may be. So does a server that is about to run the autoscaler, but not one that has it off.
func TestAutoscaler_NodeIsComing(t *testing.T) {
	ci.Parallel(t)
	c := newRaisedCluster(t)
	c.h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return nil }
	must.True(t, c.isComing())
	c.looks(3)
	must.True(t, c.isComing())
	c.looks(2)
	must.False(t, c.isComing())

	a := New(hclog.NewNullLogger(), DefaultConfig(), c.h.deps)
	a.now = c.h.clock.Now
	off := DefaultConfig()
	off.Enabled = false
	a.config.Enabled = true
	must.True(t, a.NodeIsComing("default", "web", "g"), must.Sprint("before it is told of the leadership"))
	a.runner.Store(c.h.runner)
	must.False(t, a.NodeIsComing("default", "web", "g"))
	c.h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return bigWork(2, "dc-a") }
	c.looks(1)
	must.True(t, a.NodeIsComing(structs.DefaultNamespace, "web", "g"))
	must.False(t, a.NodeIsComing(structs.DefaultNamespace, "web", "other"))
	a.SetConfig(off)
	must.False(t, a.NodeIsComing(structs.DefaultNamespace, "web", "g"))
}
