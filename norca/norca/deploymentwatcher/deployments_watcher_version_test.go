// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	mocker "github.com/stretchr/testify/mock"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// versionCase is a deployment of the first version of a job, whose allocation has not
// reported yet. No watcher runs, as before a server becomes the leader.
type versionCase struct {
	t *testing.T
	w *Watcher
	m *mockBackend
	j *structs.Job
	d *structs.Deployment
	a *structs.Allocation
}

func newVersionCase(t *testing.T, deadline time.Duration, change func(*structs.TaskGroup)) *versionCase {
	w, m := testDeploymentWatcher(t, 1000.0, time.Millisecond)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil).Maybe()
	m.On("UpdateAllocDesiredTransition", mocker.Anything).Return(nil).Maybe()

	c := &versionCase{t: t, w: w, m: m, j: mock.Job(), d: mock.Deployment(), a: mock.Alloc()}
	web := c.j.TaskGroups[0]
	web.Update = structs.DefaultUpdateStrategy.Copy()
	web.Update.ProgressDeadline = deadline
	if change != nil {
		change(web)
	}
	must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, c.j))

	c.d.JobID, c.d.JobVersion, c.d.JobCreateIndex = c.j.ID, c.j.Version, c.j.CreateIndex
	c.d.TaskGroups["web"].ProgressDeadline = deadline
	if deadline > 0 {
		c.d.TaskGroups["web"].RequireProgressBy = time.Now().Add(deadline)
	}
	must.NoError(t, m.state.UpsertDeployment(m.nextIndex(), c.d))

	c.a.Job, c.a.JobID, c.a.DeploymentID = c.j, c.j.ID, c.d.ID
	c.a.CreateTime = time.Now().UnixNano()
	c.upsert(nil)
	t.Cleanup(func() { w.SetEnabled(false, nil) })
	return c
}

// upsert stores the allocation with the health.
func (c *versionCase) upsert(healthy *bool) {
	c.t.Helper()
	c.a = c.a.Copy()
	c.a.ModifyTime = time.Now().UnixNano()
	if healthy != nil {
		c.a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: healthy, Timestamp: time.Now()}
	}
	must.NoError(c.t, c.m.state.UpsertAllocs(structs.MsgTypeTestSetup, c.m.nextIndex(), []*structs.Allocation{c.a}))
}

// register registers the next version of the job.
func (c *versionCase) register(change func(*structs.Job)) {
	c.t.Helper()
	next := c.j.Copy()
	change(next)
	must.NoError(c.t, c.m.state.UpsertJob(structs.MsgTypeTestSetup, c.m.nextIndex(), nil, next))
	c.j = next
}

func (c *versionCase) status() string {
	c.t.Helper()
	d, err := c.m.state.DeploymentByID(nil, c.d.ID)
	must.NoError(c.t, err)
	return d.Status
}

func (c *versionCase) waitFor(what string, ok func() bool) {
	c.t.Helper()
	must.Wait(c.t, wait.InitialSuccess(wait.BoolFunc(ok), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)), must.Sprint(what))
}

func (c *versionCase) mayBeReplaced() bool {
	c.t.Helper()
	a, err := c.m.state.AllocByID(nil, c.a.ID)
	must.NoError(c.t, err)
	return a.DesiredTransition.ShouldReschedule()
}

func rename(name string) func(*structs.Job) {
	return func(j *structs.Job) { j.TaskGroups[0].Name = name }
}

// The next version of the job has no group "web", and a server becomes the leader before
// the evaluation of that version ends the deployment of the one before.
func TestWatcher_GroupIsGoneInTheNextVersion(t *testing.T) {
	ci.Parallel(t)

	t.Run("unhealthy allocation", func(t *testing.T) {
		ci.Parallel(t)
		c := newVersionCase(t, time.Hour, nil)
		c.upsert(pointer.Of(false))
		c.register(rename("frontend"))
		c.w.SetEnabled(true, c.m.state)
		c.waitFor("the allocation may be replaced", c.mayBeReplaced)
		must.Eq(t, structs.DeploymentStatusRunning, c.status())
	})

	t.Run("deadline", func(t *testing.T) {
		ci.Parallel(t)
		c := newVersionCase(t, 100*time.Millisecond, nil)
		c.register(rename("frontend"))
		c.w.SetEnabled(true, c.m.state)
		c.waitFor("the deployment fails", func() bool { return c.status() == structs.DeploymentStatusFailed })
	})
}

// So many versions came after it that the one of the deployment is gone.
func TestWatcher_VersionIsGone(t *testing.T) {
	ci.Parallel(t)
	c := newVersionCase(t, 2*time.Second, nil)
	// The state keeps the version of a deployment or an allocation that it knows.
	c.a.DesiredStatus = structs.AllocDesiredStatusStop
	c.upsert(nil)
	must.NoError(t, c.m.state.DeleteDeployment(c.m.nextIndex(), []string{c.d.ID}))
	for i := range structs.JobDefaultTrackedVersions + 1 {
		c.register(func(j *structs.Job) {
			rename("frontend")(j)
			j.Priority = 60 + i
		})
	}
	version, err := c.m.state.JobByIDAndVersion(nil, c.d.Namespace, c.d.JobID, c.d.JobVersion)
	must.NoError(t, err)
	must.Nil(t, version)

	must.NoError(t, c.m.state.UpsertDeployment(c.m.nextIndex(), c.d))
	c.a.DesiredStatus = structs.AllocDesiredStatusRun
	c.upsert(pointer.Of(false))
	c.w.SetEnabled(true, c.m.state)
	c.waitFor("the allocation may be replaced", c.mayBeReplaced)
	c.waitFor("the deployment fails", func() bool { return c.status() == structs.DeploymentStatusFailed })
}

// The next version may reschedule for ever, that of the deployment not at all: its
// deployment fails with the first unhealthy allocation.
func TestWatcher_ReschedulePolicyOfTheVersion(t *testing.T) {
	ci.Parallel(t)
	c := newVersionCase(t, time.Hour, func(tg *structs.TaskGroup) {
		tg.ReschedulePolicy = &structs.ReschedulePolicy{}
	})
	c.upsert(pointer.Of(false))
	c.register(func(j *structs.Job) {
		j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: 5 * time.Second, DelayFunction: "constant"}
	})
	c.w.SetEnabled(true, c.m.state)
	c.waitFor("the deployment fails", func() bool { return c.status() == structs.DeploymentStatusFailed })
	must.False(t, c.mayBeReplaced())
}
