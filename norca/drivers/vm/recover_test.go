// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"os"
	"sync/atomic"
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

// The mount of a pool can come long after the agent. A disk alone is no process.
func TestStopLeftover_DiskStays(t *testing.T) {
	ci.Parallel(t)
	leave := func(t *testing.T, h *host) *drivers.TaskConfig {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		first.start(cfg)
		first.stop()
		return cfg
	}
	stop := func(t *testing.T, a *agent, cfg *drivers.TaskConfig) time.Duration {
		t.Helper()
		begin := time.Now()
		found, err := a.StopLeftover(t.Context(), drivers.NewTaskStart(cfg), time.Minute, "")
		must.NoError(t, err)
		must.True(t, found)
		must.Nil(t, a.host.Spec(vmOf(cfg)))
		must.SliceEmpty(t, a.host.net.Connections())
		return time.Since(begin)
	}

	t.Run("the pools open soon", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *host) {
			cfg := leave(t, h)
			var works atomic.Bool
			h.group = groupWhen(&works)
			a := newAgent(t, h)
			time.AfterFunc(20*time.Second, func() { works.Store(true) })
			took := stop(t, a, cfg)
			must.Between(t, 20*time.Second, took, 30*time.Second)
			h.mustBeClean(t)
		})
	})
	t.Run("the pools open late", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *host) {
			cfg := leave(t, h)
			var works atomic.Bool
			h.group = groupWhen(&works)
			a := newAgent(t, h)
			must.LessEq(t, a.times.image+5*time.Second, stop(t, a, cfg))
			must.StrContains(t, h.log.String(), "the pools are not open")
			must.SliceLen(t, 1, h.disks.owners())
			works.Store(true)
			pass(2 * a.times.list)
			h.mustBeClean(t)
		})
	})
	t.Run("the pool is away", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *host) {
			cfg := leave(t, h)
			h.disks.fail = func(call string) error {
				if call == "RemoveRootDisk" {
					return errTest
				}
				return nil
			}
			a := newAgent(t, h)
			must.Less(t, 5*time.Second, stop(t, a, cfg))
			must.StrContains(t, h.log.String(), errTest.Error())
		})
	})
	t.Run("the card stays", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *host) {
			cfg := leave(t, h)
			h.net.Fail("Disconnect", errTest)
			a := newAgent(t, h)
			_, err := a.StopLeftover(t.Context(), drivers.NewTaskStart(cfg), time.Minute, "")
			must.ErrorIs(t, err, errTest)
		})
	})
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
		pass(3 * time.Minute)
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
		pass(2 * a.times.list)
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
		pass(5 * time.Minute)
		must.SliceLen(t, 2, h.net.Connections())
		must.NoError(t, a.RecoverTask(handle))
		_, err := a.NodeVMs(t.Context())
		must.NoError(t, err)
		pass(2 * a.times.list)
		must.SliceLen(t, 1, h.net.Connections())
		must.Eq(t, vmOf(known), h.net.Connections()[0].Config.ID)
		must.DirNotExists(t, allocDir(a.opened(), cfg.AllocID))
		must.DirExists(t, allocDir(a.opened(), known.AllocID))

		// A VM that somebody removed still has its task, and DestroyTask cleans up.
		must.NoError(t, h.PowerOff(t.Context(), vmOf(known)))
		must.NoError(t, h.Remove(t.Context(), vmOf(known)))
		pass(2 * a.times.list)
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

// The host was started again. Its network is gone too, and that is not why the VM ended.
func TestRecover_HostRestart(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		first.stop()
		h.Reboot()
		h.net.EndNetwork(cfg.NetworkIsolation.Path)
		h.Fail("State", errTest)
		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		result := a.wait(cfg.ID)
		pass(10 * time.Second)
		h.Fail("State", nil)
		must.ErrorContains(t, mustEnd(t, result).Err, "host was started again")
		must.SliceEmpty(t, a.told())
	})
}

// The agent starts while the daemon is away. The cards are served and the guest stays ready.
func TestRecover_WithoutTheDaemon(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		pass(5 * time.Second)
		ready, err := first.TaskReady(cfg.ID)
		must.NoError(t, err)
		must.True(t, ready)
		first.stop()

		h.Lose()
		var works atomic.Bool
		h.group = groupWhen(&works)
		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		synctest.Wait()
		ready, err = a.TaskReady(cfg.ID)
		must.NoError(t, err)
		must.True(t, ready)
		pass(2 * time.Second)
		must.Eq(t, 1, h.net.Calls("Resume"))
		must.Eq(t, drivers.TaskStateUnknown, a.state(cfg.ID))
		must.Eq(t, drivers.HealthStateUnhealthy, a.fingerprint(t.Context(), map[string]string{}).Health)

		h.Return()
		works.Store(true)
		mustRun(t, a.wait(cfg.ID))
		must.Eq(t, drivers.TaskStateRunning, a.state(cfg.ID))
		must.Eq(t, drivers.HealthStateHealthy, a.fingerprint(t.Context(), map[string]string{}).Health)
	})
}

