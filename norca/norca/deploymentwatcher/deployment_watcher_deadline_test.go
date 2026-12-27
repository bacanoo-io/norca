// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	mocker "github.com/stretchr/testify/mock"
	"golang.org/x/time/rate"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// deadlineCase is a deployment of the groups with a progress deadline of a second.
type deadlineCase struct {
	t *testing.T
	w *Watcher
	m *mockBackend
	d *structs.Deployment
	j *structs.Job
}

func newDeadlineCase(t *testing.T, groups map[string]*structs.DeploymentState) *deadlineCase {
	w, m := testDeploymentWatcher(t, 1000.0, time.Millisecond)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil).Maybe()
	m.On("UpdateAllocDesiredTransition", mocker.Anything).Return(nil).Maybe()

	c := &deadlineCase{t: t, w: w, m: m, j: mock.Job(), d: mock.Deployment()}
	c.d.JobID, c.d.TaskGroups = c.j.ID, groups
	web := c.j.TaskGroups[0]
	web.Update = structs.DefaultUpdateStrategy.Copy()
	c.j.TaskGroups = nil
	for name, dstate := range groups {
		dstate.ProgressDeadline = time.Second
		tg := web.Copy()
		tg.Name, tg.Count, tg.Update.ProgressDeadline = name, dstate.DesiredTotal, time.Second
		c.j.TaskGroups = append(c.j.TaskGroups, tg)
	}
	must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, c.j))
	must.NoError(t, m.state.UpsertDeployment(m.nextIndex(), c.d))
	w.SetEnabled(true, m.state)
	return c
}

func (c *deadlineCase) upsert(allocs ...*structs.Allocation) {
	c.t.Helper()
	for _, a := range allocs {
		a.ModifyTime = time.Now().UnixNano()
	}
	must.NoError(c.t, c.m.state.UpsertAllocs(structs.MsgTypeTestSetup, c.m.nextIndex(), allocs))
}

func (c *deadlineCase) place(group string, canary bool) *structs.Allocation {
	c.t.Helper()
	a := mock.Alloc()
	a.Job, a.JobID, a.TaskGroup, a.DeploymentID = c.j, c.j.ID, group, c.d.ID
	a.ClientStatus = structs.AllocClientStatusRunning
	a.DeploymentStatus = &structs.AllocDeploymentStatus{Canary: canary}
	c.upsert(a)
	return a
}

// A healthy allocation was away and came back. When it is away again, the one in its
// place is not part of the deployment. It is replaced all the same.
func TestDeploymentWatcher_Deadline_ReplacedOutside(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 1}})
	a := c.place("web", false)
	c.healthy(a)
	stored, err := c.m.state.AllocByID(nil, a.ID)
	must.NoError(t, err)
	away := stored.Copy()
	for _, status := range []string{structs.AllocClientStatusUnknown, structs.AllocClientStatusRunning, structs.AllocClientStatusUnknown} {
		away.AppendState(structs.AllocStateFieldClientStatus, status)
	}
	away.ClientStatus = structs.AllocClientStatusUnknown
	c.upsert(away)
	next := away.Copy()
	next.ID, next.PreviousAllocation, next.CreateTime = uuid.Generate(), a.ID, time.Now().UnixNano()
	next.ClientStatus, next.DeploymentID, next.DeploymentStatus, next.AllocStates = structs.AllocClientStatusRunning, "", nil, nil
	c.upsert(next)

	snap, err := c.m.state.Snapshot()
	must.NoError(t, err)
	d, err := snap.DeploymentByID(nil, a.DeploymentID)
	must.NoError(t, err)
	progress, err := deploymentProgress(snap, d)
	must.NoError(t, err)
	must.False(t, progress["web"].enough)
}

