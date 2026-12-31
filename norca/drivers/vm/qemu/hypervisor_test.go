// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

func testHypervisor(t *testing.T) (*fakeHost, *Hypervisor, string) {
	f, runDir := newFakeHost(t), testRunDir(t)
	return f, f.hypervisor(runDir), runDir
}

func startVM(t *testing.T, h *Hypervisor) (*virt.Spec, string) {
	t.Helper()
	s := testSpec(t)
	must.NoError(t, h.Define(t.Context(), s))
	must.NoError(t, h.Start(t.Context(), s.ID))
	return s, string(s.ID)
}

func mustRun(t *testing.T, h *Hypervisor, id virt.VMID) {
	t.Helper()
	state, err := h.State(t.Context(), id)
	must.NoError(t, err)
	must.Eq(t, virt.PhaseRunning, state.Phase)
}

func mustEnd(t *testing.T, h *Hypervisor, id virt.VMID, exp virt.Reason) {
	t.Helper()
	state, err := h.State(t.Context(), id)
	must.NoError(t, err)
	must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: exp}, state)
}

// forget is what libvirt does with the reasons when its daemon restarts.
func (f *fakeHost) forget() {
	f.stop()
	f.lock.Lock()
	for _, d := range f.domains {
		d.reason = 0
	}
	f.lock.Unlock()
	f.start()
}

func TestReason_KeptOverDaemonRestart(t *testing.T) {
	for name, tc := range map[string]struct {
		end func(f *fakeHost, d *fakeDomain)
		exp virt.Reason
	}{
		"shutdown": {func(f *fakeHost, d *fakeDomain) {
			f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
		}, virt.ReasonShutdown},
		"crash": {func(f *fakeHost, d *fakeDomain) {
			f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed)
		}, virt.ReasonCrashed},
		"signal of the host": {func(f *fakeHost, d *fakeDomain) {
			f.appendLog(d.dom.Name, "x qemu-system-x86_64: terminating on signal 15 from pid 1 (/usr/lib/systemd/systemd)\n")
			f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
		}, virt.ReasonPowerOff},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, runDir := testHypervisor(t)
			events, err := h.Events(t.Context())
			must.NoError(t, err)
			s, id := startVM(t, h)
			f.on(id, func(d *fakeDomain) { tc.end(f, d) })
			for event := range events {
				if event.State.Phase == virt.PhaseEnded {
					must.Eq(t, tc.exp, event.State.Reason)
					break
				}
			}
			f.forget()
			// Also for an agent that starts now.
			mustEnd(t, f.hypervisor(runDir), s.ID, tc.exp)
			infos, err := h.List(t.Context())
			must.NoError(t, err)
			must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner, State: virt.State{Phase: virt.PhaseEnded, Reason: tc.exp}}}, infos)
		})
	}
}

func TestReason_OutOfMemory(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.on(id, func(d *fakeDomain) {
		f.kernel = append(f.kernel, fmt.Sprintf("6,1,123,-;Memory cgroup out of memory: Killed process %d (qemu-system-x86) total-vm:1kB", d.pid), "6,2,124,-;x")
		f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed)
	})
	mustEnd(t, h, s.ID, virt.ReasonOutOfMemory)
	// Another process was killed.
	other, otherID := startVM(t, h)
	f.on(otherID, func(d *fakeDomain) {
		f.kernel = []string{"6,1,123,-;Out of memory: Killed process 1 (qemu-kvm) total-vm:1kB"}
		f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed)
	})
	mustEnd(t, h, other.ID, virt.ReasonCrashed)
}

// TestState_NoDaemon: without libvirt only a QEMU that is gone is an end.
func TestState_NoDaemon(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.stop()
	state, err := h.State(t.Context(), s.ID)
	must.Error(t, err)
	must.Eq(t, virt.State{}, state)

	var pid int
	f.on(id, func(d *fakeDomain) { pid = d.pid; f.gone(d) })
	mustEnd(t, h, s.ID, virt.ReasonUnknown)

	// Another process has the number now.
	f.write(fmt.Sprintf("/proc/%d/stat", pid), stat(pid, "S", 999_999))
	mustEnd(t, h, s.ID, virt.ReasonUnknown)
	// One that ended and was not collected yet.
	f.write(fmt.Sprintf("/proc/%d/stat", pid), stat(pid, "Z", uint64(pid)*10))
	mustEnd(t, h, s.ID, virt.ReasonUnknown)
	// It is the same one.
	f.write(fmt.Sprintf("/proc/%d/stat", pid), stat(pid, "S", uint64(pid)*10))
	_, err = h.State(t.Context(), s.ID)
	must.Error(t, err)

	// The better answer comes later.
	f.remove(fmt.Sprintf("/proc/%d", pid))
	f.on(id, func(d *fakeDomain) { f.end(d, golibvirt.DomainShutoffCrashed, 0) })
	f.start()
	waitFor(t, func() bool {
		state, _ := h.State(t.Context(), s.ID)
		return state.Reason == virt.ReasonCrashed
	})
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it does not come")
		}
	}
}

// TestState_LostDirectory: the agent lost what it wrote down. A VM that runs is
// seen again, and the reason of an end is that of libvirt.
func TestState_LostDirectory(t *testing.T) {
	f, h, runDir := testHypervisor(t)
	s, id := startVM(t, h)
	must.NoError(t, os.RemoveAll(runDir))
	state, err := h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.PhaseRunning, state.Phase)
	f.on(id, func(d *fakeDomain) {
		f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed)
	})
	mustEnd(t, h, s.ID, virt.ReasonCrashed)
}

// TestState_OldAnswer: libvirt said "running" just before the end, and the
// answer comes after it. It must not take away what is known of the end.
func TestState_OldAnswer(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	must.NoError(t, h.Shutdown(t.Context(), s.ID))
	mustEnd(t, h, s.ID, virt.ReasonShutdown)
	f.on(id, func(d *fakeDomain) { d.state = golibvirt.DomainRunning })
	state, err := h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.State{}, state)
	f.on(id, func(d *fakeDomain) { d.state, d.reason = golibvirt.DomainShutoff, 0 })
	mustEnd(t, h, s.ID, virt.ReasonShutdown)
}

// TestState_RunningWithoutQEMU: QEMU was killed while the daemon was away. The daemon
// says "running" once more before it looks.
func TestState_RunningWithoutQEMU(t *testing.T) {
	for name, change := range map[string]func(*Hypervisor, virt.VMID) error{
		"known":            func(*Hypervisor, virt.VMID) error { return nil },
		"nothing written":  func(h *Hypervisor, id virt.VMID) error { return h.proofs.remove(id) },
		"start not seen":   func(h *Hypervisor, id virt.VMID) error { return h.change(id, func(p *proof) { p.PID = 0 }) },
		"process not seen": func(h *Hypervisor, id virt.VMID) error { return h.change(id, func(p *proof) { p.PID = pidUnseen }) },
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			must.NoError(t, change(h, s.ID))
			f.on(id, func(d *fakeDomain) { f.remove(fmt.Sprintf("/proc/%d", d.pid)) })
			state, err := h.State(t.Context(), s.ID)
			must.NoError(t, err)
			must.Eq(t, virt.State{}, state)
			infos, err := h.List(t.Context())
			must.NoError(t, err)
			must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner}}, infos)
			must.ErrorIs(t, h.Start(t.Context(), s.ID), errRuns)
			must.ErrorIs(t, h.Remove(t.Context(), s.ID), errRuns)

			f.on(id, func(d *fakeDomain) { f.end(d, golibvirt.DomainShutoffCrashed, 0) })
			state, err = h.State(t.Context(), s.ID)
			must.NoError(t, err)
			must.Eq(t, virt.PhaseEnded, state.Phase)
			must.NoError(t, h.Start(t.Context(), s.ID))
		})
	}
}

// TestReason_EndWithoutDaemon: a guest that shuts down while the daemon is away keeps its
// QEMU until the daemon is back. The daemon ends it before it answers anybody. The driver
// must not take that for an end that nobody can explain.
func TestReason_EndWithoutDaemon(t *testing.T) {
	const (
		signal  = "qemu-kvm: terminating on signal 15 from pid 78 (/usr/sbin/libvirtd)\n"
		foreign = "qemu-kvm: terminating on signal 15 from pid 1 (systemd)\n"
	)
	powerOff := virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff}
	for name, tc := range map[string]struct {
		log string
		exp virt.State
	}{
		"not said yet":  {signal, virt.State{}},
		"shutdown":      {signal + said("shutdown"), virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown}},
		"turned off":    {signal + said("destroyed"), virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff}},
		"crashed":       {said("crashed"), virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonCrashed}},
		"taken over":    {signal + said("daemon"), virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff}},
		"cut signal":    {"qemu-kvm: terminating on signal 15 from pid 7", virt.State{Phase: virt.PhaseEnded}},
		"another word":  {signal + said("saved"), virt.State{}},
		"another run":   {signal + said("shutdown") + "2026-01-02 03:06:00.000+0000: starting up libvirt version: 9\n", virt.State{Phase: virt.PhaseEnded}},
		"long ago":      {foreign + strings.Repeat("a disk with an error\n", 10_000) + said("shutdown"), powerOff},
		"another cause": {foreign, powerOff},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			f.stop()
			f.on(id, func(d *fakeDomain) { f.gone(d) })
			f.appendLog(id, tc.log)
			state, err := h.State(t.Context(), s.ID)
			must.Eq(t, tc.exp, state)
			must.Eq(t, state.Phase == virt.PhaseUnknown, err != nil)
		})
	}
}

// TestReason_OnlyWholeLines: the same words in a line of QEMU are no reason.
func TestReason_OnlyWholeLines(t *testing.T) {
	for _, tc := range []struct {
		log string
		exp virt.Reason
	}{
		{"qemu: guest: shutting down, reason=shutdown\n", virt.ReasonUnknown},
		{"x " + said("shutdown"), virt.ReasonUnknown},
		{strings.TrimSpace(said("shutdown")) + "x\n", virt.ReasonUnknown},
		{strings.TrimSpace(said("shutdown")) + " x\n", virt.ReasonUnknown},
		{said("crashed") + "qemu: guest: shutting down, reason=shutdown\n", virt.ReasonCrashed},
		{said("crashed") + said("shutdown"), virt.ReasonShutdown}, // the start is in an older part
		{said("crashed") + "x: starting up libvirt version: 9\n", virt.ReasonCrashed},
	} {
		f, h, _ := testHypervisor(t)
		s, id := startVM(t, h)
		f.stop()
		f.on(id, func(d *fakeDomain) { f.gone(d) })
		f.appendLog(id, tc.log)
		state, err := h.State(t.Context(), s.ID)
		must.NoError(t, err)
		must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: tc.exp}, state, must.Sprint(tc.log))
	}
}