// A VM of an old node ID runs. Its card and its seed belong to it.
func TestStrays_OtherNode(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		old, gone := newConfig(t, h), newConfig(t, h)
		a := newAgent(t, h)
		for _, cfg := range []*drivers.TaskConfig{old, gone} {
			_, err := h.net.Connect(t.Context(), &virt.CardConfig{ID: vmOf(cfg), Name: cardName, Network: cfg.AllocID})
			must.NoError(t, err)
			must.NoError(t, os.MkdirAll(allocDir(a.opened(), cfg.AllocID), 0o711))
			must.NoError(t, os.WriteFile(seedPath(a.opened(), cfg.AllocID, vmOf(cfg)), nil, 0o600))
		}
		h.SetOthers(virt.Info{ID: vmOf(old), Owner: virt.Owner{NodeID: "old", AllocID: old.AllocID, Task: "vm"}})
		h.Fail("ListOthers", errTest)
		_, err := a.NodeVMs(t.Context())
		must.NoError(t, err)
		pass(10 * time.Minute)
		must.SliceLen(t, 2, h.net.Connections(), must.Sprint("nobody knew whose they are"))
		must.DirExists(t, allocDir(a.opened(), gone.AllocID))

		h.Fail("ListOthers", nil)
		pass(10 * time.Minute)
		must.SliceLen(t, 1, h.net.Connections())
		must.Eq(t, vmOf(old), h.net.Connections()[0].Config.ID)
		must.FileExists(t, seedPath(a.opened(), old.AllocID, vmOf(old)))
		must.DirNotExists(t, allocDir(a.opened(), gone.AllocID))
	})
}

// onlyHypervisor cannot say if there are VMs of another node ID.
type onlyHypervisor struct{ virt.Hypervisor }

func TestStrays_NobodyKnowsOthers(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		h.hypervisor = onlyHypervisor{h.Fake}
		_, err := h.net.Connect(t.Context(), &virt.CardConfig{ID: "norca-old-vm", Name: cardName, Network: "old"})
		must.NoError(t, err)
		a := newAgent(t, h)
		_, err = a.NodeVMs(t.Context())
		must.NoError(t, err)
		pass(10 * time.Minute)
		must.SliceLen(t, 1, h.net.Connections())
	})
}

// slowNetwork holds the first Disconnect that has only the ID and the name of a card.
type slowNetwork struct {
	virt.HostNetwork
	began, goOn chan struct{}
	isLater     atomic.Bool
}

func (n *slowNetwork) Disconnect(ctx context.Context, c *virt.Connection) error {
	if !n.isLater.Swap(true) {
		close(n.began)
		<-n.goOn
	}
	return n.HostNetwork.Disconnect(ctx, c)
}

// A start begins while the card of an old VM with the same ID is taken away. The start waits.
func TestStrays_AndAStart(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		cfg := newConfig(t, h)
		_, err := h.net.Connect(t.Context(), &virt.CardConfig{ID: vmOf(cfg), Name: cardName, Network: "old"})
		must.NoError(t, err)
		slow := &slowNetwork{HostNetwork: h.net, began: make(chan struct{}), goOn: make(chan struct{})}
		h.network = slow
		a := newAgent(t, h)
		_, err = a.NodeVMs(t.Context())
		must.NoError(t, err)
		<-slow.began
		started := make(chan error, 1)
		go func() {
			_, _, err := a.StartTask(cfg)
			started <- err
		}()
		synctest.Wait()
		close(slow.goOn)
		must.NoError(t, <-started)
		synctest.Wait()
		must.True(t, h.Alive(vmOf(cfg)))
		must.SliceLen(t, 1, h.net.Connections())
		must.Eq(t, cfg.NetworkIsolation.Path, h.net.Connections()[0].Config.Network)
	})
}

// The client asks first, so this is only a second guard.
func TestStopStray_WithATask(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		vm := drivers.NodeVM{AllocID: cfg.AllocID, Task: cfg.Name, StartID: cfg.ID}
		must.ErrorContains(t, a.StopStray(t.Context(), vm, "a test"), "has a task")
		must.True(t, h.Alive(vmOf(cfg)))
	})
}

// A list that hangs does not hold up the starts.
func TestStopStray_ListHangs(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		h.Hang("List")
		begin := time.Now()
		_, err := a.NodeVMs(t.Context())
		must.ErrorIs(t, err, context.DeadlineExceeded)
		must.Error(t, a.StopStray(t.Context(), drivers.NodeVM{AllocID: cfg.AllocID, Task: cfg.Name, StartID: "old"}, "a test"))
		must.Eq(t, 2*a.times.call, time.Since(begin))
		a.start(cfg)
	})
}

func TestIfUnused(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		called := func(id virt.VMID) (is bool) {
			ctx, cancel := contextWithin(t, time.Second)
			defer cancel()
			a.ifUnused(ctx, id, func() { is = true })
			return is
		}
		must.False(t, called(vmOf(cfg)))
		other := vmOf(newConfig(t, h))
		must.True(t, called(other))
		unlock, err := a.lock(t.Context(), other)
		must.NoError(t, err)
		must.False(t, called(other))
		unlock()
		must.True(t, called(other))
	})
}

// The files of a VM can go away between the look at the directories and the look into one,
// because its task ends at that moment. That is no fault to warn of.
func TestRemoveFiles_AreGone(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		a.removeFiles(t.Context(), allocDir(a.opened(), "3f1c7d50-7f2b-4a07-9f0e-9a2d0c3b1e55"))
		must.StrNotContains(t, h.log.String(), "[WARN]")
	})
}
