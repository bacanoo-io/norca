// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	mocker "github.com/stretchr/testify/mock"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// failingRaft refuses the next writes, as many as fail says, or panics with panics. A write
// waits for hold when that is set.
type failingRaft struct {
	*mockBackend
	panics bool
	fail   atomic.Int32
	tried  atomic.Int32

	hold    chan struct{}
	running atomic.Int32
}

func (r *failingRaft) refuse() error {
	r.tried.Add(1)
	r.running.Add(1)
	defer r.running.Add(-1)
	if r.hold != nil {
		<-r.hold
	}
	if r.fail.Add(-1) >= 0 {
		if r.panics {
			panic("broken")
		}
		return errors.New("timed out enqueuing operation")
	}
	return nil
}

func (r *failingRaft) UpdateDeploymentStatus(u *structs.DeploymentStatusUpdateRequest) (uint64, error) {
	if err := r.refuse(); err != nil {
		return 0, err
	}
	return r.mockBackend.UpdateDeploymentStatus(u)
}

func (r *failingRaft) UpdateDeploymentPromotion(req *structs.ApplyDeploymentPromoteRequest) (uint64, error) {
	if err := r.refuse(); err != nil {
		return 0, err
	}
	return r.mockBackend.UpdateDeploymentPromotion(req)
}

func (r *failingRaft) UpdateAllocDesiredTransition(u *structs.AllocUpdateDesiredTransitionRequest) (uint64, error) {
	if err := r.refuse(); err != nil {
		return 0, err
	}
	return r.mockBackend.UpdateAllocDesiredTransition(u)
}

func (c *versionCase) failingRaft(fail int32) *failingRaft {
	c.m.On("UpdateDeploymentPromotion", mocker.Anything).Return(nil).Maybe()
	r := &failingRaft{mockBackend: c.m}
	r.fail.Store(fail)
	c.w.raft = r
	return r
}

// upsertDeployment stores the deployment after a change of the state of its group.
func (c *versionCase) upsertDeployment(change func(*structs.DeploymentState)) {
	c.t.Helper()
	c.d = c.d.Copy()
	change(c.d.TaskGroups["web"])
	must.NoError(c.t, c.m.state.UpsertDeployment(c.m.nextIndex(), c.d))
}

// ends waits until nothing of the term runs any more.
func (c *versionCase) ends() {
	c.t.Helper()
	done := make(chan struct{})
	go func() { c.w.work.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		c.t.Fatal("something of the term still runs")
	}
}

// A write that does not get through is made again: nothing else changes that would wake
// the watcher.
func TestWatcher_FailedWriteIsTriedAgain(t *testing.T) {
	ci.Parallel(t)
	t.Run("error", func(t *testing.T) { ci.Parallel(t); testFailedWrite(t, false) })
	t.Run("panic", func(t *testing.T) { ci.Parallel(t); testFailedWrite(t, true) })
}

func testFailedWrite(t *testing.T, isPanic bool) {
	t.Run("the deadline is over", func(t *testing.T) {
		ci.Parallel(t)
		c := newVersionCase(t, 100*time.Millisecond, nil)
		r := c.failingRaft(2)
		r.panics = isPanic
		c.w.SetEnabled(true, c.m.state)
		c.waitFor("the deployment fails", func() bool { return c.status() == structs.DeploymentStatusFailed })
		must.Eq(t, 3, r.tried.Load())
		d, err := c.m.state.DeploymentByID(nil, c.d.ID)
		must.NoError(t, err)
		must.Eq(t, structs.DeploymentStatusDescriptionProgressDeadline, d.StatusDescription)
	})

	t.Run("an allocation is unhealthy", func(t *testing.T) {
		ci.Parallel(t)
		c := newVersionCase(t, 0, nil)
		c.failingRaft(1).panics = isPanic
		c.upsert(pointer.Of(false))
		c.w.SetEnabled(true, c.m.state)
		c.waitFor("the deployment fails", func() bool { return c.status() == structs.DeploymentStatusFailed })
	})

	t.Run("an allocation may be replaced", func(t *testing.T) {
		ci.Parallel(t)
		c := newVersionCase(t, time.Hour, nil)
		c.failingRaft(2).panics = isPanic
		c.upsert(pointer.Of(false))
		c.w.SetEnabled(true, c.m.state)
		c.waitFor("the allocation may be replaced", c.mayBeReplaced)
	})

	t.Run("the canary is promoted", func(t *testing.T) {
		ci.Parallel(t)
		c := newVersionCase(t, time.Hour, nil)
		c.failingRaft(1).panics = isPanic
		c.upsertDeployment(func(s *structs.DeploymentState) {
			s.AutoPromote, s.DesiredCanaries, s.PlacedCanaries = true, 1, []string{c.a.ID}
		})
		c.upsert(pointer.Of(true))
		c.w.SetEnabled(true, c.m.state)
		c.waitFor("the canary is promoted", func() bool {
			d, err := c.m.state.DeploymentByID(nil, c.d.ID)
			must.NoError(t, err)
			return d.TaskGroups["web"].Promoted
		})
	})
}