// audited writes a line about a VM as libvirt has it in the audit of the host.
func audited(pid int, op, part string, changes ...string) func(*fakeHost, *Hypervisor, *virt.Spec) {
	return func(f *fakeHost, h *Hypervisor, s *virt.Spec) {
		p, err := h.proofs.load(s.ID)
		must.NoError(f.t, err)
		f.write("/var/log/audit/audit.log", "type=SERVICE_START msg=audit(1798691762.300:209): pid=1 uid=0\n")
		f.write("/var/log/audit/audit.log"+part, strings.NewReplacer(changes...).Replace(fmt.Sprintf(`type=VIRT_CONTROL msg=audit(1798691762.371:210): pid=%d uid=0 auid=4294967295 `+
			`msg='virt=kvm op=%s reason=shutdown vm="%s" uuid=%s vm-pid=0 exe="/usr/sbin/virtqemud" res=success'`, pid, op, s.ID, p.UUID))+"\n")
	}
}

// TestReason_NoNameOfTheSender: with SELinux QEMU writes only the number of the
// process that ended it. After a shutdown by the guest that is the daemon of libvirt,
// and without work it is gone two minutes later. A shutdown that is not known as one
// lets a batch job run again.
func TestReason_NoNameOfTheSender(t *testing.T) {
	const second = "501"
	for name, tc := range map[string]struct {
		sender string
		before func(f *fakeHost, h *Hypervisor, s *virt.Spec) // while the VM runs
		after  string                                         // the daemon when somebody asks
		exp    virt.Reason
	}{
		"daemon of the start": {"500", nil, "", virt.ReasonShutdown},
		"and another one now": {"500", nil, second, virt.ReasonShutdown},
		"daemon was restarted": {second, func(f *fakeHost, h *Hypervisor, s *virt.Spec) {
			f.write(daemonPID, second)
			_, err := h.State(t.Context(), s.ID)
			must.NoError(t, err)
		}, "502", virt.ReasonShutdown},
		"daemon was restarted, and a list": {second, func(f *fakeHost, h *Hypervisor, _ *virt.Spec) {
			f.write(daemonPID, second)
			_, err := h.List(t.Context())
			must.NoError(t, err)
		}, "502", virt.ReasonShutdown},
		"daemon of a start that nobody saw end": {"500", func(f *fakeHost, h *Hypervisor, s *virt.Spec) {
			must.NoError(t, h.change(s.ID, func(p *proof) { p.PID, p.Daemon = 0, 0 }))
			_, err := h.State(t.Context(), s.ID)
			must.NoError(t, err)
		}, second, virt.ReasonShutdown},
		"a look without its number": {"500", func(f *fakeHost, h *Hypervisor, s *virt.Spec) {
			f.remove(daemonPID)
			_, err := h.State(t.Context(), s.ID)
			must.NoError(t, err)
		}, second, virt.ReasonShutdown},
		"the daemon of now": {second, nil, second, virt.ReasonShutdown},
		"somebody else":     {"77", nil, "500", virt.ReasonPowerOff},
		"nobody knows":      {"77", nil, second, virt.ReasonUnknown},
		"the audit knows":   {"77", audited(77, "stop", ""), second, virt.ReasonShutdown},
		"the audit knows, and the number is used again": {"77", func(f *fakeHost, h *Hypervisor, s *virt.Spec) {
			f.write("/proc/77/comm", "bash\n")
			audited(77, "stop", "")(f, h, s)
		}, second, virt.ReasonShutdown},
		"a program that is there": {"77", func(f *fakeHost, _ *Hypervisor, _ *virt.Spec) {
			f.write("/proc/77/comm", "bash\n")
		}, second, virt.ReasonPowerOff},
		"the audit before knows":     {"77", audited(77, "stop", ".1"), "", virt.ReasonShutdown},
		"the audit of another one":   {"7", audited(77, "stop", ""), second, virt.ReasonUnknown},
		"the audit of the start":     {"77", audited(77, "start", ""), second, virt.ReasonUnknown},
		"the audit of an earlier VM": {"77", audited(77, "stop", "", "uuid=", "uuid=0"), second, virt.ReasonUnknown},
		"the audit of another name":  {"77", audited(77, "stop", "", `vm="`, `vm="x`), second, virt.ReasonUnknown},
		"the record is lost": {"77", func(f *fakeHost, h *Hypervisor, s *virt.Spec) {
			audited(77, "stop", "")(f, h, s)
			must.NoError(t, h.proofs.remove(s.ID))
		}, second, virt.ReasonPowerOff},
		"the audit of another end":     {"77", audited(77, "stop", "", "reason=shutdown", "reason=destroyed"), second, virt.ReasonUnknown},
		"no sender":                    {"", nil, second, virt.ReasonUnknown},
		"no sender, and no daemon now": {"", nil, "", virt.ReasonUnknown},
		"the sender 0": {"0", func(_ *fakeHost, h *Hypervisor, s *virt.Spec) {
			must.NoError(t, h.change(s.ID, func(p *proof) { p.Daemon = 0 }))
		}, "", virt.ReasonUnknown},
		"nobody ever saw a daemon": {"77", func(f *fakeHost, h *Hypervisor, s *virt.Spec) {
			must.NoError(t, h.change(s.ID, func(p *proof) { p.Daemon = 0 }))
		}, "", virt.ReasonUnknown},
		"a name after all":            {"77 (/usr/bin/x)", nil, second, virt.ReasonPowerOff},
		"nobody knows, and no daemon": {"77", nil, "", virt.ReasonUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			if tc.before != nil {
				tc.before(f, h, s)
			}
			if tc.sender != "" {
				tc.sender = " from pid " + tc.sender
				if !strings.Contains(tc.sender, "(") {
					tc.sender += " (<unknown process>)"
				}
			}
			f.on(id, func(d *fakeDomain) {
				f.appendLog(id, "qemu-kvm: terminating on signal 15"+tc.sender+"\n"+said("shutdown"))
				f.end(d, golibvirt.DomainShutoffUnknown, 0)
			})
			if f.remove(daemonPID); tc.after != "" {
				f.write(daemonPID, tc.after)
			}
			mustEnd(t, h, s.ID, tc.exp)
		})
	}
}

// TestReason_LogWithoutRecord: nobody knows then of which VM the log is. It can be left
// of an earlier one, and this one never started.
func TestReason_LogWithoutRecord(t *testing.T) {
	for _, tc := range []struct {
		said    string
		libvirt golibvirt.DomainShutoffReason
		exp     virt.Reason
	}{
		{"shutdown", golibvirt.DomainShutoffUnknown, virt.ReasonUnknown},
		{"shutdown", golibvirt.DomainShutoffShutdown, virt.ReasonShutdown},
		{"crashed", golibvirt.DomainShutoffUnknown, virt.ReasonCrashed},
	} {
		for _, change := range []func(h *Hypervisor, id virt.VMID) error{
			func(h *Hypervisor, id virt.VMID) error { return h.proofs.remove(id) },
			func(h *Hypervisor, id virt.VMID) error { return h.change(id, func(p *proof) { p.UUID = "another" }) },
		} {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			f.on(id, func(d *fakeDomain) {
				f.appendLog(id, said(tc.said))
				f.end(d, tc.libvirt, 0)
			})
			must.NoError(t, change(h, s.ID))
			mustEnd(t, h, s.ID, tc.exp)
		}
	}
}

// TestReason_RotatedLog: the signal is in the older part of the log, and the end in the
// new one.
func TestReason_RotatedLog(t *testing.T) {
	const signal = "qemu-kvm: terminating on signal 15 from pid 1 (systemd)\n"
	start := strings.Replace(newRun, "03:04:05.678", "04:04:05.678", 1)
	for name, tc := range map[string]struct {
		older, log string
		exp        virt.Reason
	}{
		"between the signal and the end": {start + signal, said("shutdown"), virt.ReasonPowerOff},
		"after the end":                  {start + signal + said("shutdown"), "", virt.ReasonPowerOff},
		"before the signal":              {start, signal + said("shutdown"), virt.ReasonPowerOff},
		"no signal":                      {start, said("shutdown"), virt.ReasonShutdown},
		"an older run":                   {start + signal + said("shutdown"), start + said("shutdown"), virt.ReasonShutdown},
		"an older run without an end":    {start + signal, start + said("shutdown"), virt.ReasonShutdown},
		"an older run, and no start":     {start + signal + said("destroyed"), "x\n" + said("shutdown"), virt.ReasonShutdown},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			f.on(id, func(d *fakeDomain) { f.end(d, golibvirt.DomainShutoffUnknown, 0) })
			f.write(logDir+id+".log.0", tc.older)
			f.write(logDir+id+".log", tc.log)
			mustEnd(t, h, s.ID, tc.exp)
			if name == "between the signal and the end" {
				run, err := h.sys.lastRun(s.ID)
				must.NoError(t, err)
				must.Eq(t, tc.older+tc.log, run)
				f.remove(logDir + id + ".log")
				run, err = h.sys.lastRun(s.ID)
				must.NoError(t, err)
				must.StrContains(t, run, signal, must.Sprint("the new part is not there yet"))
			}
		})
	}
}

// TestReason_LogIsLate: the last words of QEMU are on their way through a daemon.
func TestReason_LogIsLate(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.stop()
	f.on(id, func(d *fakeDomain) { f.gone(d) })
	time.AfterFunc(logPause/4, func() { f.appendLog(id, said("shutdown")) })
	mustEnd(t, h, s.ID, virt.ReasonShutdown)
}

// TestReason_ForgottenIsInLog: the daemon restarted before anybody asked it.
func TestReason_ForgottenIsInLog(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.on(id, func(d *fakeDomain) {
		f.appendLog(id, said("shutdown"))
		f.end(d, golibvirt.DomainShutoffUnknown, 0)
	})
	mustEnd(t, h, s.ID, virt.ReasonShutdown)
}

// TestReason_LastRun: a signal in the run before says nothing about this one.
func TestReason_LastRun(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.on(id, func(d *fakeDomain) {
		f.appendLog(id, "qemu-kvm: terminating on signal 15 from pid 1 (systemd)\n")
		f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
	})
	mustEnd(t, h, s.ID, virt.ReasonPowerOff)
	must.NoError(t, h.Start(t.Context(), s.ID))
	f.on(id, func(d *fakeDomain) {
		// QEMU cannot see the name of the daemon with SELinux.
		f.write("/proc/77/comm", "virtqemud\n")
		f.appendLog(id, "qemu-kvm: terminating on signal 15 from pid 77 (<unknown process>)\n")
		f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
	})
	mustEnd(t, h, s.ID, virt.ReasonShutdown)
}

// TestState_ContextEnded: also what the host itself knows is no answer then.
func TestState_ContextEnded(t *testing.T) {
	_, h, _ := testHypervisor(t)
	s, _ := startVM(t, h)
	must.NoError(t, h.PowerOff(t.Context(), s.ID))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	state, err := h.State(ctx, s.ID)
	must.ErrorIs(t, err, context.Canceled)
	must.Eq(t, virt.State{}, state)
}