// replace places the replacement of an allocation.
func (c *deadlineCase) replace(old *structs.Allocation) {
	c.t.Helper()
	a := old.Copy()
	a.ID, a.PreviousAllocation, a.CreateTime = uuid.Generate(), old.ID, time.Now().UnixNano()
	a.ClientStatus, a.DesiredStatus = structs.AllocClientStatusRunning, structs.AllocDesiredStatusRun
	a.DeploymentStatus = &structs.AllocDeploymentStatus{}
	c.upsert(a)
}

func (c *deadlineCase) healthy(allocs ...*structs.Allocation) {
	c.t.Helper()
	for i, a := range allocs {
		a = a.Copy()
		a.DeploymentStatus.Healthy, a.DeploymentStatus.Timestamp = pointer.Of(true), time.Now()
		allocs[i] = a
	}
	c.upsert(allocs...)
}

func (c *deadlineCase) change(a *structs.Allocation, client, desired string) {
	c.t.Helper()
	a = a.Copy()
	a.ClientStatus, a.DesiredStatus = client, desired
	c.upsert(a)
}

func (c *deadlineCase) status() string {
	c.t.Helper()
	d, err := c.m.state.DeploymentByID(nil, c.d.ID)
	must.NoError(c.t, err)
	return d.Status
}

// failsAfter checks that the deployment fails about a deadline after from, and not
// at once.
func (c *deadlineCase) failsAfter(from time.Time) {
	c.t.Helper()
	for c.status() == structs.DeploymentStatusRunning {
		must.Less(c.t, 5*time.Second, time.Since(from), must.Sprint("the deployment does not end"))
		time.Sleep(10 * time.Millisecond)
	}
	must.Eq(c.t, structs.DeploymentStatusFailed, c.status())
	must.Greater(c.t, 800*time.Millisecond, time.Since(from), must.Sprint("the deployment failed before the deadline"))
}

// A healthy allocation is gone, and the number of the healthy ones reaches the
// total with the rest. What replaces it does not get healthy, or nothing does: the
// deployment fails at the deadline.
func TestDeploymentWatcher_Deadline_HealthyGone(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name, client, desired string
		replaced              bool
	}{
		{"lost and replaced", structs.AllocClientStatusLost, structs.AllocDesiredStatusStop, true},
		{"lost without room", structs.AllocClientStatusLost, structs.AllocDesiredStatusStop, false},
		{"disconnected and replaced", structs.AllocClientStatusUnknown, structs.AllocDesiredStatusRun, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 2}})
			a, b := c.place("web", false), c.place("web", false)
			c.healthy(a, b)
			// The deadline of the group is over when the allocation goes
			time.Sleep(1200 * time.Millisecond)
			must.Eq(t, structs.DeploymentStatusRunning, c.status())
			gone := time.Now()
			stored, err := c.m.state.AllocByID(nil, b.ID)
			must.NoError(t, err)
			c.change(stored, tc.client, tc.desired)
			if tc.replaced {
				c.replace(b)
			}
			c.failsAfter(gone)
		})
	}
}

// The client of a healthy allocation is away, and the group waits for it: that is no
// lack of progress. When the allocation is lost, or is replaced after a delay, the group
// has the time of the deadline from then on.
func TestDeploymentWatcher_Deadline_DisconnectedWaits(t *testing.T) {
	ci.Parallel(t)
	for _, end := range []string{"lost", "replaced"} {
		t.Run(end, func(t *testing.T) {
			ci.Parallel(t)
			c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 1}})
			allocs := []*structs.Allocation{c.place("web", false)}
			c.healthy(allocs...)
			c.change(allocs[0], structs.AllocClientStatusUnknown, structs.AllocDesiredStatusRun)
			time.Sleep(1500 * time.Millisecond)
			must.Eq(t, structs.DeploymentStatusRunning, c.status())

			gone := time.Now()
			if end == "lost" {
				c.change(allocs[0], structs.AllocClientStatusLost, structs.AllocDesiredStatusStop)
			} else {
				c.replace(allocs[0])
			}
			c.failsAfter(gone)
		})
	}
}

