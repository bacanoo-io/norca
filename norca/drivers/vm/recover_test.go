// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

func TestRecover(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		first.stop()
		must.True(t, h.Alive(vmOf(cfg)))
		must.True(t, h.disks.closed)

		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		must.NoError(t, a.RecoverTask(handle)) // again
		result := a.wait(cfg.ID)
		mustRun(t, result)
		must.Eq(t, drivers.TaskStateRunning, a.state(cfg.ID))
		must.Eq(t, 1, h.net.Calls("Resume"))
		h.End(vmOf(cfg), virt.ReasonShutdown)
		must.True(t, mustEnd(t, result).Successful())
		must.NoError(t, a.DestroyTask(cfg.ID, true))
		h.mustBeClean(t)
	})
}

func TestRecover_NoAnswerIsUnknown(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		first.stop()

		var releases []func()
		for _, call := range []string{"State", "List", "Events", "Capabilities"} {
			releases = append(releases, h.Hang(call))
		}
		a := newAgent(t, h)
		begin := time.Now()
		must.NoError(t, a.RecoverTask(handle))
		must.Zero(t, time.Since(begin))
		must.Eq(t, drivers.TaskStateUnknown, a.state(cfg.ID))
		result := a.wait(cfg.ID)
		mustRun(t, result)
		must.Eq(t, drivers.TaskStateUnknown, a.state(cfg.ID))
		for _, release := range releases {
			release()
		}
		mustRun(t, result)
		must.Eq(t, drivers.TaskStateRunning, a.state(cfg.ID))
	})
}

// While no agent was there, the VM ended.
func TestRecover_Ended(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		first.stop()
		h.End(vmOf(cfg), virt.ReasonShutdown)
		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		must.True(t, mustEnd(t, a.wait(cfg.ID)).Successful())
	})
}

// The agent ended after a second start and before it stored its handle. The VM is not that
// of the old handle.
func TestRecover_OfAnEarlierStart(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		again := cfg.Copy()
		again.ID += "2"
		first.start(again)
		first.stop()

		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		must.Eq(t, 1, mustEnd(t, a.wait(cfg.ID)).ExitCode)
		must.NoError(t, a.DestroyTask(cfg.ID, true))
		h.mustBeClean(t)
	})
}

func TestRecover_WrongHandle(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		must.Error(t, a.RecoverTask(nil))
		handle := a.start(newConfig(t, h))
		must.NoError(t, a.RecoverTask(handle))
		handle.Version, handle.Config.ID = 2, "other"
		must.ErrorContains(t, a.RecoverTask(handle), "version")
		must.Error(t, a.RecoverTask(&drivers.TaskHandle{Version: 1, Config: newConfig(t, h), DriverState: []byte("x")}))
	})
}

// The network of the allocation is a new one. The guest has none any more, so the task fails
// and begins again.
func TestRecover_CardGone(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		first.stop()

		// Any other error is no reason: the driver tries again.
		h.net.Fail("Resume", errTest)
		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		result := a.wait(cfg.ID)
		mustRun(t, result)
		must.Between(t, 10, h.net.Calls("Resume"), 13)
		h.net.Fail("Resume", nil)
		mustRun(t, result)
		a.stop()

		h.net.EndNetwork(cfg.NetworkIsolation.Path)
		a = newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		exit := mustEnd(t, a.wait(cfg.ID))
		must.Eq(t, 1, exit.ExitCode)
		must.ErrorContains(t, exit.Err, "network")
		must.SliceLen(t, 1, a.told())
	})
}

func TestStopLeftover_ByAllocationAndTask(t *testing.T) {
	ci.Parallel(t)
	for name, isLost := range map[string]bool{"with the ID": false, "state lost": true} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				first := newAgent(t, h)
				cfg, other := newConfig(t, h), newConfig(t, h)
				first.start(cfg)
				first.start(other)
				first.stop()

				a := newAgent(t, h)
				start := drivers.NewTaskStart(cfg)
				if isLost {
					start.ID, start.StateLost = "", true
				}
				// Without an answer nobody knows it.
				h.Lose()
				_, err := a.StopLeftover(t.Context(), start, time.Minute, "")
				must.Error(t, err)
				h.Return()
				h.Fail("State", errTest)
				_, err = a.StopLeftover(t.Context(), start, time.Minute, "")
				must.ErrorIs(t, err, errTest)
				must.True(t, h.Alive(vmOf(cfg)))
				h.Fail("State", nil)

				found, err := a.StopLeftover(t.Context(), start, time.Minute, "")
				must.NoError(t, err)
				must.True(t, found)
				must.True(t, h.Alive(vmOf(other)))
				must.Nil(t, h.Spec(vmOf(cfg)))
				must.Eq(t, []string{string(vmOf(other))}, h.disks.owners())
				must.SliceLen(t, 1, h.net.Connections())

				found, err = a.StopLeftover(t.Context(), start, time.Minute, "")
				must.NoError(t, err)
				must.False(t, found)
			})
		})
	}
}

