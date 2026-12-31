// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

func (a *agent) state(id string) drivers.TaskState {
	a.t.Helper()
	status, err := a.InspectTask(id)
	must.NoError(a.t, err)
	return status.State
}

func TestWait_Reasons(t *testing.T) {
	ci.Parallel(t)
	for reason, want := range map[virt.Reason]struct {
		code int
		oom  bool
		text string
	}{
		virt.ReasonShutdown:    {0, false, ""},
		virt.ReasonPowerOff:    {1, false, "turned off"},
		virt.ReasonCrashed:     {1, false, "crashed"},
		virt.ReasonOutOfMemory: {1, true, "memory"},
		virt.ReasonFailed:      {1, false, "could not go on"},
		virt.ReasonHostRestart: {1, false, "host was started again"},
		virt.ReasonUnknown:     {1, false, "nobody saw why"},
	} {
		t.Run(reason.String(), func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				a := newAgent(t, h)
				cfg := newConfig(t, h)
				a.start(cfg)
				first, second := a.wait(cfg.ID), a.wait(cfg.ID)
				h.End(vmOf(cfg), reason)
				begin := time.Now()
				exit := mustEnd(t, first)
				must.Less(t, time.Second, time.Since(begin), must.Sprint("the event was not used"))
				must.Eq(t, exit, mustEnd(t, second))
				must.Eq(t, want.code, exit.ExitCode)
				must.Eq(t, want.oom, exit.OOMKilled)
				must.Eq(t, want.code == 0, exit.Successful())
				if want.text != "" {
					must.ErrorContains(t, exit.Err, want.text)
				}
				must.Eq(t, drivers.TaskStateExited, a.state(cfg.ID))
			})
		})
	}
}

// A guest that stands still has not ended, and the user hears of it once.
func TestWait_NoSpaceIsNoEnd(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		result := a.wait(cfg.ID)
		for _, phase := range []virt.Phase{virt.PhaseNoSpace, virt.PhaseNoSpace, virt.PhaseRunning, virt.PhasePaused, virt.PhaseRunning} {
			h.SetState(vmOf(cfg), virt.State{Phase: phase})
			mustRun(t, result)
		}
		h.SetState(vmOf(cfg), virt.State{Phase: virt.PhaseNoSpace})
		mustRun(t, result)
		h.Lose()
		mustRun(t, result)
		h.Return()
		mustRun(t, result)
		told := a.told()
		must.SliceLen(t, 5, told)
		must.StrContains(t, told[0], "no space")
		must.StrContains(t, told[1], "goes on")
		must.StrContains(t, told[2], "paused")
		must.Eq(t, told[1], told[3])
		must.Eq(t, told[0], told[4])
	})
}

func TestWait_UnknownIsNoEnd(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		result := a.wait(cfg.ID)
		h.Lose()
		mustRun(t, result)
		must.Eq(t, drivers.TaskStateUnknown, a.state(cfg.ID))
		h.Return()
		mustRun(t, result)
		must.Eq(t, drivers.TaskStateRunning, a.state(cfg.ID))
		h.End(vmOf(cfg), virt.ReasonShutdown)
		must.True(t, mustEnd(t, result).Successful())
	})
}

func TestWait_HangIsNoEnd(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		result := a.wait(cfg.ID)
		release := h.Hang("State")
		releaseList := h.Hang("List")
		h.Lose()
		h.Return()
		mustRun(t, result)
		must.Eq(t, drivers.TaskStateUnknown, a.state(cfg.ID))
		release()
		releaseList()
		mustRun(t, result)
		must.Eq(t, drivers.TaskStateRunning, a.state(cfg.ID))
	})
}

func TestWait_EndWithUnknownReasonIsAFailure(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		result := a.wait(cfg.ID)
		h.Lose()
		h.End(vmOf(cfg), virt.ReasonShutdown) // nobody sees it
		mustRun(t, result)
		h.Return()
		begin := time.Now()
		exit := mustEnd(t, result)
		must.Less(t, 2*time.Second, time.Since(begin))
		must.Eq(t, 1, exit.ExitCode)
		must.ErrorContains(t, exit.Err, "nobody saw why")
	})
}