// TestState_StartedMeanwhile: libvirt answered before the start, and the answer
// comes after it.
func TestState_StartedMeanwhile(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	must.NoError(t, h.Shutdown(t.Context(), s.ID))
	mustEnd(t, h, s.ID, virt.ReasonShutdown)

	reached, goOn := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	real := f.daemon.host
	f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
		if proc == callMetadata && first.CompareAndSwap(false, true) {
			close(reached)
			<-goOn
		}
		return real(proc, args)
	}
	result := make(chan virt.State, 1)
	go func() {
		state, _ := h.State(t.Context(), s.ID)
		result <- state
	}()
	<-reached
	must.NoError(t, h.Start(t.Context(), s.ID))
	f.on(id, func(d *fakeDomain) {
		f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed)
	})
	close(goOn)
	must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonCrashed}, <-result)
}

// TestStart_EndsAtOnce: the VM is gone before its QEMU was found.
func TestStart_EndsAtOnce(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s := testSpec(t)
	must.NoError(t, h.Define(t.Context(), s))
	real := f.daemon.host
	f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
		out, e := real(proc, args)
		if proc == callCreate {
			f.on(string(s.ID), func(d *fakeDomain) {
				f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
			})
		}
		return out, e
	}
	must.NoError(t, h.Start(t.Context(), s.ID))
	mustEnd(t, h, s.ID, virt.ReasonShutdown)
}

// TestStart_OldQEMU: libvirt lost the QEMU of a VM, and it still writes.
func TestStart_OldQEMU(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.on(id, func(d *fakeDomain) { d.state = golibvirt.DomainShutoff })
	must.ErrorIs(t, h.Start(t.Context(), s.ID), errQEMULeft)
	must.ErrorIs(t, h.Define(t.Context(), s), errQEMULeft)
}

// TestEvents_FailedStart: the event comes after the call has returned, and does
// not make a crash of it.
func TestEvents_FailedStart(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s := testSpec(t)
	s.Disks[0].Path += ".missing"
	must.NoError(t, h.Define(t.Context(), s))
	must.Error(t, h.Start(t.Context(), s.ID))
	events, err := h.Events(t.Context())
	must.NoError(t, err)
	f.on(string(s.ID), func(d *fakeDomain) {
		f.emitFor(d.dom, int32(golibvirt.DomainEventStopped), int32(golibvirt.DomainEventStoppedFailed))
	})
	must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonFailed}, (<-events).State)
	mustEnd(t, h, s.ID, virt.ReasonFailed)
}

// TestSystem_OtherQEMU: the file with the number is an old one.
func TestSystem_OtherQEMU(t *testing.T) {
	f, h, _ := testHypervisor(t)
	_, id := startVM(t, h)
	var pid int
	f.on(id, func(d *fakeDomain) { pid = d.pid })
	f.write("/run/libvirt/qemu/norca-other.pid", fmt.Sprint(pid))
	for id, exp := range map[virt.VMID]int{"norca-other": 0, virt.VMID(id): pid} {
		got, err := h.living(id)
		must.NoError(t, err)
		must.Eq(t, exp, got)
	}
}

// TestStart_GivenUp: the host carries out a start after the caller left. The
// reason of the run before it must not become the reason of this one.
func TestStart_GivenUp(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	must.NoError(t, h.Shutdown(t.Context(), s.ID))
	mustEnd(t, h, s.ID, virt.ReasonShutdown)

	release := f.hang(proc(callCreate))
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- h.Start(ctx, s.ID) }()
	waitFor(t, func() bool { return len(f.got(proc(callCreate))) == 2 })
	state, err := h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.State{}, state, must.Sprint("nobody knows it while it starts"))
	cancel()
	must.ErrorIs(t, <-result, errMaybeDone)
	mustEnd(t, h, s.ID, virt.ReasonUnknown)

	release()
	waitFor(t, func() bool { return f.alive(id) })
	state, err = h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.PhaseRunning, state.Phase)
	f.on(id, func(d *fakeDomain) {
		f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed)
	})
	mustEnd(t, h, s.ID, virt.ReasonCrashed)
}

// TestEvents_EarlierRun: a late event about the run before is no end.
func TestEvents_EarlierRun(t *testing.T) {
	f, h, _ := testHypervisor(t)
	events, err := h.Events(t.Context())
	must.NoError(t, err)
	s, id := startVM(t, h)
	must.Eq(t, virt.PhaseRunning, (<-events).State.Phase)
	f.on(id, func(d *fakeDomain) {
		f.emitFor(d.dom, int32(golibvirt.DomainEventStopped), int32(golibvirt.DomainEventStoppedShutdown))
		f.emitFor(d.dom, int32(golibvirt.DomainEventSuspended), int32(golibvirt.DomainEventSuspendedIoerror))
		other := d.dom
		other.Name = "somebody"
		f.emitFor(other, int32(golibvirt.DomainEventStarted), 0)
		f.emitFor(d.dom, int32(golibvirt.DomainEventResumed), 0)
	})
	for _, exp := range []virt.Phase{virt.PhaseUnknown, virt.PhaseNoSpace, virt.PhaseRunning} {
		event := <-events
		must.Eq(t, s.ID, event.ID)
		must.Eq(t, virt.State{Phase: exp}, event.State)
	}
	state, err := h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.PhaseRunning, state.Phase)
}

// TestEvents_SlowReader: the channel is closed, and the other reader gets all.
func TestEvents_SlowReader(t *testing.T) {
	f, h, _ := testHypervisor(t)
	slow, err := h.Events(t.Context())
	must.NoError(t, err)
	quick, err := h.Events(t.Context())
	must.NoError(t, err)
	_, id := startVM(t, h)
	<-quick
	var dom golibvirt.Domain
	f.on(id, func(d *fakeDomain) { dom = d.dom })
	before := f.connected()
	for range maxEvents + 1 {
		f.emitFor(dom, int32(golibvirt.DomainEventResumed), 0)
		must.Eq(t, virt.PhaseRunning, (<-quick).State.Phase)
	}
	// Who reads before the channel is full gets all, and waits for more.
	waitFor(t, func() bool { return f.connected() < before })
	n := 0
	for range slow {
		n++
	}
	must.Eq(t, maxEvents, n)
}

func TestPowerOff_NotRunningIsSuccess(t *testing.T) {
	f, h, _ := testHypervisor(t)
	must.NoError(t, h.PowerOff(t.Context(), "norca-x-web"))
	s, id := startVM(t, h)
	f.on(id, func(d *fakeDomain) {
		f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed)
	})
	must.NoError(t, h.PowerOff(t.Context(), s.ID))
	mustEnd(t, h, s.ID, virt.ReasonCrashed)
}

// TestPowerOff_RealRefusal: libvirt says that it cannot do it, and the VM runs.
func TestPowerOff_RealRefusal(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, _ := startVM(t, h)
	f.set(func() {
		f.refuse = func(r request) *golibvirt.Error {
			if r.proc == callDestroy || r.proc == callShutdown {
				return errOff
			}
			return nil
		}
	})
	must.Error(t, h.PowerOff(t.Context(), s.ID))
	must.Error(t, h.Shutdown(t.Context(), s.ID))
}

// hangVMs starts VMs that do not end when they are turned off: each try takes 10 s.
func hangVMs(t *testing.T, f *fakeHost, h *Hypervisor, n int) (ids []virt.VMID) {
	hang := map[string]bool{}
	for range n {
		s, id := startVM(t, h)
		ids, hang[id] = append(ids, s.ID), true
	}
	real := f.daemon.host
	f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
		if proc == callDestroy && hang[string(args[4:4+binary.BigEndian.Uint32(args)])] {
			time.Sleep(10 * time.Second)
			return nil, errInternal
		}
		return real(proc, args)
	}
	return ids
}

// VMs that hang keep the places for power offs. Only what has to turn a VM off needs one.
func TestPowerOff_PlaceOnlyForVMsThatRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h, _ := testHypervisor(t)
		ended, id := startVM(t, h)
		f.on(id, func(d *fakeDomain) {
			f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
		})
		for _, id := range hangVMs(t, f, h, 8) {
			go func() { _ = h.PowerOff(t.Context(), id) }()
		}
		synctest.Wait()
		must.Len(t, maxPowerOff, f.got(proc(callDestroy)))

		start := time.Now()
		next := testSpec(t)
		for _, id := range []virt.VMID{next.ID, ended.ID} {
			must.NoError(t, h.PowerOff(t.Context(), id))
			must.NoError(t, h.Remove(t.Context(), id))
		}
		must.NoError(t, h.Define(t.Context(), next))
		must.NoError(t, h.Start(t.Context(), next.ID))
		mustRun(t, h, next.ID)
		must.Zero(t, time.Since(start))
		time.Sleep(time.Minute)
	})
}

// The driver tries for ever to turn a VM off that hangs. The others get a place too.
func TestPowerOff_AgainLeavesAPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h, _ := testHypervisor(t)
		s, _ := startVM(t, h)
		begin := time.Now()
		ids := hangVMs(t, f, h, 8)
		for _, id := range ids {
			go func() {
				for time.Since(begin) < 3*time.Minute {
					_ = h.PowerOff(t.Context(), id)
					time.Sleep(time.Second)
				}
			}()
		}
		time.Sleep(time.Minute) // each of them had its first try
		for time.Since(begin) < 2*time.Minute {
			start := time.Now()
			must.NoError(t, h.PowerOff(t.Context(), s.ID))
			must.NoError(t, h.Remove(t.Context(), s.ID))
			must.Zero(t, time.Since(start))
			must.NoError(t, h.Define(t.Context(), s))
			must.NoError(t, h.Start(t.Context(), s.ID))
			time.Sleep(3 * time.Second)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		must.MapLen(t, 8, h.pool.hanging)
		for _, id := range ids {
			f.on(string(id), func(d *fakeDomain) {
				f.end(d, golibvirt.DomainShutoffDestroyed, golibvirt.DomainEventStoppedDestroyed)
			})
			must.NoError(t, h.Remove(t.Context(), id))
		}
		must.MapEmpty(t, h.pool.hanging)
	})
}

// The VM ends by itself, or is gone, after the driver saw that it runs.
func TestPowerOff_EndsMeanwhile(t *testing.T) {
	for name, gone := range map[string]bool{"ended": false, "gone": true} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			real, asked := f.daemon.host, 0
			f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
				if proc == callLookup {
					if asked++; asked == 2 {
						f.on(id, func(d *fakeDomain) {
							f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
							if gone {
								delete(f.domains, id)
							}
						})
					}
				}
				return real(proc, args)
			}
			must.NoError(t, h.PowerOff(t.Context(), s.ID))
			if !gone {
				mustEnd(t, h, s.ID, virt.ReasonShutdown)
			}
			must.NoError(t, h.Remove(t.Context(), s.ID))
		})
	}
}