// The replacement gets healthy in time: the deployment goes on.
func TestDeploymentWatcher_Deadline_ReplacementHealthy(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 1}})
	a := c.place("web", false)
	c.healthy(a)
	time.Sleep(1200 * time.Millisecond)
	stored, err := c.m.state.AllocByID(nil, a.ID)
	must.NoError(t, err)
	c.change(stored, structs.AllocClientStatusLost, structs.AllocDesiredStatusStop)
	b := c.place("web", false)
	time.Sleep(500 * time.Millisecond)
	c.healthy(b)
	time.Sleep(1500 * time.Millisecond)
	must.Eq(t, structs.DeploymentStatusRunning, c.status())
}

// The canary of one group is healthy and waits for its promotion, which has no
// deadline. The other group, which began later, has its own.
func TestDeploymentWatcher_Deadline_OtherGroupWaitsForPromotion(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{
		"canary": {DesiredTotal: 1, DesiredCanaries: 1},
		"web":    {DesiredTotal: 1},
	})
	c.healthy(c.place("canary", true))
	time.Sleep(600 * time.Millisecond)
	placed := time.Now()
	c.place("web", false)
	c.failsAfter(placed)
}

// A healthy canary is lost, and the one that replaces it does not get healthy: the
// deployment fails as with the first canary.
func TestDeploymentWatcher_Deadline_CanaryGone(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 2, DesiredCanaries: 1}})
	a := c.place("web", true)
	c.healthy(a)
	time.Sleep(1200 * time.Millisecond)
	must.Eq(t, structs.DeploymentStatusRunning, c.status())
	gone := time.Now()
	stored, err := c.m.state.AllocByID(nil, a.ID)
	must.NoError(t, err)
	c.change(stored, structs.AllocClientStatusLost, structs.AllocDesiredStatusStop)
	c.place("web", true)
	c.failsAfter(gone)
}

// stopWatcher stops the watcher of the deployment, and returns it.
func (c *deadlineCase) stopWatcher() *deploymentWatcher {
	c.t.Helper()
	for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(time.Millisecond) {
		c.w.l.Lock()
		w := c.w.watchers[c.d.ID]
		c.w.l.Unlock()
		if w != nil {
			w.StopWatch()
			return w
		}
	}
	c.t.Fatal("the deployment is not watched")
	return nil
}

// watcher returns a watcher in place of first that is told of nothing but what the
// test tells it.
func (c *deadlineCase) watcher(first *deploymentWatcher) *deploymentWatcher {
	c.t.Helper()
	return &deploymentWatcher{
		queryLimiter: first.queryLimiter, deploymentID: c.d.ID, deploymentUpdateCh: make(chan struct{}, 1), d: c.stored(), j: c.j,
		deploymentTriggers: c.w, state: first.state, logger: first.logger, ctx: c.w.ctx, exitFn: func() {}, now: time.Now,
		work: &c.w.work,
	}
}

// seesOnlyTheFirst lets a watcher read the allocations when it starts, and no more.
func seesOnlyTheFirst() *rate.Limiter {
	return rate.NewLimiter(rate.Every(time.Hour), 2)
}

func (c *deadlineCase) stored() *structs.Deployment {
	c.t.Helper()
	d, err := c.m.state.DeploymentByID(nil, c.d.ID)
	must.NoError(c.t, err)
	return d
}

// One of two allocations gets healthy just before the deadline, and the watcher has not
// heard of it when the time has come. The group has a new deadline in the state, and the
// deployment fails only at that one.
func TestDeploymentWatcher_Deadline_HealthyJustBefore(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 2}})
	first := c.stopWatcher()
	allocs := []*structs.Allocation{c.place("web", false)}
	c.place("web", false)
	deadline := c.stored().TaskGroups["web"].RequireProgressBy
	w := c.watcher(first)
	w.queryLimiter = seesOnlyTheFirst()
	go w.watch()

	time.Sleep(time.Until(deadline.Add(-200 * time.Millisecond)))
	healthy := time.Now()
	c.healthy(allocs...)
	time.Sleep(time.Until(deadline.Add(200 * time.Millisecond)))
	must.Eq(t, structs.DeploymentStatusRunning, c.status())
	w.updateDeployment(c.stored())
	c.failsAfter(healthy)
}