// A restart of the host, and somebody who removes or defines the VM again past the driver.
func TestWait_PastTheDriver(t *testing.T) {
	ci.Parallel(t)
	for name, do := range map[string]func(t *testing.T, h *host, id virt.VMID){
		"host restart": func(_ *testing.T, h *host, _ virt.VMID) { h.Reboot() },
		"removed": func(t *testing.T, h *host, id virt.VMID) {
			h.Lose() // the events of it are lost
			h.Return()
			must.NoError(t, h.PowerOff(t.Context(), id))
			must.NoError(t, h.Remove(t.Context(), id))
		},
		"defined": func(t *testing.T, h *host, id virt.VMID) {
			h.Lose()
			h.Return()
			spec := h.Spec(id)
			must.NoError(t, h.PowerOff(t.Context(), id))
			must.NoError(t, h.Define(t.Context(), spec))
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				a := newAgent(t, h)
				cfg := newConfig(t, h)
				a.start(cfg)
				result := a.wait(cfg.ID)
				do(t, h, vmOf(cfg))
				must.Eq(t, 1, mustEnd(t, result).ExitCode)
			})
		})
	}
}

// An event that is late, and a list from before a start, are about the VM before this one.
func TestWatch_OldNews(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		old := newConfig(t, h)
		a.start(old)
		h.Lose()
		h.Return()
		h.Late("List", 5*time.Second) // the list is made at once, and its answer is late
		pass(2 * time.Second)
		cfg := old.Copy()
		cfg.ID += "2"
		a.start(cfg)
		result := a.wait(cfg.ID)
		mustRun(t, result)
		a.happened(virt.Event{ID: vmOf(cfg), At: time.Now().Add(-time.Hour),
			State: virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown}})
		mustRun(t, result)

		// Nor is the old event the reason of this end.
		h.Lose()
		h.End(vmOf(cfg), virt.ReasonUnknown)
		h.Return()
		must.Eq(t, 1, mustEnd(t, result).ExitCode)
	})
}

// The event had the reason, and then nobody knows it any more.
func TestWatch_ReasonOfTheEvent(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		result := a.wait(cfg.ID)
		h.Fail("State", errTest)
		h.End(vmOf(cfg), virt.ReasonShutdown)
		mustRun(t, result)
		must.NoError(t, h.Remove(t.Context(), vmOf(cfg)))
		h.Fail("State", nil)
		must.True(t, mustEnd(t, result).Successful())
	})
}

// A VM can end before the driver has a task for it.
func TestWatch_EndsAtOnce(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		pass(10 * time.Second)
		cfg := newConfig(t, h)
		a.step = func(step string) error {
			if step == "return" {
				h.End(vmOf(cfg), virt.ReasonCrashed)
				synctest.Wait()
			}
			return nil
		}
		a.start(cfg)
		must.Eq(t, drivers.TaskStateExited, a.state(cfg.ID))
	})
}

func TestWatch_EventsHang(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		h.Hang("Events")
		newAgent(t, h)
		pass(time.Minute)
		must.Greater(t, 4, h.Calls("Events"))
	})
}

// The list finds an end whose event was lost, and a second one what a daemon left out that
// had just begun.
func TestWatch_LostEvent(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		task, err := a.taskOf(cfg.ID)
		must.NoError(t, err)
		calls := h.Calls("List")
		must.Eq(t, 1, calls)
		pass(a.times.listAgain)
		must.Greater(t, calls, h.Calls("List"))

		task.mu.Lock()
		task.state = virt.State{Phase: virt.PhasePaused} // as if an event was lost
		task.mu.Unlock()
		pass(a.times.list + time.Second)
		must.Eq(t, virt.PhaseRunning, task.lastState().Phase)
	})
}