func TestRemove_AppArmorFiles(t *testing.T) {
	f, h, runDir := testHypervisor(t)
	dir := "/etc/apparmor.d/libvirt/"
	s, id := startVM(t, h)
	var uuid string
	f.on(id, func(d *fakeDomain) { uuid = uuidOf(d.dom) })
	other := "libvirt-" + strings.Repeat("a", 8) + uuid[8:]
	f.write(dir+"TEMPLATE.qemu", "")
	for _, name := range []string{"libvirt-" + uuid, other} {
		f.write(dir+name, "")
		f.write(dir+name+".files", "")
	}
	left := func() (names []string) {
		entries, err := os.ReadDir(filepath.Join(f.root, dir))
		must.NoError(t, err)
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}

	must.NoError(t, writeFile(h.proofs.console(s.ID), ""))
	must.Error(t, h.Remove(t.Context(), s.ID), must.Sprint("it runs"))
	must.SliceLen(t, 5, left())
	must.NoError(t, h.PowerOff(t.Context(), s.ID))
	must.NoError(t, h.Remove(t.Context(), s.ID))
	must.SliceContainsAll(t, []string{"TEMPLATE.qemu", other, other + ".files"}, left())

	entries, err := os.ReadDir(runDir)
	must.NoError(t, err)
	must.SliceEmpty(t, entries, must.Sprint("the socket and what was written down"))

	// Something that is no UUID never gets into a path.
	f.write(dir+"libvirt-", "")
	must.NoError(t, h.sys.removeAppArmor(""))
	must.SliceLen(t, 4, left())
	f.remove(dir + "libvirt-")

	// The agent lost what it wrote down.
	s, id = startVM(t, h)
	f.on(id, func(d *fakeDomain) { uuid = uuidOf(d.dom) })
	f.write(dir+"libvirt-"+uuid, "")
	must.NoError(t, h.PowerOff(t.Context(), s.ID))
	must.NoError(t, os.RemoveAll(runDir))
	must.NoError(t, h.Remove(t.Context(), s.ID))
	must.SliceLen(t, 3, left())

	// Somebody removed the definition, and the files are still there.
	s, id = startVM(t, h)
	f.on(id, func(d *fakeDomain) {
		uuid = uuidOf(d.dom)
		f.end(d, 0, 0)
		delete(f.domains, id)
	})
	f.write(dir+"libvirt-"+uuid, "")
	must.NoError(t, h.Remove(t.Context(), s.ID))
	must.SliceLen(t, 3, left())
}

// TestRemove_StartWasFaster: a start that was given up runs just when the
// definition goes away.
func TestRemove_StartWasFaster(t *testing.T) {
	for name, answer := range map[string]*golibvirt.Error{"goes on without a definition": nil, "definition stays": errOff} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s := testSpec(t)
			must.NoError(t, h.Define(t.Context(), s))
			real, first := f.daemon.host, true
			f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
				if proc == callUndefine && first {
					first = false
					f.on(string(s.ID), f.run)
					if answer != nil {
						return nil, answer
					}
				}
				return real(proc, args)
			}
			must.NoError(t, h.Remove(t.Context(), s.ID))
			must.False(t, f.alive(string(s.ID)))
			_, err := h.State(t.Context(), s.ID)
			must.ErrorIs(t, err, virt.ErrNotFound)
		})
	}
}

func TestList_OnlyThisNode(t *testing.T) {
	f, h, _ := testHypervisor(t)
	mine, _ := startVM(t, h)
	other := testSpec(t)
	other.Owner.NodeID = "node-2"
	must.NoError(t, h.Define(t.Context(), other))
	foreign, foreignID := startVM(t, h)
	f.on(foreignID, func(d *fakeDomain) { d.meta = "" }) // somebody else made it
	must.NoError(t, h.proofs.remove(foreign.ID))

	infos, err := h.List(t.Context())
	must.NoError(t, err)
	must.Len(t, 1, infos)
	must.Eq(t, mine.ID, infos[0].ID)

	others, err := h.ListOthers(t.Context())
	must.NoError(t, err)
	must.Len(t, 1, others)
	must.Eq(t, other.ID, others[0].ID)
	must.Eq(t, other.Owner, others[0].Owner)
	must.NotEq(t, virt.PhaseRunning, others[0].State.Phase)

	// One that is ours and cannot be read must not be left out in silence.
	f.on(foreignID, func(d *fakeDomain) { d.meta = "<vm xmlns='" + metadataSpace + "'>x</vm>" })
	_, err = h.List(t.Context())
	must.ErrorContains(t, err, string(foreign.ID))
}

// TestList_LostDomain: libvirt has no such VM any more, and its QEMU lives.
func TestList_LostDomain(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.on(id, func(*fakeDomain) { delete(f.domains, id) })
	infos, err := h.List(t.Context())
	must.NoError(t, err)
	must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner}}, infos)
	state, err := h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.State{}, state)
}

// TestList_IsWhole: who gets a list may remove what is not in it. So there is none
// if a VM is missing.
func TestList_IsWhole(t *testing.T) {
	lists := map[string]func(*Hypervisor, context.Context) ([]virt.Info, error){
		"mine": (*Hypervisor).List, "others": (*Hypervisor).ListOthers,
	}
	for name, list := range lists {
		t.Run(name, func(t *testing.T) {
			none := lists[map[string]string{"mine": "others", "others": "mine"}[name]]
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			if name == "others" {
				h.nodeID = "node-2"
			}
			infos, err := list(h, t.Context())
			must.NoError(t, err)
			must.Len(t, 1, infos)
			must.Eq(t, virt.PhaseRunning, infos[0].State.Phase)

			f.on(id, func(d *fakeDomain) { d.meta = "<norca" })
			_, err = list(h, t.Context())
			must.ErrorContains(t, err, id)

			// libvirt lost the VM, and its QEMU lives.
			var lost *fakeDomain
			f.on(id, func(d *fakeDomain) {
				lost = d
				delete(f.domains, id)
			})
			infos, err = list(h, t.Context())
			must.NoError(t, err)
			must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner}}, infos)
			infos, err = none(h, t.Context())
			must.NoError(t, err)
			must.SliceEmpty(t, infos)
			text, err := os.ReadFile(h.proofs.file(s.ID))
			must.NoError(t, err)
			must.NoError(t, os.WriteFile(h.proofs.file(s.ID), []byte("{"), 0o600))
			_, err = list(h, t.Context())
			must.ErrorContains(t, err, id)
			must.ErrorContains(t, err, "JSON") // the reason

			// A file that is left does not make a VM, whatever is in it.
			f.lock.Lock()
			f.gone(lost)
			f.lock.Unlock()
			for _, content := range [][]byte{[]byte("{"), text} {
				must.NoError(t, os.WriteFile(h.proofs.file(s.ID), content, 0o600))
				infos, err = list(h, t.Context())
				must.NoError(t, err)
				must.SliceEmpty(t, infos)
			}

			f.stop()
			_, err = list(h, t.Context())
			must.Error(t, err)
		})
	}
}

// TestNoSpace_GoesOn: the guest goes on by itself when there is space, and not
// before. One that somebody else paused is left alone.
func TestNoSpace_GoesOn(t *testing.T) {
	f, h, _ := testHypervisor(t)
	pause := func(reason golibvirt.DomainPausedReason) func(d *fakeDomain) {
		return func(d *fakeDomain) { d.state, d.reason = golibvirt.DomainPaused, int32(reason) }
	}
	phase := func(id virt.VMID) virt.Phase {
		state, err := h.State(t.Context(), id)
		must.NoError(t, err)
		return state.Phase
	}
	full, id := startVM(t, h)
	paused, pausedID := startVM(t, h)
	f.on(id, pause(golibvirt.DomainPausedIoerror))
	f.on(pausedID, pause(golibvirt.DomainPausedUser))
	must.Eq(t, virt.PhaseNoSpace, phase(full.ID))
	must.Eq(t, virt.PhasePaused, phase(paused.ID))

	waitFor(t, func() bool { return len(f.got(proc(callXML))) > 3 })
	must.SliceEmpty(t, f.got(proc(callResume)))
	f.on(id, func(*fakeDomain) { f.free = enoughSpace })
	waitFor(t, func() bool { return phase(full.ID) == virt.PhaseRunning })
	must.Eq(t, virt.PhasePaused, phase(paused.ID))

	// The wait ends with the VM, and a new one begins with the next event.
	waitFor(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.waiting) == 0
	})
	events, err := h.Events(t.Context())
	must.NoError(t, err)
	f.on(id, func(d *fakeDomain) {
		pause(golibvirt.DomainPausedIoerror)(d)
		f.emitFor(d.dom, int32(golibvirt.DomainEventSuspended), int32(golibvirt.DomainEventSuspendedIoerror))
	})
	must.Eq(t, virt.PhaseNoSpace, (<-events).State.Phase)
	must.Eq(t, virt.PhaseRunning, (<-events).State.Phase)

	// It also ends if the VM was turned off.
	f.on(id, func(d *fakeDomain) { f.free = 0; pause(golibvirt.DomainPausedIoerror)(d) })
	must.Eq(t, virt.PhaseNoSpace, phase(full.ID))
	must.NoError(t, h.PowerOff(t.Context(), full.ID))
	waitFor(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.waiting) == 0
	})
}

// TestNoSpace_Again: the guest stands still again just when the wait for the last
// time ends.
func TestNoSpace_Again(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	var first atomic.Bool
	real := f.daemon.host
	f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
		out, e := real(proc, args)
		if proc == callState && first.CompareAndSwap(false, true) {
			f.on(id, func(d *fakeDomain) {
				d.state, d.reason = golibvirt.DomainPaused, int32(golibvirt.DomainPausedIoerror)
				f.free = enoughSpace
			})
			h.mu.Lock()
			h.awaitSpace(s.ID)
			h.mu.Unlock()
		}
		return out, e
	}
	h.mu.Lock()
	h.awaitSpace(s.ID)
	h.mu.Unlock()
	waitFor(t, func() bool { return len(f.got(proc(callResume))) == 1 })
}

// TestNoSpace_WhichDisks: only those that the guest writes count.
func TestNoSpace_WhichDisks(t *testing.T) {
	_, h, _ := testHypervisor(t)
	free := map[string]uint64{"/pool/disks/web/root.qcow2": enoughSpace, "/pool/disks/web/data.raw": enoughSpace}
	h.free = func(path string) (uint64, error) { return free[path], nil }
	must.True(t, h.haveSpace(mustXML(t, goldenSpec())))
	free["/pool/disks/web/data.raw"]--
	must.False(t, h.haveSpace(mustXML(t, goldenSpec())))
	must.False(t, h.haveSpace("<domain"))
}

func TestDefine_ChecksTheBase(t *testing.T) {
	_, h, _ := testHypervisor(t)
	s := testSpec(t)
	dir := t.TempDir()
	disk, base := filepath.Join(dir, "disk.qcow2"), filepath.Join(dir, "base.qcow2")
	write := func(names string) {
		head := make([]byte, 600)
		copy(head, qcow2Magic)
		binary.BigEndian.PutUint32(head[4:], 3)
		if names != "" {
			binary.BigEndian.PutUint64(head[8:], 200)
			binary.BigEndian.PutUint32(head[16:], uint32(len(names)))
			copy(head[200:], names)
		}
		must.NoError(t, writeFile(disk, string(head)))
	}
	for _, tc := range []struct{ names, base, exp string }{
		{"", "", ""},
		{base, base, ""},
		{"base.qcow2", base, ""},
		{base, "", "another base"},
		{"", base, "another base"},
		{"/etc/shadow", base, "another base"},
	} {
		write(tc.names)
		s.Disks[0] = virt.Disk{Name: "root", Path: disk, Format: formatQcow2, Base: tc.base}
		if err := h.Define(t.Context(), s); tc.exp == "" {
			must.NoError(t, err)
		} else {
			must.ErrorContains(t, err, tc.exp)
		}
	}
}