// The agent ended at each step of a start. What it made is taken away.
func TestStopLeftover_AtEachStep(t *testing.T) {
	ci.Parallel(t)
	for _, name := range steps {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				never := make(chan struct{})
				first := newAgent(t, h)
				first.step = func(step string) error {
					if step == name {
						<-never // the process has ended here
						return errTest
					}
					return nil
				}
				cfg := newConfig(t, h)
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					_, _, _ = first.StartTask(cfg)
				}()
				synctest.Wait()
				first.stop()

				a := newAgent(t, h)
				found, err := a.StopLeftover(t.Context(), drivers.NewTaskStart(cfg), time.Minute, "")
				must.NoError(t, err)
				must.Eq(t, name == "return", found)
				h.mustBeClean(t)
				close(never)
				<-ended
			})
		})
	}
}

func TestStopLeftover_ContextEnds(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		first.start(cfg)
		first.stop()
		a := newAgent(t, h)
		h.IgnoreShutdown()
		ctx, cancel := contextWithin(t, 5*time.Second)
		defer cancel()
		_, err := a.StopLeftover(ctx, drivers.NewTaskStart(cfg), time.Hour, "")
		must.ErrorIs(t, err, ctx.Err())
		must.True(t, h.Alive(vmOf(cfg)))
	})
}

func TestStrays(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg, known := newConfig(t, h), newConfig(t, h)
		first.start(cfg)
		handle := first.start(known)
		first.stop()

		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		h.Lose()
		_, err := a.NodeVMs(t.Context())
		must.Error(t, err)
		time.Sleep(3 * time.Minute)
		h.Return()
		vms, err := a.NodeVMs(t.Context())
		must.NoError(t, err)
		stray := drivers.NodeVM{AllocID: cfg.AllocID, Task: "vm", StartID: cfg.ID, Cluster: "cluster"}
		must.SliceContainsAll(t, vms, []drivers.NodeVM{stray,
			{AllocID: known.AllocID, Task: "vm", StartID: known.ID, Cluster: "cluster"}})

		// Another start is another VM.
		other := stray
		other.StartID = "other"
		must.NoError(t, a.StopStray(t.Context(), other, "a test"))
		must.True(t, h.Alive(vmOf(cfg)))
		must.NoError(t, a.StopStray(t.Context(), stray, "a test"))
		must.Nil(t, h.Spec(vmOf(cfg)))
		must.NoError(t, a.StopStray(t.Context(), stray, "a test"))
		must.SliceLen(t, 2, h.disks.owners(), must.Sprint("the disk of a stray stays"))
		must.SliceLen(t, 1, h.net.Connections())
		must.DirNotExists(t, allocDir(a.opened(), cfg.AllocID))

		// The node names the disk.
		time.Sleep(2 * a.times.list)
		fp := a.fingerprint(t.Context(), map[string]string{})
		must.StrContains(t, fp.HealthDescription, string(vmOf(cfg)))
		must.StrNotContains(t, fp.HealthDescription, string(vmOf(known)))
		must.True(t, h.Alive(vmOf(known)))
	})
}

// Cards and seeds without a VM go, but only after the client has given back all tasks.
func TestStrays_CardAndSeed(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg, known := newConfig(t, h), newConfig(t, h)
		first.start(cfg)
		handle := first.start(known)
		first.stop()
		must.NoError(t, h.PowerOff(t.Context(), vmOf(cfg)))
		must.NoError(t, h.Remove(t.Context(), vmOf(cfg)))

		a := newAgent(t, h)
		time.Sleep(5 * time.Minute)
		must.SliceLen(t, 2, h.net.Connections())
		must.NoError(t, a.RecoverTask(handle))
		_, err := a.NodeVMs(t.Context())
		must.NoError(t, err)
		time.Sleep(2 * a.times.list)
		synctest.Wait()
		must.SliceLen(t, 1, h.net.Connections())
		must.Eq(t, vmOf(known), h.net.Connections()[0].Config.ID)
		must.DirNotExists(t, allocDir(a.opened(), cfg.AllocID))
		must.DirExists(t, allocDir(a.opened(), known.AllocID))

		// A VM that somebody removed still has its task, and DestroyTask cleans up.
		must.NoError(t, h.PowerOff(t.Context(), vmOf(known)))
		must.NoError(t, h.Remove(t.Context(), vmOf(known)))
		time.Sleep(2 * a.times.list)
		must.SliceLen(t, 1, h.net.Connections())
		must.DirExists(t, allocDir(a.opened(), known.AllocID))
		must.NoError(t, a.DestroyTask(known.ID, true))
		must.SliceEmpty(t, h.net.Connections())
	})
}

func TestIsOurs(t *testing.T) {
	ci.Parallel(t)
	d := New(t.Context(), hclog.NewNullLogger(), nil)
	const alloc = "7b02992f-161f-3956-1b7b-f4ac336bac83"
	id := virt.NewVMID(alloc, "db")
	must.False(t, d.isOurs(ofAlloc(alloc)))
	d.remains[id] = &remain{}
	must.True(t, d.isOurs(ofAlloc(alloc)))
	must.False(t, d.isOurs(ofAlloc("other")))
	delete(d.remains, id)
	unlock, err := d.lock(t.Context(), id)
	must.NoError(t, err)
	must.True(t, d.isOurs(ofAlloc(alloc)))

	// Another one waits for it, and only as long as it wants.
	ctx, cancel := contextWithin(t, time.Millisecond)
	defer cancel()
	_, err = d.lock(ctx, id)
	must.ErrorIs(t, err, context.DeadlineExceeded)
	unlock()
	must.False(t, d.isOurs(ofAlloc(alloc)))
}