func TestStop_AgentThenACPIThenOff(t *testing.T) {
	ci.Parallel(t)
	ends := func(h *host) (calls []string) {
		for _, call := range h.History() {
			if call == "ShutdownGuest" || call == "Shutdown" || call == "PowerOff" {
				calls = append(calls, call)
			}
		}
		return slices.Compact(calls)
	}
	for name, tc := range map[string]struct {
		fault   func(h *host)
		noAgent bool
		want    []string
		atMost  time.Duration
		atLeast time.Duration
	}{
		"guest":       {func(*host) {}, false, []string{"ShutdownGuest", "Shutdown"}, time.Second, 0},
		"no agent":    {func(*host) {}, true, []string{"Shutdown"}, time.Second, 0},
		"agent hangs": {func(h *host) { h.Hang("ShutdownGuest") }, false, []string{"ShutdownGuest", "Shutdown"}, 4 * time.Second, 3 * time.Second},
		"agent fails": {func(h *host) { h.Fail("ShutdownGuest", errTest) }, false, []string{"ShutdownGuest", "Shutdown"}, time.Second, 0},
		"guest is deaf": {func(h *host) { h.IgnoreShutdown() }, false, []string{"ShutdownGuest", "Shutdown", "PowerOff"},
			31 * time.Second, 30 * time.Second},
		"all hang": {func(h *host) { h.Hang("ShutdownGuest"); h.Hang("Shutdown") }, false,
			[]string{"ShutdownGuest", "Shutdown", "PowerOff"}, 31 * time.Second, 30 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				a := newAgent(t, h)
				cfg := newConfig(t, h, func(_ *drivers.TaskConfig, c *TaskConfig) { c.Agent = !tc.noAgent })
				a.start(cfg)
				before := len(ends(h))
				result := a.wait(cfg.ID)
				tc.fault(h)
				begin := time.Now()
				must.NoError(t, a.StopTask(cfg.ID, 30*time.Second, ""))
				took := time.Since(begin)
				must.LessEq(t, tc.atMost, took)
				must.GreaterEq(t, tc.atLeast, took)
				got := ends(h)[before:]
				if name == "guest" {
					must.Eq(t, "ShutdownGuest", got[0])
					must.SliceNotContains(t, got, "PowerOff")
				} else {
					must.Eq(t, tc.want, got)
				}
				must.False(t, h.Alive(vmOf(cfg)))
				must.Eq(t, !slices.Contains(tc.want, "PowerOff"), mustEnd(t, result).Successful())
				must.NoError(t, a.StopTask(cfg.ID, 0, "")) // again
			})
		})
	}
}

// The button is pressed again: a guest that boots does not see it.
func TestStop_PressesAgain(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		h.IgnoreShutdown()
		must.NoError(t, a.StopTask(cfg.ID, 28*time.Second, ""))
		must.Eq(t, 5, h.Calls("Shutdown")) // 5 s after the agent took it, and then each 5 s

		// A hypervisor that does not take the call is asked each second.
		cfg = newConfig(t, h)
		a.start(cfg)
		before := h.Calls("Shutdown")
		h.Fail("Shutdown", errTest)
		must.NoError(t, a.StopTask(cfg.ID, 30*time.Second, ""))
		must.Between(t, 20, h.Calls("Shutdown")-before, 31)
	})
}

// If nobody can say that the VM is off, the task has not ended, and the client asks again.
func TestStop_NoAnswer(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		result := a.wait(cfg.ID)
		h.Lose()
		must.Error(t, a.StopTask(cfg.ID, 10*time.Second, ""))
		mustRun(t, result)
		h.Return()
		must.NoError(t, a.StopTask(cfg.ID, 10*time.Second, ""))
		must.True(t, mustEnd(t, result).Successful())
	})
}

func TestDestroy_RemovesDiskAndSeed(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		must.NoError(t, a.PrepareImage(t.Context(), imageRequest(cfg)))
		a.start(cfg)
		result := a.wait(cfg.ID)
		must.Error(t, a.DestroyTask(cfg.ID, false))
		must.True(t, h.Alive(vmOf(cfg)))
		must.NoError(t, a.DestroyTask(cfg.ID, true))
		h.mustBeClean(t)
		mustEnd(t, result)
		must.ErrorIs(t, a.DestroyTask(cfg.ID, true), drivers.ErrTaskNotFound)
	})
}

// The client does not ask a second time. The card goes at once in any case, because the
// address of the allocation is given back then.
func TestDestroy_TriesAgain(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		h.Lose()
		must.Error(t, a.DestroyTask(cfg.ID, true))
		must.SliceEmpty(t, h.net.Connections())
		must.SliceLen(t, 1, h.disks.owners(), must.Sprint("the VM can still write to its disk"))
		pass(5 * time.Minute)
		must.True(t, h.Alive(vmOf(cfg)))
		h.Return()
		pass(2 * a.times.list)
		h.mustBeClean(t)
	})
}

// The connection knows how the network was before. The next agent has it from the handle.
func TestDisconnect_WithTheStoredConnection(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h, func(cfg *drivers.TaskConfig, _ *TaskConfig) { cfg.NetworkIsolation.NetworkStatus.Mode = "cni/lan" })
		handle := first.start(cfg)
		want := h.net.Connections()[0]
		first.stop()

		var got []*virt.Connection
		h.network = recorder{h.net, func(c *virt.Connection) { got = append(got, c) }}
		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(&drivers.TaskHandle{Version: handle.Version, DriverState: handle.DriverState, Config: cfg}))
		must.NoError(t, a.StopTask(cfg.ID, time.Minute, ""))
		must.SliceEmpty(t, got)
		// The client asks CNI to take the network away when DestroyTask has returned.
		must.NoError(t, a.DestroyTask(cfg.ID, true))
		must.SliceLen(t, 1, got)
		must.Eq(t, &want, got[0])
		h.mustBeClean(t)
	})
}