// TestDefine_KeepsTheOldOne: libvirt refuses the new definition, and the end of
// the VM is still known.
func TestDefine_KeepsTheOldOne(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, _ := startVM(t, h)
	must.NoError(t, h.Shutdown(t.Context(), s.ID))
	mustEnd(t, h, s.ID, virt.ReasonShutdown)
	f.set(func() {
		f.refuse = func(r request) *golibvirt.Error {
			if r.proc == callDefine {
				return errInternal
			}
			return nil
		}
	})
	must.Error(t, h.Define(t.Context(), s))
	mustEnd(t, h, s.ID, virt.ReasonShutdown)
	unseen := testSpec(t)
	must.Error(t, h.Define(t.Context(), unseen))
	_, err := h.State(t.Context(), unseen.ID)
	must.ErrorIs(t, err, virt.ErrNotFound)
}

// The same while VMs that hang keep all places for power offs: the VM that runs without a
// definition is not forgotten.
func TestRemove_StartWasFasterNoPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h, _ := testHypervisor(t)
		s := testSpec(t)
		must.NoError(t, h.Define(t.Context(), s))
		ids := hangVMs(t, f, h, 3*maxPowerOff)
		real, first := f.daemon.host, true
		f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
			if proc == callUndefine && first {
				first = false
				f.on(string(s.ID), f.run)
			}
			return real(proc, args)
		}
		for _, id := range ids {
			go func() { _ = h.PowerOff(t.Context(), id) }()
		}
		synctest.Wait()
		must.Error(t, h.Remove(t.Context(), s.ID))
		mustRun(t, h, s.ID)
		time.Sleep(time.Minute)
		must.ErrorIs(t, h.Remove(t.Context(), s.ID), errRuns)
		must.NoError(t, h.PowerOff(t.Context(), s.ID))
		must.NoError(t, h.Remove(t.Context(), s.ID))
		must.False(t, f.alive(string(s.ID)))
	})
}

// TestLateCall_MissesTheNextVM: a call for a guest goes on when its caller has
// left. The next VM with the same ID starts before the call finds its domain.
func TestLateCall_MissesTheNextVM(t *testing.T) {
	for name, call := range map[string]func(*Hypervisor, context.Context, virt.VMID) error{
		"shutdown": (*Hypervisor).Shutdown,
		"agent":    (*Hypervisor).ShutdownGuest,
		"cores": func(h *Hypervisor, ctx context.Context, id virt.VMID) error {
			return h.SetCPUs(ctx, id, virt.CPU{Weight: 777})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s := testSpec(t)
			s.GuestAgent = true
			start := func() {
				must.NoError(t, h.Define(t.Context(), s))
				must.NoError(t, h.Start(t.Context(), s.ID))
			}
			start()

			var held atomic.Bool
			release := f.hang(func(r request) bool {
				return (r.proc == callLookup || r.proc == callLookupUUID) && held.CompareAndSwap(false, true)
			})
			defer release()
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error)
			go func() { result <- call(h, ctx, s.ID) }()
			waitFor(t, held.Load)
			cancel()
			must.ErrorIs(t, <-result, context.Canceled)

			must.NoError(t, h.PowerOff(t.Context(), s.ID))
			must.NoError(t, h.Remove(t.Context(), s.ID))
			start()
			release()
			waitFor(t, func() bool {
				h.pool.mu.Lock()
				defer h.pool.mu.Unlock()
				return len(h.pool.guests) == 0 // the late call has ended
			})
			for _, number := range []uint32{callShutdown, callAgent, callScheduler} {
				must.SliceEmpty(t, f.got(proc(number)))
			}
			must.True(t, f.alive(string(s.ID)))
		})
	}
}

func TestConsole(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	_, err := h.OpenConsole(t.Context(), s.ID)
	must.Error(t, err, must.Sprint("nobody listens"))
	l, err := net.Listen("unix", h.proofs.console(s.ID))
	must.NoError(t, err)
	defer l.Close()
	f.stop() // it works without libvirt too
	c, err := h.OpenConsole(t.Context(), s.ID)
	must.NoError(t, err)
	must.NoError(t, c.Close())
	f.start()

	f.on(id, func(d *fakeDomain) { f.end(d, 0, 0) })
	waitFor(t, func() bool {
		_, err = h.OpenConsole(t.Context(), s.ID)
		return strings.Contains(err.Error(), errNoRun.Error())
	})
}

func TestUsage(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, _ := startVM(t, h)
	u, err := h.Usage(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, &virt.Usage{CPUTime: 1500 * time.Microsecond, HostBytes: 4096, GuestUsedBytes: 70 << 10, GuestTotalBytes: 100 << 10}, u)
	f.stop()
	u, err = h.Usage(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, &virt.Usage{CPUTime: 1500 * time.Microsecond, HostBytes: 4096}, u)
}

func TestSetCPUs(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	check := func(cpu virt.CPU, weight uint64, pins map[int][]byte) {
		t.Helper()
		must.NoError(t, h.SetCPUs(t.Context(), s.ID, cpu))
		f.on(id, func(d *fakeDomain) {
			must.Eq(t, weight, d.weight)
			must.Eq(t, uint32(golibvirt.DomainAffectLive|golibvirt.DomainAffectConfig), d.flags)
			must.Eq(t, pins, d.pins)
		})
	}
	check(virt.CPU{Weight: 7, Dedicated: []int{9, 2}, Shared: []int{0, 1}}, 7, map[int][]byte{-1: {3, 0}, 0: {0, 2}, 1: {4, 0}})
	check(virt.CPU{Weight: 10000}, 10000, map[int][]byte{-1: {15, 0}, 0: {15, 0}, 1: {15, 0}})
	check(virt.CPU{Weight: 1}, 2, map[int][]byte{-1: {15, 0}, 0: {15, 0}, 1: {15, 0}})
	must.ErrorContains(t, h.SetCPUs(t.Context(), s.ID, virt.CPU{Weight: 1, Dedicated: []int{1}}), "cores of its own")
	must.ErrorContains(t, h.SetCPUs(t.Context(), s.ID, virt.CPU{Weight: 1, Shared: []int{400}}), "no core 400")
}

func TestAgent_Shutdown(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s := testSpec(t)
	s.GuestAgent = true
	must.NoError(t, h.Define(t.Context(), s))
	must.NoError(t, h.Start(t.Context(), s.ID))
	must.NoError(t, h.ShutdownGuest(t.Context(), s.ID))
	mustEnd(t, h, s.ID, virt.ReasonShutdown)

	// The guest can be gone before libvirt has read the answer. That is another error, and
	// libvirt also has it for a command that the agent refused.
	real := f.daemon.host
	noAnswer := &golibvirt.Error{Code: uint32(golibvirt.ErrAgentCommandTimeout), Message: "no answer"}
	for name, tc := range map[string]struct {
		answer            *golibvirt.Error
		isGone, isRefused bool
	}{
		"gone":             {errInternal, true, false},
		"refused":          {errInternal, false, true},
		"still shuts down": {noAnswer, false, false},
	} {
		s := testSpec(t)
		s.GuestAgent = true
		must.NoError(t, h.Define(t.Context(), s))
		must.NoError(t, h.Start(t.Context(), s.ID))
		f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
			if proc != callAgent || !strings.Contains(string(args), "guest-shutdown") {
				return real(proc, args)
			}
			if tc.isGone {
				real(proc, args)
			}
			return nil, tc.answer
		}
		err := h.ShutdownGuest(t.Context(), s.ID)
		must.Eq(t, tc.isRefused, err != nil, must.Sprint(name, err))
	}

	// Without an agent it is an error, so the caller takes another way.
	silent, _ := startVM(t, h)
	must.Error(t, h.PingGuest(t.Context(), silent.ID))
	must.Error(t, h.ShutdownGuest(t.Context(), silent.ID))
}

func TestStart_MakesThePartition(t *testing.T) {
	f, h, _ := testHypervisor(t)
	group := filepath.Join(f.root, "/sys/fs/cgroup/norcavm.partition")
	startVM(t, h)
	_, err := os.Stat(group)
	must.ErrorIs(t, err, os.ErrNotExist, must.Sprint("systemd makes it"))
	f.remove("/run/systemd")
	startVM(t, h)
	startVM(t, h)
	_, err = os.Stat(group)
	must.NoError(t, err)
}

// TestQEMU_CannotBeRead: only a process that is not there has ended. While the host
// cannot say it, nobody knows, and no second QEMU may start.
func TestQEMU_CannotBeRead(t *testing.T) {
	for name, tc := range map[string]struct {
		file  func(id string, pid int) string
		other bool // the number that was written down belongs to another process
	}{
		"process":       {func(_ string, pid int) string { return fmt.Sprintf("/proc/%d/stat", pid) }, false},
		"number":        {func(id string, _ int) string { return "/run/libvirt/qemu/" + id + ".pid" }, true},
		"command line":  {func(_ string, pid int) string { return fmt.Sprintf("/proc/%d/cmdline", pid) }, true},
		"other process": {func(_ string, pid int) string { return fmt.Sprintf("/proc/%d/stat", pid) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			if tc.other {
				must.NoError(t, h.change(s.ID, func(p *proof) { p.PIDStart++ }))
			}
			back := f.unreadable(tc.file(id, f.pidOf(id)))
			state, err := h.State(t.Context(), s.ID)
			must.NoError(t, err)
			must.Eq(t, virt.PhaseRunning, state.Phase, must.Sprint("libvirt says it"))

			unknown := func(why string) {
				t.Helper()
				state, err := h.State(t.Context(), s.ID)
				must.Error(t, err, must.Sprint(why))
				must.False(t, errors.Is(err, virt.ErrNotFound), must.Sprint(why))
				must.Eq(t, virt.State{}, state, must.Sprint(why))
			}
			f.on(id, func(d *fakeDomain) { d.state = golibvirt.DomainShutoff })
			unknown("libvirt says off")
			must.ErrorContains(t, h.Start(t.Context(), s.ID), "cannot be read")
			must.ErrorContains(t, h.Define(t.Context(), s), "cannot be read")
			infos, err := h.List(t.Context())
			must.NoError(t, err)
			must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner}}, infos)
			others, err := f.otherNode(t).ListOthers(t.Context())
			must.NoError(t, err)
			must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner}}, others)
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			must.ErrorContains(t, h.Remove(ctx, s.ID), "cannot be read")

			f.stop()
			unknown("libvirt is away")
			f.start()
			// Remove took the definition away.
			waitFor(t, func() bool { infos, err := h.List(t.Context()); return err == nil && len(infos) == 1 })
			unknown("libvirt does not know it")

			back()
			f.stop()
			state, err = h.State(t.Context(), s.ID)
			must.Error(t, err)
			must.Eq(t, virt.State{}, state)
			f.remove(fmt.Sprintf("/proc/%d", f.lastPID))
			mustEnd(t, h, s.ID, virt.ReasonUnknown)
		})
	}
}