// The same with another group that found no room yet: it gets its deadline with its first
// allocation, so the end of the timer of web says nothing about it.
func TestDeploymentWatcher_Deadline_OtherGroupNotPlaced(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 2}, "other": {DesiredTotal: 1}})
	first := c.stopWatcher()
	allocs := []*structs.Allocation{c.place("web", false)}
	deadline := c.stored().TaskGroups["web"].RequireProgressBy
	w := c.watcher(first)
	w.queryLimiter = seesOnlyTheFirst()
	go w.watch()

	time.Sleep(time.Until(deadline.Add(-200 * time.Millisecond)))
	healthy := time.Now()
	c.healthy(allocs...)
	time.Sleep(time.Until(deadline.Add(200 * time.Millisecond)))
	must.Eq(t, structs.DeploymentStatusRunning, c.status())
	w.updateDeployment(c.stored())
	c.failsAfter(healthy)
}

// The deadline is over when the group has enough healthy allocations, and the watcher has
// not heard of the last one. When it is lost, the clock of the server was set back, so the
// deadline is the same one again: the deployment fails all the same.
func TestDeploymentWatcher_Deadline_SameAgain(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 1}})
	first := c.stopWatcher()
	a := c.place("web", false)
	placed := time.Unix(0, a.ModifyTime)
	deadline := c.stored().TaskGroups["web"].RequireProgressBy
	w := c.watcher(first)
	w.queryLimiter = seesOnlyTheFirst()
	go w.watch()
	time.Sleep(300 * time.Millisecond) // the timer is set

	store := func(up *structs.Allocation) {
		t.Helper()
		up.ModifyTime = placed.UnixNano()
		must.NoError(t, c.m.state.UpsertAllocs(structs.MsgTypeTestSetup, c.m.nextIndex(), []*structs.Allocation{up}))
		must.Eq(t, deadline, c.stored().TaskGroups["web"].RequireProgressBy)
	}
	up := a.Copy()
	up.DeploymentStatus.Healthy, up.DeploymentStatus.Timestamp = pointer.Of(true), placed
	store(up)
	time.Sleep(time.Until(deadline.Add(200 * time.Millisecond)))
	must.Eq(t, structs.DeploymentStatusRunning, c.status())

	up = up.Copy()
	up.ClientStatus, up.DesiredStatus = structs.AllocClientStatusLost, structs.AllocDesiredStatusStop
	store(up)
	w.updateDeployment(c.stored())
	c.failsAfter(placed)
}

// The timer of the deadline runs with another clock than the deadline, so it may end
// before the time has come: a moment before, or longer when the clock was set back. The
// deployment fails at its deadline all the same.
func TestDeploymentWatcher_Deadline_TimerIsEarly(t *testing.T) {
	ci.Parallel(t)
	c := newDeadlineCase(t, map[string]*structs.DeploymentState{"web": {DesiredTotal: 1}})
	a := c.place("web", false)
	allocs := []*structs.Allocation{a}
	c.healthy(allocs...)

	first := c.stopWatcher()
	gone := time.Now()
	c.change(allocs[0], structs.AllocClientStatusLost, structs.AllocDesiredStatusStop)
	var back atomic.Int64
	w := c.watcher(first)
	w.now = func() time.Time { return time.Now().Add(-time.Duration(back.Load())) }
	go w.watch()
	time.Sleep(500 * time.Millisecond) // the timer is set
	back.Store(int64(300 * time.Millisecond))
	c.failsAfter(gone.Add(300 * time.Millisecond))
}