type recorder struct {
	virt.HostNetwork
	disconnected func(*virt.Connection)
}

func (r recorder) Disconnect(ctx context.Context, c *virt.Connection) error {
	r.disconnected(c)
	return r.HostNetwork.Disconnect(ctx, c)
}

func TestReady(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		plain := newConfig(t, h, func(_ *drivers.TaskConfig, c *TaskConfig) { c.Agent = false })
		a.start(plain)
		mustReady := func(a *agent, id string, want bool) {
			t.Helper()
			ready, err := a.TaskReady(id)
			must.Eq(t, want, ready)
			must.Eq(t, want, err == nil)
		}
		mustReady(a, plain.ID, true)

		h.Fail("PingGuest", errTest)
		cfg := newConfig(t, h)
		handle := a.start(cfg)
		pass(10 * time.Second)
		_, err := a.TaskReady(cfg.ID)
		must.EqError(t, err, "the guest agent has not answered yet")
		must.Eq(t, 2, strings.Count(strings.Join(h.History(), " "), "OpenConsole")) // for the output, one for each VM

		// It says what it knows, also while a ping hangs.
		synctest.Wait() // a ping of this second is not on its way any more
		h.Fail("PingGuest", nil)
		release := h.Hang("PingGuest")
		pass(1500 * time.Millisecond)
		begin := time.Now()
		mustReady(a, cfg.ID, false)
		must.Zero(t, time.Since(begin))
		release()
		pass(5 * time.Second)
		mustReady(a, cfg.ID, true)

		// Once is for good, also for the next agent.
		h.Fail("PingGuest", errTest)
		pings := h.Calls("PingGuest")
		pass(time.Minute)
		mustReady(a, cfg.ID, true)
		must.Eq(t, pings, h.Calls("PingGuest"))
		a.stop()
		next := newAgent(t, h)
		must.NoError(t, next.RecoverTask(handle))
		synctest.Wait()
		mustReady(next, cfg.ID, true)

		// But not if it was another start.
		next.stop()
		must.NoError(t, writeFile(readyPath(next.opened(), &task{cfg: cfg, vm: handleState{VMID: vmOf(cfg)}}), []byte("other")))
		next = newAgent(t, h)
		must.NoError(t, next.RecoverTask(handle))
		pass(10 * time.Second)
		mustReady(next, cfg.ID, false)
		again := cfg.Copy()
		again.ID += "2"
		next.start(again)
		pass(10 * time.Second)
		mustReady(next, again.ID, false)
		_, err = next.TaskReady("none")
		must.ErrorIs(t, err, drivers.ErrTaskNotFound)
	})
}

func TestCores_FollowTheSharedSet(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h, func(cfg *drivers.TaskConfig, _ *TaskConfig) {
			cfg.Resources.NomadResources.Cpu.ReservedCores = []uint16{6, 7}
		})
		group := cfg.Resources.LinuxResources.CpusetCgroupPath
		must.NoError(t, os.MkdirAll(group, 0o755))
		set := func(cores string) {
			must.NoError(t, os.WriteFile(filepath.Join(group, "cpuset.cpus"), []byte(cores), 0o644))
		}
		set("0-3,6-7\n")
		handle := a.start(cfg)
		must.Eq(t, []int{0, 1, 2, 3}, h.Spec(vmOf(cfg)).CPU.Shared)
		pass(10 * time.Second)
		must.Zero(t, h.Calls("SetCPUs"))

		// Another task gets two cores of its own.
		set("0-1,6-7\n")
		h.Fail("SetCPUs", errTest)
		pass(10 * time.Second)
		h.Fail("SetCPUs", nil)
		pass(10 * time.Second)
		must.Eq(t, virt.CPU{Weight: 1250, Dedicated: []int{6, 7}, Shared: []int{0, 1}}, h.Spec(vmOf(cfg)).CPU)

		// It ends while no agent is there.
		a.stop()
		set("0-7\n")
		next := newAgent(t, h)
		must.NoError(t, next.RecoverTask(handle))
		pass(10 * time.Second)
		must.Eq(t, []int{0, 1, 2, 3, 4, 5}, h.Spec(vmOf(cfg)).CPU.Shared)
		must.Eq(t, []int{6, 7}, h.Spec(vmOf(cfg)).CPU.Dedicated)
	})
}