// TestQEMU_CannotBeReadAndNoNumber: libvirt has no file about the QEMU any more. What the
// agent wrote down is enough to know that nothing is known.
func TestQEMU_CannotBeReadAndNoNumber(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.remove("/run/libvirt/qemu/" + id + ".pid")
	f.unreadable(fmt.Sprintf("/proc/%d/stat", f.pidOf(id)))
	f.stop()
	state, err := h.State(t.Context(), s.ID)
	must.Error(t, err)
	must.Eq(t, virt.State{}, state)
}

// otherNode returns the driver of another node ID on the same host.
func (f *fakeHost) otherNode(t *testing.T) *Hypervisor {
	h := f.hypervisor(testRunDir(t))
	h.nodeID = "node-2"
	return h
}

// TestQEMU_FirstThreadEnded: the kernel shows a process as a zombie when its first
// thread is gone, and the others may still write.
func TestQEMU_FirstThreadEnded(t *testing.T) {
	f, h, runDir := testHypervisor(t)
	s, id := startVM(t, h)
	pid := f.pidOf(id)
	f.write(fmt.Sprintf("/proc/%d/stat", pid), strings.Replace(stat(pid, "S", uint64(pid)*10), ") S", ") Z", 1))
	f.write(fmt.Sprintf("/proc/%d/cmdline", pid), "")
	f.on(id, func(d *fakeDomain) { d.state = golibvirt.DomainShutoff })
	state, err := h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.State{}, state)
	must.ErrorIs(t, h.Start(t.Context(), s.ID), errQEMULeft)

	must.NoError(t, os.RemoveAll(runDir))
	must.ErrorContains(t, h.Start(t.Context(), s.ID), "cannot be read", must.Sprint("such a process has no command line"))
	f.write(fmt.Sprintf("/proc/%d/stat", pid), stat(pid, "Z", uint64(pid)*10))
	must.NoError(t, h.Start(t.Context(), s.ID))
}

// TestStart_FailedAndLeft: libvirt says that a start failed, and its QEMU lives.
func TestStart_FailedAndLeft(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s := testSpec(t)
	must.NoError(t, h.Define(t.Context(), s))
	real := f.daemon.host
	f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
		if proc != callCreate {
			return real(proc, args)
		}
		f.on(string(s.ID), func(d *fakeDomain) { f.run(d); d.state = golibvirt.DomainShutoff })
		return nil, errInternal
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := h.Start(ctx, s.ID)
	must.ErrorIs(t, err, errQEMULeft)
	must.ErrorContains(t, err, errInternal.Message)
}

// TestQEMU_Left: all calls that wait for the end of QEMU keep to their context, and
// say what an operator can do.
func TestQEMU_Left(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	pid := f.pidOf(id)
	calls := map[string]func(context.Context, virt.VMID) error{"PowerOff": h.PowerOff, "Remove": h.Remove}
	try := func() {
		t.Helper()
		for name, call := range calls {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			err := call(ctx, s.ID)
			must.ErrorIs(t, err, context.DeadlineExceeded, must.Sprint(name))
			must.ErrorIs(t, err, errQEMULeft, must.Sprint(name))
			must.ErrorContains(t, err, fmt.Sprintf("end the process %d by hand", pid), must.Sprint(name))
			cancel()
		}
	}
	f.on(id, func(d *fakeDomain) { d.state = golibvirt.DomainShutoff })
	try()
	f.on(id, func(*fakeDomain) { delete(f.domains, id) })
	try()

	f.remove(fmt.Sprintf("/proc/%d", pid))
	must.NoError(t, h.PowerOff(t.Context(), s.ID))
	must.NoError(t, h.Remove(t.Context(), s.ID))
}

// TestList_AllLost: libvirt lost a VM that lives, and the agent its directory. The
// list must not be shorter without a word.
func TestList_AllLost(t *testing.T) {
	f, h, runDir := testHypervisor(t)
	s, id := startVM(t, h)
	pid := f.pidOf(id)
	f.on(id, func(*fakeDomain) { delete(f.domains, id) })
	back := f.unreadable("/run/libvirt/qemu/" + id + ".pid")
	f.remove("/run/libvirt/qemu/" + id + ".pid")
	infos, err := h.List(t.Context())
	must.NoError(t, err)
	must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner}}, infos, must.Sprint("the agent knows its number"))
	must.NoError(t, os.Mkdir(filepath.Join(f.root, "/run/libvirt/qemu/"+id+".pid"), 0o755))
	back()
	must.NoError(t, os.RemoveAll(runDir))
	f.write("/run/libvirt/qemu/driver.pid", "1")
	f.write("/run/libvirt/qemu/web.pid", "77")
	f.write("/proc/77/stat", stat(77, "S", 1))
	f.write("/proc/77/cmdline", "qemu\x00guest=web,debug-threads=on\x00")
	f.write("/run/libvirt/qemu/norca-x.xml", "")
	lists := map[string]func(context.Context) ([]virt.Info, error){"List": h.List, "ListOthers": h.ListOthers}
	for name, list := range lists {
		_, err := list(t.Context())
		must.ErrorContains(t, err, "cannot be read to whom "+id+" belongs", must.Sprint(name))
		must.ErrorContains(t, err, fmt.Sprintf("end the process %d by hand", pid), must.Sprint(name))
	}
	back = f.unreadable(fmt.Sprintf("/proc/%d/stat", pid))
	for name, list := range lists {
		_, err := list(t.Context())
		must.ErrorContains(t, err, id, must.Sprint(name))
	}
	back()
	f.remove(fmt.Sprintf("/proc/%d", pid)) // the file with the number is an old one
	for name, list := range lists {
		infos, err := list(t.Context())
		must.NoError(t, err, must.Sprint(name))
		must.SliceEmpty(t, infos, must.Sprint(name))
	}

	if runtime.GOOS == "windows" {
		return // the next error means "there is none" there
	}
	back = f.unreadable("/run/libvirt/qemu")
	must.NoError(t, os.Remove(filepath.Join(f.root, "/run/libvirt/qemu")))
	must.NoError(t, writeFile(filepath.Join(f.root, "/run/libvirt/qemu"), "no directory"))
	for name, list := range lists {
		_, err := list(t.Context())
		must.Error(t, err, must.Sprint(name))
	}
	back()
}

// TestList_BadPIDFile: a file without a number, or with one that belongs to something
// else now, is no reason to have no list.
func TestList_BadPIDFile(t *testing.T) {
	const old = "/run/libvirt/qemu/norca-old-vm.pid"
	for name, text := range map[string]string{"empty": "", "no number": "x", "thread of the kernel": "55"} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			f.write("/proc/55/stat", stat(55, "S", 5))
			f.write("/proc/55/comm", "kworker/0:1\n")
			f.write("/proc/55/cmdline", "")
			f.write("/proc/self/x", "")
			f.write(old, text)
			for range 2 {
				infos, err := h.List(t.Context())
				must.NoError(t, err)
				must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner, State: virt.State{Phase: virt.PhaseRunning}}}, infos)
				others, err := h.ListOthers(t.Context())
				must.NoError(t, err)
				must.SliceEmpty(t, others)
				// The next time it is the file of the VM itself.
				f.write("/run/libvirt/qemu/"+id+".pid", text)
				must.NoError(t, h.change(s.ID, func(p *proof) { p.PIDStart++ }))
			}
		})
	}
}

// TestState_NoPIDFile: libvirt says that a VM runs, and there is nothing with the number
// of its QEMU. It would be unknown for ever if nobody looked for it.
func TestState_NoPIDFile(t *testing.T) {
	for name, change := range map[string]func(*Hypervisor, virt.VMID) error{
		"nothing written": func(h *Hypervisor, id virt.VMID) error { return h.proofs.remove(id) },
		"another number":  func(h *Hypervisor, id virt.VMID) error { return h.change(id, func(p *proof) { p.PID += 5000 }) },
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			must.NoError(t, change(h, s.ID))
			f.remove("/run/libvirt/qemu/" + id + ".pid")
			for range 2 {
				state, err := h.State(t.Context(), s.ID)
				must.NoError(t, err)
				must.Eq(t, virt.State{Phase: virt.PhaseRunning}, state)
			}
			p, err := h.proofs.load(s.ID)
			must.NoError(t, err)
			if p != nil {
				must.Eq(t, f.pidOf(id), p.PID)
				must.Eq(t, uint64(p.PID)*10, p.PIDStart)
				return
			}
			back := f.unreadable(fmt.Sprintf("/proc/%d/cmdline", f.pidOf(id)))
			state, err := h.State(t.Context(), s.ID)
			must.ErrorContains(t, err, id)
			must.Eq(t, virt.State{}, state)
			back()
		})
	}
}

// foreign makes a domain that somebody else calls like a VM of Norca.
func (f *fakeHost) foreign(d *fakeDomain) {
	d.meta, d.text = "", "foreign"
	d.dom.UUID[0]++
}

// TestForeignDomain: Norca neither changes nor ends a domain that it did not make.
func TestForeignDomain(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.on(id, f.foreign)
	for name, call := range map[string]func() error{
		"PowerOff": func() error { return h.PowerOff(t.Context(), s.ID) },
		"Remove":   func() error { return h.Remove(t.Context(), s.ID) },
		"Define":   func() error { return h.Define(t.Context(), s) },
		"Start":    func() error { return h.Start(t.Context(), s.ID) },
	} {
		must.ErrorIs(t, call(), errForeign, must.Sprint(name))
		must.ErrorContains(t, call(), "turn it off and remove it", must.Sprint(name))
	}
	f.on(id, func(d *fakeDomain) {
		must.Eq(t, "foreign", d.text)
		must.Positive(t, d.pid)
	})
	infos, err := h.List(t.Context())
	must.NoError(t, err)
	must.SliceEmpty(t, infos)

	// It is off, and nothing about it was ever written down.
	f.on(id, func(d *fakeDomain) { f.end(d, golibvirt.DomainShutoffShutdown, 0) })
	must.NoError(t, h.proofs.remove(s.ID))
	must.ErrorIs(t, h.Remove(t.Context(), s.ID), errForeign)
	must.ErrorIs(t, h.Define(t.Context(), s), errForeign)
	must.ErrorIs(t, h.Start(t.Context(), s.ID), errForeign)
	f.on(id, func(d *fakeDomain) { must.Eq(t, "foreign", d.text) })
}

// Somebody makes a domain with the same name after the driver asked if the VM runs.
func TestForeignDomain_Meanwhile(t *testing.T) {
	for name, runs := range map[string]bool{"PowerOff": true, "Remove": false} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			call := h.PowerOff
			if !runs {
				must.NoError(t, h.PowerOff(t.Context(), s.ID))
				call = h.Remove
			}
			real, asked := f.daemon.host, 0
			f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
				if proc == callLookup {
					if asked++; asked == 2 {
						f.on(id, f.foreign)
					}
				}
				return real(proc, args)
			}
			must.ErrorIs(t, call(t.Context(), s.ID), errForeign)
			f.on(id, func(d *fakeDomain) {
				must.Eq(t, "foreign", d.text)
				must.Eq(t, runs, d.pid > 0)
			})
		})
	}
}