// A new batch is asked for while the one before fails: both are written, and once.
func TestWatcher_FailedBatchJoinsTheNext(t *testing.T) {
	ci.Parallel(t)
	c := newVersionCase(t, time.Hour, nil)
	r := c.failingRaft(1)
	other := c.a.Copy()
	other.ID = uuid.Generate()
	must.NoError(t, c.m.state.UpsertAllocs(structs.MsgTypeTestSetup, c.m.nextIndex(), []*structs.Allocation{other}))
	r.hold = make(chan struct{})
	c.upsert(pointer.Of(false))
	c.w.SetEnabled(true, c.m.state)
	c.waitFor("the first batch is written", func() bool { return r.running.Load() == 1 })

	first := c.a
	c.a = other
	c.upsert(pointer.Of(false))
	time.Sleep(100 * time.Millisecond)
	close(r.hold)
	for _, a := range []*structs.Allocation{first, other} {
		c.a = a
		c.waitFor("the allocation may be replaced", c.mayBeReplaced)
	}
}

// The leadership is lost while updates wait for their batch, which would be written much
// later. Nothing stays.
func TestWatcher_TermEnds(t *testing.T) {
	ci.Parallel(t)
	c := newVersionCase(t, time.Hour, nil)
	c.w.updateBatchDuration = time.Hour
	c.upsert(pointer.Of(false))
	c.w.SetEnabled(true, c.m.state)

	var updates sync.WaitGroup
	errs := make(chan error, 20)
	for range cap(errs) {
		updates.Go(func() {
			_, err := c.w.createUpdate(nil, &structs.Evaluation{ID: uuid.Generate(), DeploymentID: c.d.ID})
			errs <- err
		})
	}
	time.Sleep(1500 * time.Millisecond) // the batch of the deployment has begun too
	c.w.SetEnabled(false, nil)
	c.ends()
	updates.Wait()
	for range cap(errs) {
		must.Error(t, <-errs)
	}
	must.False(t, c.mayBeReplaced())
	_, err := c.w.createUpdate(nil, &structs.Evaluation{})
	must.ErrorIs(t, err, notEnabled)
}

// The next term begins when the last write of the one before has ended.
func TestWatcher_NextTermWaits(t *testing.T) {
	ci.Parallel(t)
	c := newVersionCase(t, 100*time.Millisecond, nil)
	r := c.failingRaft(0)
	r.hold = make(chan struct{})
	c.w.SetEnabled(true, c.m.state)
	c.waitFor("the failure is written", func() bool { return r.running.Load() == 1 })

	c.w.SetEnabled(false, nil)
	started := make(chan struct{})
	go func() { c.w.SetEnabled(true, c.m.state); close(started) }()
	select {
	case <-started:
		t.Fatal("two terms run at once")
	case <-time.After(300 * time.Millisecond):
	}
	must.Eq(t, 1, r.tried.Load())
	close(r.hold)
	<-started
	c.waitFor("the deployment fails", func() bool { return c.status() == structs.DeploymentStatusFailed })
	must.Eq(t, 1, r.tried.Load())
}

// Enabled again without having been disabled, the watcher begins a term as well.
func TestWatcher_EnabledTwice(t *testing.T) {
	ci.Parallel(t)
	c := newVersionCase(t, 500*time.Millisecond, nil)
	c.w.SetEnabled(true, c.m.state)
	c.w.SetEnabled(true, c.m.state)
	c.waitFor("the deployment fails", func() bool { return c.status() == structs.DeploymentStatusFailed })
}

// A query of the deployments that fails is made again after a wait, from the index of
// the last one that worked.
func TestWatcher_FailedQueryWaits(t *testing.T) {
	ci.Parallel(t)
	c := newVersionCase(t, time.Hour, nil)
	c.w.retryInterval = 50 * time.Millisecond
	query := c.w.queryDeploys
	var queries atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	indexes := make(chan uint64, 1000)
	c.w.queryDeploys = func(ctx context.Context, minIndex uint64) ([]*structs.Deployment, uint64, error) {
		if queries.Add(1) > 1 {
			indexes <- minIndex
			if fail.Load() {
				return nil, 0, errors.New("the query failed")
			}
		}
		return query(ctx, minIndex)
	}
	c.w.SetEnabled(true, c.m.state)
	c.waitFor("a query failed", func() bool { return queries.Load() > 1 })
	time.Sleep(500 * time.Millisecond)
	must.Between(t, 3, queries.Load(), 15)
	fail.Store(false)
	want, err := c.m.state.Index("deployment")
	must.NoError(t, err)
	must.Eq(t, want, <-indexes)
}

// What cannot be read is looked at again, and does not end the server.
func TestWatcher_PanicOfAQuery(t *testing.T) {
	ci.Parallel(t)

	t.Run("deployments", func(t *testing.T) {
		ci.Parallel(t)
		c := newVersionCase(t, 0, nil)
		c.upsert(pointer.Of(false))
		query, isBroken := c.w.queryDeploys, true
		c.w.retryInterval = time.Millisecond
		c.w.queryDeploys = func(ctx context.Context, minIndex uint64) ([]*structs.Deployment, uint64, error) {
			if isBroken {
				isBroken = false
				panic("broken")
			}
			return query(ctx, minIndex)
		}
		c.w.SetEnabled(true, c.m.state)
		c.waitFor("the deployment fails", func() bool { return c.status() == structs.DeploymentStatusFailed })
	})

	t.Run("allocations", func(t *testing.T) {
		ci.Parallel(t)
		var work sync.WaitGroup
		w := &deploymentWatcher{logger: testlog.HCLogger(t), work: &work} // it has no state
		updates := <-w.getAllocsCh(t.Context(), 1)
		must.ErrorIs(t, updates.err, panics.ErrPass)
	})
}