// Each try does the same as the one before it, however many there are.
func TestDestroy_TriesStaySmall(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		h.net.Fail("Disconnect", errTest)
		must.Error(t, a.DestroyTask(cfg.ID, true))
		tries := func() int {
			before := h.net.Calls("Disconnect")
			pass(a.times.list)
			return h.net.Calls("Disconnect") - before
		}
		first := tries()
		must.Positive(t, first)
		for range 8 {
			must.Eq(t, first, tries())
		}
		h.net.Fail("Disconnect", nil)
		tries()
		h.mustBeClean(t)
	})
}

// What is left of a VM is taken away by the next start, and never again after that.
func TestDestroy_ThenStart(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		var got []*virt.Connection
		h.network = recorder{h.net, func(c *virt.Connection) { got = append(got, c) }}
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		card := h.net.Connections()[0]
		h.net.Fail("Disconnect", errTest)
		must.ErrorIs(t, a.DestroyTask(cfg.ID, true), errTest)
		h.net.Fail("Disconnect", nil)

		got = nil
		cfg.ID += "2"
		a.start(cfg)
		must.Eq(t, &card, got[0], must.Sprint("the card is not taken away with its own connection"))
		mustRun(t, a.wait(cfg.ID))
		pass(5 * a.times.list)
		must.True(t, h.Alive(vmOf(cfg)))
	})
}

// lastMoment is a host whose guest ends by itself just before it is turned off.
type lastMoment struct{ *virttest.Fake }

func (h lastMoment) PowerOff(ctx context.Context, id virt.VMID) error {
	h.End(id, virt.ReasonShutdown)
	return h.Fake.PowerOff(ctx, id)
}

func TestStop_LastMoment(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		state, err := a.turnOff(t.Context(), &Host{Hypervisor: lastMoment{h.Fake}}, vmOf(cfg))
		must.NoError(t, err)
		must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown}, state)
	})
}

// The client asks for a stop five times and then only waits. A hypervisor can be away longer.
func TestStop_GoesOn(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		result := a.wait(cfg.ID)
		h.Lose()
		for _, pause := range []time.Duration{5, 20, 80, 120, 120} {
			must.Error(t, a.StopTask(cfg.ID, 30*time.Second, ""))
			pass(pause * time.Second)
		}
		pass(time.Hour)
		mustRun(t, result)
		h.Return()
		must.True(t, mustEnd(t, result).Successful())
		must.False(t, h.Alive(vmOf(cfg)))
		must.NoError(t, a.StopTask(cfg.ID, 30*time.Second, ""))

		// Nothing goes on after that.
		calls := h.Calls("PowerOff") + h.Calls("Shutdown")
		pass(5 * time.Minute)
		must.Eq(t, calls, h.Calls("PowerOff")+h.Calls("Shutdown"))
	})
}

// Several calls for one task are one stop with the time of the last one.
func TestStop_Once(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		h.IgnoreShutdown()
		h.Fail("PowerOff", errTest)
		calls := h.Calls("PowerOff")
		results := make(chan error, 3)
		for range 3 {
			go func() { results <- a.StopTask(cfg.ID, 10*time.Second, "") }()
		}
		for range 3 {
			must.ErrorIs(t, <-results, errTest)
		}
		// Who asked after the first try had begun got the answer of the second one.
		must.Between(t, calls+1, h.Calls("PowerOff"), calls+2)
		begin := time.Now()
		h.Fail("PowerOff", nil)
		must.NoError(t, a.StopTask(cfg.ID, 20*time.Second, ""))
		must.Eq(t, a.times.again+20*time.Second, time.Since(begin))
	})
}

// A stop that still goes on when the client destroys the task does not turn off the next start.
func TestStop_LeavesTheNextStart(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		h.IgnoreShutdown()
		go func() { _ = a.StopTask(cfg.ID, 30*time.Second, "") }()
		pass(29500 * time.Millisecond)
		must.NoError(t, a.DestroyTask(cfg.ID, true))
		again := cfg.Copy()
		again.ID += "2"
		a.start(again)
		mustRun(t, a.wait(again.ID))
		must.True(t, h.Alive(vmOf(cfg)))
	})
}

// The end of the agent ends a stop. The client asks the next agent again.
func TestStop_AgentEnds(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		h.Lose()
		must.Error(t, first.StopTask(cfg.ID, 10*time.Second, ""))
		done := make(chan error, 1)
		go func() { done <- first.StopTask(cfg.ID, time.Hour, "") }()
		pass(2 * time.Second) // it waits for the next try
		first.stop()
		must.ErrorIs(t, <-done, context.Canceled)
		h.Return()

		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		mustRun(t, a.wait(cfg.ID))
		must.NoError(t, a.StopTask(cfg.ID, 10*time.Second, ""))
		must.False(t, h.Alive(vmOf(cfg)))
	})
}