// TestForeignDomain_LostElement: somebody edited the definition of a VM of Norca. It
// is still that VM.
func TestForeignDomain_LostElement(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	f.on(id, func(d *fakeDomain) { d.meta = "" })
	must.NoError(t, h.PowerOff(t.Context(), s.ID))
	must.NoError(t, h.Remove(t.Context(), s.ID))
}

// TestEvents_OtherNode: a guest of another node ID stands still. Its own client may
// be there, so nobody else lets it go on.
func TestEvents_OtherNode(t *testing.T) {
	f, h, _ := testHypervisor(t)
	events, err := h.Events(t.Context())
	must.NoError(t, err)
	s := testSpec(t)
	s.Owner.NodeID = "node-2"
	must.NoError(t, h.Define(t.Context(), s))
	must.NoError(t, h.Start(t.Context(), s.ID))
	must.Eq(t, virt.PhaseRunning, (<-events).State.Phase)
	f.on(string(s.ID), func(d *fakeDomain) {
		f.free = enoughSpace
		d.state, d.reason = golibvirt.DomainPaused, int32(golibvirt.DomainPausedIoerror)
		f.emitFor(d.dom, int32(golibvirt.DomainEventSuspended), int32(golibvirt.DomainEventSuspendedIoerror))
	})
	must.Eq(t, virt.PhaseNoSpace, (<-events).State.Phase)
	waitFor(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.waiting) == 0
	})
	must.SliceEmpty(t, f.got(proc(callResume)))
}

// TestRunning: also without libvirt, and when the directory of the agent is lost.
func TestRunning(t *testing.T) {
	f, h, runDir := testHypervisor(t)
	first, _ := startVM(t, h)
	second, secondID := startVM(t, h)
	defined := testSpec(t)
	must.NoError(t, h.Define(t.Context(), defined))
	f.stop()
	both := []virt.VMID{first.ID, second.ID}
	slices.Sort(both)
	ids, err := running(h.sys, proofs{runDir})
	must.NoError(t, err)
	must.Eq(t, both, ids)
	ids, err = running(h.sys, proofs{filepath.Join(runDir, "none")})
	must.NoError(t, err)
	must.Eq(t, both, ids)

	f.on(secondID, func(d *fakeDomain) { f.gone(d) })
	ids, err = running(h.sys, proofs{runDir})
	must.NoError(t, err)
	must.Eq(t, []virt.VMID{first.ID}, ids)

	// Only the agent knows its QEMU.
	f.remove("/run/libvirt/qemu/" + string(first.ID) + ".pid")
	ids, err = running(h.sys, proofs{runDir})
	must.NoError(t, err)
	must.Eq(t, []virt.VMID{first.ID}, ids)

	// It can still be there.
	defer f.unreadable(fmt.Sprintf("/proc/%d/stat", f.pidOf(string(first.ID))))()
	ids, err = running(h.sys, proofs{runDir})
	must.NoError(t, err)
	must.Eq(t, []virt.VMID{first.ID}, ids)

	ids, err = running(system{root: t.TempDir()}, proofs{filepath.Join(t.TempDir(), "none")})
	must.NoError(t, err)
	must.SliceEmpty(t, ids)
}

// whileLooking lets do run once, while the driver looks why a VM ended.
func whileLooking(h *Hypervisor, do func()) {
	h.cluesLimit = time.Minute // do can be slow on a busy computer
	var once atomic.Bool
	read := h.kernelLog
	h.kernelLog = func(each func(string)) error {
		if !once.Swap(true) {
			do()
		}
		return read(each)
	}
}

func crash(f *fakeHost, id string) {
	f.on(id, func(d *fakeDomain) { f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed) })
}

// The logs are on a disk that can hang. The other VMs have to go on.
func TestReason_LogHangs(t *testing.T) {
	f, h, _ := testHypervisor(t)
	h.cluesLimit = 300 * time.Millisecond
	first, firstID := startVM(t, h)
	other, otherID := startVM(t, h)
	var uuid string
	f.on(firstID, func(d *fakeDomain) { uuid = uuidOf(d.dom) })
	goOn := make(chan struct{})
	var reads atomic.Int32
	read := h.kernelLog
	h.kernelLog = func(each func(string)) error {
		reads.Add(1)
		<-goOn
		return read(each)
	}
	crash(f, firstID)
	// Nobody guesses why it ended.
	state, err := h.State(t.Context(), first.ID)
	must.ErrorIs(t, err, errSlowClues)
	must.Eq(t, virt.State{}, state)

	others := make(chan error, 1)
	go func() {
		state, err := h.State(context.Background(), other.ID)
		if err == nil && state.Phase != virt.PhaseRunning {
			err = fmt.Errorf("the state is %v", state)
		}
		infos, listErr := h.List(context.Background())
		for _, info := range infos {
			if exp := map[virt.VMID]virt.Phase{other.ID: virt.PhaseRunning}[info.ID]; info.State != (virt.State{Phase: exp}) {
				err = errors.Join(err, fmt.Errorf("in the list the state of %s is %v", info.ID, info.State))
			}
		}
		if state := h.stopped(t.Context(), first.ID, uuid, golibvirt.DomainEventStoppedShutdown); state != (virt.State{}) {
			err = errors.Join(err, fmt.Errorf("the event says %v", state))
		}
		others <- errors.Join(err, listErr, h.PowerOff(context.Background(), other.ID), h.Remove(context.Background(), other.ID),
			h.Define(context.Background(), other), h.Start(context.Background(), other.ID))
	}()
	select {
	case err := <-others:
		must.NoError(t, err)
		must.True(t, f.alive(otherID))
	case <-time.After(20 * time.Second):
		t.Error("another VM waits for the log")
	}
	must.Eq(t, 1, reads.Load(), must.Sprint("each question reads the files once more"))
	p, err := h.proofs.load(first.ID)
	must.NoError(t, err)
	must.False(t, p.Ended)

	// What a slow file says counts for the next question.
	close(goOn)
	waitFor(t, func() bool { _, err := h.State(t.Context(), first.ID); return err == nil })
	mustEnd(t, h, first.ID, virt.ReasonCrashed)
	must.Eq(t, 1, reads.Load())
}

// hangLogs starts VMs, makes their logs hang, and ends them.
func hangLogs(t *testing.T, f *fakeHost, h *Hypervisor, n int) (goOn func()) {
	wait := make(chan struct{})
	h.kernelLog = func(func(string)) error { <-wait; return nil }
	for range n {
		_, id := startVM(t, h)
		crash(f, id)
	}
	return func() { close(wait) }
}

// The logs of all VMs hang together, and nobody waits for one after the other.
func TestList_LogsHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h, _ := testHypervisor(t)
		healthy, _ := startVM(t, h)
		goOn := hangLogs(t, f, h, 8)
		// After the first time nobody waits at all.
		for _, exp := range []time.Duration{cluesLimit, 0} {
			start := time.Now()
			infos, err := h.List(t.Context())
			must.NoError(t, err)
			must.Eq(t, exp, time.Since(start))
			must.SliceLen(t, 9, infos)
			for _, info := range infos {
				state := virt.State{}
				if info.ID == healthy.ID {
					state.Phase = virt.PhaseRunning
				}
				must.Eq(t, state, info.State)
			}
		}
		// It hangs for a VM that ended later too.
		_, id := startVM(t, h)
		crash(f, id)
		start := time.Now()
		_, err := h.List(t.Context())
		must.NoError(t, err)
		must.Zero(t, time.Since(start))

		// The logs answer again, also for one that ends now.
		goOn()
		synctest.Wait()
		_, id = startVM(t, h)
		crash(f, id)
		infos, err := h.List(t.Context())
		must.NoError(t, err)
		must.SliceLen(t, 11, infos)
		for _, info := range infos {
			if info.ID != healthy.ID {
				must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonCrashed}, info.State)
			}
		}
	})
}

func TestReason_CallerLeaves(t *testing.T) {
	for name, ask := range map[string]func(context.Context, *Hypervisor, virt.VMID) error{
		"list":  func(ctx context.Context, h *Hypervisor, _ virt.VMID) error { _, err := h.List(ctx); return err },
		"state": func(ctx context.Context, h *Hypervisor, id virt.VMID) error { _, err := h.State(ctx, id); return err },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, h, _ := testHypervisor(t)
				defer hangLogs(t, f, h, 1)()
				s, id := startVM(t, h)
				crash(f, id)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				start := time.Now()
				must.ErrorIs(t, ask(ctx, h, s.ID), context.DeadlineExceeded)
				must.Eq(t, time.Second, time.Since(start))
			})
		})
	}
}

func TestEvents_LogsHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h, _ := testHypervisor(t)
		healthy, id := startVM(t, h)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events, err := h.Events(ctx)
		must.NoError(t, err)
		start := time.Now()
		defer hangLogs(t, f, h, 8)()
		f.on(id, func(d *fakeDomain) { f.emitFor(d.dom, int32(golibvirt.DomainEventSuspended), 0) })
		ended := 0
		for e := range events {
			if e.ID == healthy.ID {
				must.Eq(t, virt.PhasePaused, e.State.Phase)
				break
			}
			if e.State.Phase != virt.PhaseRunning {
				must.Eq(t, virt.State{}, e.State)
				ended++
			}
		}
		must.Eq(t, 8, ended)
		must.Eq(t, cluesLimit, time.Since(start))
	})
}

// Nobody waits for the logs after the reader of the events has left.
func TestEvents_LogsHangAndReaderLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h, _ := testHypervisor(t)
		ctx, cancel := context.WithCancel(t.Context())
		events, err := h.Events(ctx)
		must.NoError(t, err)
		defer hangLogs(t, f, h, 1)()
		synctest.Wait()
		start := time.Now()
		cancel()
		for range events {
		}
		must.Zero(t, time.Since(start))
	})
}

// Without its place in the log a start could take the end of an earlier run for its own.
func TestStart_LogHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h, _ := testHypervisor(t)
		s, id := startVM(t, h)
		crash(f, id)
		mustEnd(t, h, s.ID, virt.ReasonCrashed)
		before, err := h.proofs.load(s.ID)
		must.NoError(t, err)

		goOn := make(chan struct{})
		looks := 0
		h.lastRun = func(id virt.VMID) (string, error) {
			if id == s.ID {
				looks++
				<-goOn
			}
			return h.sys.lastRun(id)
		}
		creates := len(f.got(proc(callCreate)))
		for range 2 {
			start := time.Now()
			must.ErrorIs(t, h.Start(t.Context(), s.ID), errSlowLog)
			must.Eq(t, cluesLimit, time.Since(start))
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		must.ErrorIs(t, h.Start(ctx, s.ID), context.DeadlineExceeded)
		must.Eq(t, time.Second, time.Since(start))
		synctest.Wait()
		must.Eq(t, 1, looks)
		must.Len(t, creates, f.got(proc(callCreate)))
		after, err := h.proofs.load(s.ID)
		must.NoError(t, err)
		must.Eq(t, before, after)
		mustEnd(t, h, s.ID, virt.ReasonCrashed)
		_, other := startVM(t, h)
		must.True(t, f.alive(other))

		// The first look began before the last start, so it is not used.
		close(goOn)
		must.NoError(t, h.Start(t.Context(), s.ID))
		must.Eq(t, 2, looks)
		must.True(t, f.alive(id))
		h.mu.Lock()
		defer h.mu.Unlock()
		must.MapEmpty(t, h.logLooks)
	})
}

