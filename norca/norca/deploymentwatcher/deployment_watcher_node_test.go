// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// nodeCase is a deployment of two allocations with a progress deadline of a second. One is
// placed, and the other is blocked.
type nodeCase struct {
	*deadlineCase
	first    *structs.Allocation
	blocked  *structs.Evaluation
	isComing atomic.Bool
}

func newNodeCase(t *testing.T) *nodeCase {
	c := &nodeCase{deadlineCase: newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 2}})}
	first := c.stopWatcher()
	c.isComing.Store(true)
	c.blocked = mock.BlockedEval()
	c.blocked.Namespace, c.blocked.JobID, c.blocked.TriggeredBy = c.j.Namespace, c.j.ID, structs.EvalTriggerQueuedAllocs
	c.blocked.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {}}
	must.NoError(t, c.m.state.UpsertEvals(structs.MsgTypeTestSetup, c.m.nextIndex(), []*structs.Evaluation{c.blocked}))
	c.first = c.place("web", false)
	w := c.watcher(first)
	w.nodeIsComing = func(namespace, job, group string) bool {
		return namespace == c.j.Namespace && job == c.j.ID && group == "web" && c.isComing.Load()
	}
	w.nodeRecheck = 50 * time.Millisecond
	go w.watch()
	return c
}

// placeNow places an allocation now, in the place of old when it is not nil.
func (c *nodeCase) placeNow(old *structs.Allocation) *structs.Allocation {
	c.t.Helper()
	a := c.first.Copy()
	a.ID, a.CreateTime, a.PreviousAllocation = uuid.Generate(), time.Now().UnixNano(), ""
	a.DeploymentStatus = &structs.AllocDeploymentStatus{}
	if old != nil {
		a.PreviousAllocation = old.ID
	}
	c.upsert(a)
	return a
}

func (c *nodeCase) unhealthy(a *structs.Allocation) {
	c.t.Helper()
	a = a.Copy()
	a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(false), Timestamp: time.Now()}
	c.upsert(a)
}

// The time does not run while the allocation that is missing waits for a node that is coming.
// When it is placed, it has the whole time.
func TestDeploymentWatcher_NodeIsComing(t *testing.T) {
	ci.Parallel(t)
	c := newNodeCase(t)
	c.healthy(c.first)
	time.Sleep(1800 * time.Millisecond)
	must.Eq(t, structs.DeploymentStatusRunning, c.status())
	placed := time.Now()
	c.placeNow(nil)
	c.isComing.Store(false)
	c.failsAfter(placed)
}

func TestDeploymentWatcher_NodeIsComing_Healthy(t *testing.T) {
	ci.Parallel(t)
	c := newNodeCase(t)
	c.healthy(c.first)
	time.Sleep(1500 * time.Millisecond)
	a := c.placeNow(nil)
	c.isComing.Store(false)
	time.Sleep(700 * time.Millisecond)
	c.healthy(a)
	time.Sleep(1500 * time.Millisecond)
	must.Eq(t, structs.DeploymentStatusRunning, c.status())
}

// Once no node is coming any more, the time that was over ends the deployment.
func TestDeploymentWatcher_NodeIsComing_NoMore(t *testing.T) {
	ci.Parallel(t)
	c := newNodeCase(t)
	time.Sleep(1500 * time.Millisecond)
	must.Eq(t, structs.DeploymentStatusRunning, c.status())
	c.isComing.Store(false)
	time.Sleep(300 * time.Millisecond)
	must.Eq(t, structs.DeploymentStatusFailed, c.status())
}

// The time runs when something else is wrong: an allocation is unhealthy, nothing is blocked,
// the other work of the job is, or it waits for longer than an hour.
func TestDeploymentWatcher_NodeIsComing_TimeRuns(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name string
		do   func(c *nodeCase)
	}{
		{"unhealthy", func(c *nodeCase) { c.unhealthy(c.first) }},
		{"unhealthy, and the node came", func(c *nodeCase) {
			c.unhealthy(c.first)
			time.Sleep(500 * time.Millisecond)
			c.placeNow(nil)
		}},
		{"nothing is blocked", func(c *nodeCase) {
			eval := c.blocked.Copy()
			eval.Status = structs.EvalStatusComplete
			must.NoError(c.t, c.m.state.UpsertEvals(structs.MsgTypeTestSetup, c.m.nextIndex(), []*structs.Evaluation{eval}))
		}},
		{"another group is blocked", func(c *nodeCase) {
			eval := c.blocked.Copy()
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"api": {}}
			must.NoError(c.t, c.m.state.UpsertEvals(structs.MsgTypeTestSetup, c.m.nextIndex(), []*structs.Evaluation{eval}))
		}},
		{"one is placed again and again", func(c *nodeCase) {
			c.isComing.Store(false)
			a := c.first
			for range 4 {
				time.Sleep(200 * time.Millisecond)
				c.change(a, structs.AllocClientStatusLost, structs.AllocDesiredStatusStop)
				a = c.placeNow(a)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c := newNodeCase(t)
			from := time.Now()
			tc.do(c)
			c.failsAfter(from)
			must.Less(t, 1600*time.Millisecond, time.Since(from))
		})
	}
}

// A node that never comes keeps the deployment for an hour at most, by the time in the state.
func TestDeploymentWatcher_NodeIsComing_AnHour(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 2}})
	w := c.watcher(c.stopWatcher())
	eval := mock.BlockedEval()
	eval.Namespace, eval.JobID = c.j.Namespace, c.j.ID
	eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {}}
	must.NoError(t, c.m.state.UpsertEvals(structs.MsgTypeTestSetup, c.m.nextIndex(), []*structs.Evaluation{eval}))
	c.place("web", false)
	w.nodeIsComing = func(string, string, string) bool { return true }
	deadline := c.stored().TaskGroups["web"].RequireProgressBy
	for after, expected := range map[time.Duration]bool{time.Minute: false, 59 * time.Minute: false, 61 * time.Minute: true} {
		w.now = func() time.Time { return deadline.Add(after) }
		res, err := w.checkDeadline()
		must.NoError(t, err)
		must.Eq(t, expected, res.fail, must.Sprint(after))
		must.Eq(t, !expected, res.waits, must.Sprint(after))
	}
}