// The file with the cores can be away for a moment. An empty answer would mean all cores.
func TestCores_NoAnswer(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		cfg := newConfig(t, h)
		group := cfg.Resources.LinuxResources.CpusetCgroupPath
		must.NoError(t, os.MkdirAll(group, 0o755))
		file := filepath.Join(group, "cpuset.cpus")
		must.NoError(t, os.WriteFile(file, []byte("0-1\n"), 0o644))
		first := newAgent(t, h)
		handle := first.start(cfg)
		first.stop()
		a := newAgent(t, h)
		must.NoError(t, a.RecoverTask(handle))
		for _, text := range []string{"", "\n", "x"} {
			must.NoError(t, os.WriteFile(file, []byte(text), 0o644))
			pass(10 * time.Second)
		}
		must.NoError(t, os.Remove(file))
		pass(10 * time.Second)
		must.Zero(t, h.Calls("SetCPUs"))
		must.NoError(t, os.WriteFile(file, []byte("2-3\n"), 0o644))
		pass(10 * time.Second)
		must.Eq(t, []int{2, 3}, h.Spec(vmOf(cfg)).CPU.Shared)
	})
}

func TestDestroy_HalfAFile(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		ready := readyPath(a.opened(), &task{cfg: cfg, vm: handleState{VMID: vmOf(cfg)}})
		must.NoError(t, os.WriteFile(ready+".tmp", nil, 0o600)) // the agent ended while it wrote
		must.NoError(t, a.DestroyTask(cfg.ID, true))
		h.mustBeClean(t)
	})
}

// Whenever the hypervisor comes back, the guest has all its time to shut down.
func TestStop_WholeTimeAfterAGap(t *testing.T) {
	ci.Parallel(t)
	for gap := 30 * time.Second; gap < 80*time.Second; gap += 7 * time.Second {
		t.Run(gap.String(), func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				a := newAgent(t, h)
				cfg := newConfig(t, h)
				a.start(cfg)
				result := a.wait(cfg.ID)
				h.IgnoreShutdown()
				h.Lose()
				must.Error(t, a.StopTask(cfg.ID, 30*time.Second, ""))
				pass(gap)
				h.Return()
				begin := time.Now()
				must.ErrorContains(t, mustEnd(t, result).Err, "turned off")
				must.Between(t, 30*time.Second, time.Since(begin), 30*time.Second+a.times.again)
				must.LessEq(t, 2, strings.Count(h.log.String(), "still runs, trying again"))
			})
		})
	}
}

// The next start of the task has the same VM ID. An old order to stop is not for it.
func TestStop_OldOrder(t *testing.T) {
	ci.Parallel(t)
	begin := func(t *testing.T, h *host) (*agent, *drivers.TaskConfig, *drivers.TaskConfig) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		h.IgnoreShutdown()
		again := cfg.Copy()
		again.ID += "2"
		return a, cfg, again
	}
	t.Run("between two tries", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *host) {
			a, cfg, again := begin(t, h)
			h.Fail("PowerOff", errTest)
			must.Error(t, a.StopTask(cfg.ID, time.Second, ""))
			h.Fail("PowerOff", nil)
			a.start(again)
			calls := h.Calls("ShutdownGuest") + h.Calls("Shutdown")
			mustRun(t, a.wait(again.ID))
			must.Eq(t, calls, h.Calls("ShutdownGuest")+h.Calls("Shutdown"))
		})
	})
	t.Run("before it is turned off", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *host) {
			a, cfg, again := begin(t, h)
			stopped := make(chan error, 1)
			go func() { stopped <- a.StopTask(cfg.ID, 10*time.Second, "") }()
			pass(9 * time.Second)
			release := h.Hang("PowerOff") // the start still takes the old VM away when the time is over
			started := make(chan error, 1)
			go func() {
				_, _, err := a.StartTask(again)
				started <- err
			}()
			pass(3 * time.Second)
			release()
			must.NoError(t, <-started)
			must.NoError(t, <-stopped)
			mustRun(t, a.wait(again.ID))
			must.True(t, h.Alive(vmOf(again)))
			must.StrNotContains(t, h.log.String(), "still runs")
		})
	})
}

// restart ends a task as the client does it, and starts it again at once.
func (a *agent) restart(cfg *drivers.TaskConfig) *drivers.TaskConfig {
	a.t.Helper()
	must.NoError(a.t, a.DestroyTask(cfg.ID, false))
	again := cfg.Copy()
	again.ID += "2"
	a.start(again)
	return again
}