func TestStart_LogUnread(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s := testSpec(t)
	must.NoError(t, h.Define(t.Context(), s))
	h.lastRun = func(virt.VMID) (string, error) { return "", os.ErrPermission }
	must.ErrorIs(t, h.Start(t.Context(), s.ID), os.ErrPermission)
	must.SliceEmpty(t, f.got(proc(callCreate)))
}

// libvirt refused the start, and the log hangs when it could say more.
func TestStart_FailsAndLogHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h, _ := testHypervisor(t)
		s := testSpec(t)
		must.NoError(t, h.Define(t.Context(), s))
		must.NoError(t, os.Remove(s.Disks[0].Path))
		goOn := make(chan struct{})
		defer close(goOn)
		h.lastRun = func(virt.VMID) (string, error) {
			if len(f.got(proc(callCreate))) > 0 {
				<-goOn
			}
			return "", nil
		}
		start := time.Now()
		err := h.Start(t.Context(), s.ID)
		must.ErrorContains(t, err, errInternal.Message)
		must.Eq(t, cluesLimit, time.Since(start))
		mustEnd(t, h, s.ID, virt.ReasonFailed)
	})
}

// The VM was started again while the files of its earlier run hang.
func TestReason_LogOfEarlierRunHangs(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	goOn := make(chan struct{})
	whileLooking(h, func() { <-goOn })
	h.cluesLimit = 100 * time.Millisecond
	f.on(id, func(d *fakeDomain) { f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown) })
	_, err := h.State(t.Context(), s.ID)
	must.ErrorIs(t, err, errSlowClues)
	must.NoError(t, h.Start(t.Context(), s.ID))
	f.on(id, func(d *fakeDomain) {
		f.appendLog(id, "x qemu-system-x86_64: terminating on signal 15 from pid 1 (/usr/lib/systemd/systemd)\n")
		f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
	})
	_, err = h.State(t.Context(), s.ID)
	must.ErrorIs(t, err, errSlowClues)
	close(goOn)
	waitFor(t, func() bool { _, err := h.State(t.Context(), s.ID); return err == nil })
	mustEnd(t, h, s.ID, virt.ReasonPowerOff)
}

// What was found out is about a run that is over, and the VM runs again.
func TestReason_StartedWhileLooking(t *testing.T) {
	for name, look := range map[string]func(t *testing.T, h *Hypervisor, s *virt.Spec, f *fakeHost){
		"state": func(t *testing.T, h *Hypervisor, s *virt.Spec, _ *fakeHost) {
			state, err := h.State(t.Context(), s.ID)
			must.NoError(t, err)
			must.Eq(t, virt.PhaseRunning, state.Phase)
		},
		"list": func(t *testing.T, h *Hypervisor, s *virt.Spec, _ *fakeHost) {
			infos, err := h.List(t.Context())
			must.NoError(t, err)
			must.Eq(t, []virt.Info{{ID: s.ID, Owner: s.Owner}}, infos)
		},
		"event": func(t *testing.T, h *Hypervisor, s *virt.Spec, f *fakeHost) {
			var uuid string
			f.on(string(s.ID), func(d *fakeDomain) { uuid = uuidOf(d.dom) })
			must.Eq(t, virt.State{}, h.stopped(t.Context(), s.ID, uuid, golibvirt.DomainEventStoppedShutdown))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s, id := startVM(t, h)
			whileLooking(h, func() { must.NoError(t, h.Start(t.Context(), s.ID)) })
			crash(f, id)
			look(t, h, s, f)
			must.True(t, f.alive(id))
			p, err := h.proofs.load(s.ID)
			must.NoError(t, err)
			must.False(t, p.Ended)
			state, err := h.State(t.Context(), s.ID)
			must.NoError(t, err)
			must.Eq(t, virt.State{Phase: virt.PhaseRunning}, state)

			// Its own end is found out from its own evidence.
			crash(f, id)
			mustEnd(t, h, s.ID, virt.ReasonCrashed)
		})
	}
}

// A start was asked for, and nobody knows yet what becomes of it.
func TestReason_StartingWhileLooking(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	whileLooking(h, func() {
		h.mu.Lock()
		h.starting[s.ID]++
		h.mu.Unlock()
	})
	crash(f, id)
	state, err := h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.State{}, state)
	p, err := h.proofs.load(s.ID)
	must.NoError(t, err)
	must.False(t, p.Ended)
}

// The first reason that was written down stays, for all who ask.
func TestReason_WrittenWhileLooking(t *testing.T) {
	f, h, _ := testHypervisor(t)
	s, id := startVM(t, h)
	powerOff := func(p *proof) { p.Ended, p.Reason = true, virt.ReasonPowerOff }
	whileLooking(h, func() { must.NoError(t, h.change(s.ID, powerOff)) })
	crash(f, id)
	mustEnd(t, h, s.ID, virt.ReasonPowerOff)
	mustEnd(t, h, s.ID, virt.ReasonPowerOff)

	s, id = startVM(t, h)
	whileLooking(h, func() { must.NoError(t, h.change(s.ID, powerOff)) })
	var uuid string
	f.on(id, func(d *fakeDomain) { uuid = uuidOf(d.dom) })
	crash(f, id)
	must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff},
		h.stopped(t.Context(), s.ID, uuid, golibvirt.DomainEventStoppedShutdown))

	// It is about another definition than the answer of libvirt.
	s, id = startVM(t, h)
	must.NoError(t, h.change(s.ID, func(p *proof) { p.UUID = "another" }))
	whileLooking(h, func() {
		must.NoError(t, h.change(s.ID, func(p *proof) { p.Ended, p.Reason = true, virt.ReasonShutdown }))
	})
	crash(f, id)
	mustEnd(t, h, s.ID, virt.ReasonCrashed)
}

// Nothing is written down about a run that is over.
func TestNote(t *testing.T) {
	_, h, _ := testHypervisor(t)
	const id = virt.VMID(idPrefix + "x")
	then := proof{UUID: "a", Boot: "boot", Started: true, PID: 7, PIDStart: 70, LogBefore: "x", Daemon: 5}
	with := func(change func(p *proof)) *proof {
		p := then
		change(&p)
		return &p
	}
	ended := func(p *proof) { p.Ended, p.Reason = true, virt.ReasonShutdown }
	for name, tc := range map[string]struct {
		then, now *proof
		same      bool
	}{
		"nothing new":              {&then, &then, true},
		"another daemon":           {&then, with(func(p *proof) { p.Daemon = 6 }), true},
		"it ended":                 {&then, with(ended), true},
		"another number":           {&then, with(func(p *proof) { p.PID = 8 }), false},
		"the number is used again": {&then, with(func(p *proof) { p.PIDStart = 71 }), false},
		"another definition":       {&then, with(func(p *proof) { p.UUID = "b" }), false},
		"another start":            {&then, with(func(p *proof) { p.LogBefore = "y" }), false},
		"started after its end":    {with(ended), &then, false},
		"removed":                  {&then, nil, false},
		"defined":                  {nil, &then, false},
		"never there":              {nil, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			must.NoError(t, h.proofs.remove(id))
			if tc.now != nil {
				must.NoError(t, h.proofs.store(id, tc.now))
			}
			must.Eq(t, tc.same, h.note(id, tc.then, func(now *proof) { now.Daemon = 9 }))
			p, err := h.proofs.load(id)
			must.NoError(t, err)
			if tc.now == nil {
				must.Nil(t, p)
				return
			}
			exp := *tc.now
			if tc.same {
				exp.Daemon = 9
			}
			must.Eq(t, exp, *p)
		})
	}
}

// Evidence is only for the run that it was read for.
func TestClues_OnlyOfThisRun(t *testing.T) {
	const id = virt.VMID(idPrefix + "x")
	first, second := &proof{UUID: "a", PID: 7, PIDStart: 70}, &proof{UUID: "a", PID: 7, PIDStart: 71}
	// begin leaves a look behind that hangs, and says that the kernel ended this run.
	begin := func(t *testing.T, limit time.Duration) (h *Hypervisor, goOn func()) {
		_, h, _ = testHypervisor(t)
		h.cluesLimit = limit
		wait := make(chan struct{})
		var once atomic.Bool
		h.kernelLog = func(each func(string)) error {
			if !once.Swap(true) {
				<-wait
				each("6,1,1,-;Out of memory: Killed process 7 (qemu-kvm)")
			}
			return nil
		}
		return h, func() { close(wait) }
	}

	t.Run("late", func(t *testing.T) {
		h, goOn := begin(t, 20*time.Millisecond)
		_, err := h.clues(t.Context(), id, first)
		must.ErrorIs(t, err, errSlowClues)
		// Who asks again does not wait again.
		h.cluesLimit = 10 * time.Second
		begin := time.Now()
		_, err = h.clues(t.Context(), id, first)
		must.ErrorIs(t, err, errSlowClues)
		must.Less(t, 5*time.Second, time.Since(begin))
		r := h.readings[id]
		goOn()
		<-r.done
		c, err := h.clues(t.Context(), id, first)
		must.NoError(t, err)
		must.True(t, c.forMemory)
		must.MapEmpty(t, h.readings)
	})
	t.Run("late and of another run", func(t *testing.T) {
		h, goOn := begin(t, 20*time.Millisecond)
		_, err := h.clues(t.Context(), id, first)
		must.ErrorIs(t, err, errSlowClues)
		r := h.readings[id]
		goOn()
		<-r.done
		h.cluesLimit = time.Hour
		c, err := h.clues(t.Context(), id, second)
		must.NoError(t, err)
		must.False(t, c.forMemory)
	})
	t.Run("without a record", func(t *testing.T) {
		_, h, _ := testHypervisor(t)
		old := &reading{done: make(chan struct{}), clues: clues{byHost: true}, late: true}
		close(old.done)
		h.readings[id] = old
		c, err := h.clues(t.Context(), id, nil)
		must.NoError(t, err)
		must.False(t, c.byHost)
	})
	t.Run("another run asks meanwhile", func(t *testing.T) {
		h, goOn := begin(t, time.Hour)
		one := make(chan clues, 1)
		go func() { c, _ := h.clues(t.Context(), id, first); one <- c }()
		waitFor(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.readings[id] != nil })
		two := make(chan error, 1)
		go func() { _, err := h.clues(t.Context(), id, second); two <- err }()
		time.Sleep(20 * time.Millisecond) // it waits for the same look
		goOn()
		must.True(t, (<-one).forMemory)
		must.ErrorIs(t, <-two, errSlowClues)
		c, err := h.clues(t.Context(), id, second)
		must.NoError(t, err)
		must.False(t, c.forMemory)
	})
}