// The guest obeys and ends, and the call that asked it does not return for a while. The client
// starts the task again meanwhile, and nobody asks the new guest to shut down.
func TestStop_CallOutlivesTheVM(t *testing.T) {
	ci.Parallel(t)
	for _, call := range []string{"ShutdownGuest", "Shutdown"} {
		t.Run(call, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				a := newAgent(t, h)
				cfg := newConfig(t, h, func(_ *drivers.TaskConfig, c *TaskConfig) { c.Agent = call == "ShutdownGuest" })
				a.start(cfg)
				h.Hang(call)
				begin := time.Now()
				stopped := make(chan error, 1)
				go func() { stopped <- a.StopTask(cfg.ID, time.Hour, "") }()
				pass(time.Second)
				h.End(vmOf(cfg), virt.ReasonShutdown)
				must.NoError(t, <-stopped)
				must.Less(t, 2*time.Second, time.Since(begin))

				again := a.restart(cfg)
				must.LessEq(t, a.times.call, time.Since(begin), must.Sprint("the next start waits for the time of the old one"))
				asked := h.Calls("ShutdownGuest") + h.Calls("Shutdown")
				mustRun(t, a.wait(again.ID))
				must.Eq(t, asked, h.Calls("ShutdownGuest")+h.Calls("Shutdown"))
			})
		})
	}
}

// What an ended task still asks for says nothing about the next start, and changes nothing at
// its VM.
func TestFollow_CallOutlivesTheVM(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		release := h.Hang("PingGuest")
		pass(1500 * time.Millisecond) // the first ping hangs
		h.End(vmOf(cfg), virt.ReasonShutdown)
		old, err := a.taskOf(cfg.ID)
		must.NoError(t, err)
		old.finish(virt.ReasonShutdown)
		again := a.restart(cfg)
		release()
		synctest.Wait()
		_, err = os.Stat(readyPath(a.opened(), old))
		must.ErrorIs(t, err, os.ErrNotExist, must.Sprint("the old task wrote that the guest is ready"))

		must.Eq(t, "", old.saw(virt.State{Phase: virt.PhaseRunning}, nil))
		must.Eq(t, virt.PhaseEnded, old.lastState().Phase)

		must.False(t, old.isReady())
		isDone, held := a.ifCurrentNow(old, func() { t.Error("called for an old task") })
		must.False(t, isDone)
		must.Nil(t, held)

		// While somebody else works with the VM, the task waits for its next turn.
		current, err := a.taskOf(again.ID)
		must.NoError(t, err)
		unlock, err := a.lock(t.Context(), vmOf(again))
		must.NoError(t, err)
		isDone, held = a.ifCurrentNow(current, func() { t.Error("called without the lock") })
		must.False(t, isDone)
		unlock()
		<-held
		isDone, _ = a.ifCurrentNow(current, func() {})
		must.True(t, isDone)
	})
}

// After a restart of the agent a call for the network card hangs and has the lock of the VM. The
// guest is asked after that, and then has its whole time.
func TestStop_TimeBeginsWithTheLock(t *testing.T) {
	ci.Parallel(t)
	const timeout = 5 * time.Second
	for name, tc := range map[string]struct{ hasAgent, isDeaf, agentFails bool }{
		"agent":             {hasAgent: true},
		"no agent":          {},
		"agent fails":       {hasAgent: true, agentFails: true},
		"deaf with agent":   {hasAgent: true, isDeaf: true},
		"deaf and no agent": {isDeaf: true},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				first := newAgent(t, h)
				cfg := newConfig(t, h, func(_ *drivers.TaskConfig, c *TaskConfig) { c.Agent = tc.hasAgent })
				handle := first.start(cfg)
				first.stop()

				h.net.Hang("Resume")
				if tc.agentFails {
					h.Fail("ShutdownGuest", errTest)
				}
				if tc.isDeaf {
					h.IgnoreShutdown()
				}
				a := newAgent(t, h)
				must.NoError(t, a.RecoverTask(handle))
				result := a.wait(cfg.ID)
				pass(1500 * time.Millisecond) // the first Resume hangs
				must.Eq(t, 1, h.net.Calls("Resume"))
				begin := time.Now()
				must.NoError(t, a.StopTask(cfg.ID, timeout, ""))
				took := time.Since(begin)
				must.Eq(t, !tc.isDeaf, mustEnd(t, result).Successful())
				must.Positive(t, h.Calls("ShutdownGuest")+h.Calls("Shutdown"))
				// A second one can hang before the VM is turned off.
				must.LessEq(t, 2*a.times.call+timeout, took)
				if tc.isDeaf {
					must.Greater(t, timeout+8*time.Second, took, must.Sprint("the guest did not have its whole time"))
				}
			})
		})
	}
}

// Another call can get the lock as soon as the first question has it no more. So the power
// button belongs to the first question.
func TestAskToEnd_FirstQuestion(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		h.IgnoreShutdown()
		h.Fail("ShutdownGuest", errTest)
		for _, tc := range []struct {
			timeout time.Duration
			want    int
		}{{3 * time.Second, 1}, {0, 0}} {
			agent, button := h.Calls("ShutdownGuest"), h.Calls("Shutdown")
			asked := false
			once := func(_ context.Context, call func()) {
				if !asked {
					asked = true
					call()
				}
			}
			_, hasEnded := a.askToEnd(t.Context(), a.opened(), vmOf(cfg), true, tc.timeout, once, nil)
			must.False(t, hasEnded)
			must.Eq(t, tc.want, h.Calls("ShutdownGuest")-agent)
			must.Eq(t, tc.want, h.Calls("Shutdown")-button)
		}
	})
}

// A try to stop hangs, and the client asks again meanwhile. The old try says nothing about now.
func TestStop_AnswerIsNotOlder(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		h.Lose()
		must.Error(t, a.StopTask(cfg.ID, 10*time.Second, ""))
		h.Return()
		release := h.Hang("State")
		pass(a.times.again + time.Second) // the next try hangs now
		stopped := make(chan error, 1)
		go func() { stopped <- a.StopTask(cfg.ID, 10*time.Second, "") }()
		pass(a.times.call)
		must.SliceEmpty(t, a.failures(stopped), must.Sprint("the answer is that of an older try"))
		release()
		must.NoError(t, <-stopped)
	})
}

func (a *agent) failures(result <-chan error) (errs []error) {
	synctest.Wait()
	select {
	case err := <-result:
		errs = append(errs, err)
	default:
	}
	return errs
}

// The guest answers while a stop has the lock of its VM, and never again.
func TestReady_WhileTheLockIsTaken(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		h.Fail("PingGuest", errTest)
		handle := a.start(cfg)
		unlock, err := a.lock(t.Context(), vmOf(cfg))
		must.NoError(t, err)
		h.Fail("PingGuest", nil)
		pass(1500 * time.Millisecond)
		h.Fail("PingGuest", errTest)
		ready, err := a.TaskReady(cfg.ID)
		must.NoError(t, err)
		must.True(t, ready)
		file := readyPath(a.opened(), &task{cfg: cfg, vm: handleState{VMID: vmOf(cfg)}})
		must.FileNotExists(t, file)
		unlock()
		synctest.Wait()
		must.FileExists(t, file)
		a.stop()

		next := newAgent(t, h)
		must.NoError(t, next.RecoverTask(handle))
		synctest.Wait()
		ready, err = next.TaskReady(cfg.ID)
		must.NoError(t, err)
		must.True(t, ready)
	})
}

// Somebody has the lock when the driver looks. The network card and the cores get their turn
// when it is free, and not at the next look: the lock can be taken then too.
func TestFollow_TurnAfterTheLock(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		group := cfg.Resources.LinuxResources.CpusetCgroupPath
		must.NoError(t, os.MkdirAll(group, 0o755))
		must.NoError(t, os.WriteFile(filepath.Join(group, "cpuset.cpus"), []byte("0-1\n"), 0o644))
		handle := first.start(cfg)
		first.stop()
		a := newAgent(t, h)
		unlock, err := a.lock(t.Context(), vmOf(cfg))
		must.NoError(t, err)
		must.NoError(t, a.RecoverTask(handle))
		pass(1500 * time.Millisecond)
		must.Zero(t, h.net.Calls("Resume"))
		must.Zero(t, h.Calls("SetCPUs"))
		unlock()
		synctest.Wait()
		must.Eq(t, 1, h.net.Calls("Resume"))
		must.Eq(t, 1, h.Calls("SetCPUs"))
	})
}

// Opening the console and asking the guest hang, and the time of one round is the same for both.
func TestFollow_TurnWhileTheGuestHangs(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		first := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := first.start(cfg)
		first.stop()
		h.Hang("OpenConsole")
		h.Hang("PingGuest")
		a := newAgent(t, h)
		must.Eq(t, a.times.agent, a.times.console+a.times.look)
		must.NoError(t, a.RecoverTask(handle))
		pass(a.times.console)
		must.Eq(t, 1, h.net.Calls("Resume"))
		pass(time.Minute)
		must.Greater(t, 10, h.Calls("PingGuest"))
	})
}
