// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

// Host is a host for the contract tests. Other VMs may run on it.
type Host struct {
	Hypervisor virt.Hypervisor

	// NewSpec returns a VM that this host can start, with an ID that no other
	// call returned. Its guest must react to a request to shut down.
	NewSpec func(t *testing.T) *virt.Spec

	// Timeout is how long this host can need for one step, for example until a
	// guest has booted and shut down. Only a test that fails waits that long.
	Timeout time.Duration

	// Hang makes the hypervisor take calls and not answer them, until release is
	// called. Lose makes it go away until back is called, while the VMs go on. Both
	// release and back can be called twice. The tests for this are skipped if the
	// function is nil.
	Hang func(t *testing.T) (release func())
	Lose func(t *testing.T) (back func())
}

// RunHypervisorTests checks what the interfaces of virt promise. It uses
// nothing but the interfaces, so it holds for every hypervisor. newHost is
// called once for each test.
func RunHypervisorTests(t *testing.T, newHost func(t *testing.T) *Host) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, h *Host)
	}{
		{"capabilities", testCapabilities},
		{"define_start_state", testDefineStartState},
		{"define_twice_replaces", testDefineTwice},
		{"start_of_running_is_error", testStartOfRunning},
		{"shutdown_is_reason_shutdown", testShutdown},
		{"shutdown_of_stopped_changes_nothing", testShutdownOfStopped},
		{"poweroff_twice_is_no_error", testPowerOffTwice},
		{"remove_forgets_the_vm", testRemove},
		{"remove_of_running_is_error", testRemoveOfRunning},
		{"state_of_unknown_id", testUnknownID},
		{"events_after_register", testEvents},
		{"console_ends_with_the_vm", testConsoleEnds},
		{"context_ended_before_call", testContextEndedBefore},
		{"context_ends_call", testContextEndsCall},
		{"lost_host_is_no_end", testLostHost},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newHost(t)) })
	}
}

func testCapabilities(t *testing.T, h *Host) {
	must.NotEq(t, "", h.Hypervisor.Name())
	c, err := h.Hypervisor.Capabilities(h.ctx(t))
	must.NoError(t, err)
	must.True(t, c.Healthy, must.Sprintf("no VM can start here: %s", c.Problem))
	must.Eq(t, "", c.Problem)

	if c.Features[virt.FeatureConsole] {
		_, ok := h.Hypervisor.(virt.Consoler)
		must.True(t, ok, must.Sprint("the console is a feature, but there is no Consoler"))
	}
	if c.Features[virt.FeatureGuestAgent] {
		_, ok := h.Hypervisor.(virt.GuestAgent)
		must.True(t, ok, must.Sprint("the guest agent is a feature, but there is no GuestAgent"))
	}
}

func testDefineStartState(t *testing.T, h *Host) {
	spec := h.define(t)
	defined := virt.State{Phase: virt.PhaseDefined}
	h.mustState(t, spec.ID, defined)
	must.Eq(t, []virt.Info{{ID: spec.ID, Owner: spec.Owner, State: defined}}, h.list(t, spec.ID))

	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	running := virt.State{Phase: virt.PhaseRunning}
	h.mustState(t, spec.ID, running)
	must.Eq(t, []virt.Info{{ID: spec.ID, Owner: spec.Owner, State: running}}, h.list(t, spec.ID))
}

func testDefineTwice(t *testing.T, h *Host) {
	spec := h.define(t)
	second := *spec
	second.Owner.Start += "-second"
	must.NoError(t, h.Hypervisor.Define(h.ctx(t), &second))
	defined := virt.State{Phase: virt.PhaseDefined}
	must.Eq(t, []virt.Info{{ID: spec.ID, Owner: second.Owner, State: defined}}, h.list(t, spec.ID))

	// A VM that runs keeps its definition.
	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	must.Error(t, h.Hypervisor.Define(h.ctx(t), spec))
	running := virt.State{Phase: virt.PhaseRunning}
	must.Eq(t, []virt.Info{{ID: spec.ID, Owner: second.Owner, State: running}}, h.list(t, spec.ID))

	// One that ended is as new.
	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), spec.ID))
	must.NoError(t, h.Hypervisor.Define(h.ctx(t), spec))
	must.Eq(t, []virt.Info{{ID: spec.ID, Owner: spec.Owner, State: defined}}, h.list(t, spec.ID))
}

func testStartOfRunning(t *testing.T, h *Host) {
	spec := h.start(t)
	must.Error(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	h.mustState(t, spec.ID, virt.State{Phase: virt.PhaseRunning})
}

func testShutdown(t *testing.T, h *Host) {
	spec := h.start(t)
	h.eventually(t, "the guest shuts down", func() bool {
		// A guest that still boots does not hear the request.
		must.NoError(t, h.Hypervisor.Shutdown(h.ctx(t), spec.ID))
		state, err := h.Hypervisor.State(h.ctx(t), spec.ID)
		must.NoError(t, err)
		return state.Phase == virt.PhaseEnded
	})
	h.mustState(t, spec.ID, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown})
}

func testShutdownOfStopped(t *testing.T, h *Host) {
	spec := h.define(t)
	must.NoError(t, h.Hypervisor.Shutdown(h.ctx(t), spec.ID))
	h.mustState(t, spec.ID, virt.State{Phase: virt.PhaseDefined})

	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), spec.ID))
	must.NoError(t, h.Hypervisor.Shutdown(h.ctx(t), spec.ID))
	h.mustState(t, spec.ID, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff})
}

func testPowerOffTwice(t *testing.T, h *Host) {
	spec := h.start(t)
	off := virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff}
	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), spec.ID))
	h.mustState(t, spec.ID, off)
	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), spec.ID))
	h.mustState(t, spec.ID, off)
}

func testRemove(t *testing.T, h *Host) {
	defined, ended := h.define(t), h.start(t)
	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), ended.ID))
	for _, id := range []virt.VMID{defined.ID, ended.ID} {
		must.NoError(t, h.Hypervisor.Remove(h.ctx(t), id))
		_, err := h.Hypervisor.State(h.ctx(t), id)
		must.ErrorIs(t, err, virt.ErrNotFound)
		must.SliceEmpty(t, h.list(t, id))
	}
}

func testRemoveOfRunning(t *testing.T, h *Host) {
	spec := h.start(t)
	must.Error(t, h.Hypervisor.Remove(h.ctx(t), spec.ID))
	h.mustState(t, spec.ID, virt.State{Phase: virt.PhaseRunning})
	must.Len(t, 1, h.list(t, spec.ID))
}

func testUnknownID(t *testing.T, h *Host) {
	id := h.NewSpec(t).ID

	// No answer here can be taken for the end of a VM.
	state, err := h.Hypervisor.State(h.ctx(t), id)
	must.ErrorIs(t, err, virt.ErrNotFound)
	must.Eq(t, virt.State{}, state)

	must.ErrorIs(t, h.Hypervisor.Start(h.ctx(t), id), virt.ErrNotFound)
	must.ErrorIs(t, h.Hypervisor.Shutdown(h.ctx(t), id), virt.ErrNotFound)
	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), id))
	must.NoError(t, h.Hypervisor.Remove(h.ctx(t), id))

	if m, ok := h.Hypervisor.(virt.Meter); ok {
		_, err := m.Usage(h.ctx(t), id)
		must.ErrorIs(t, err, virt.ErrNotFound)
	}
	if c, ok := h.Hypervisor.(virt.Consoler); ok {
		_, err := c.OpenConsole(h.ctx(t), id)
		must.ErrorIs(t, err, virt.ErrNotFound)
	}
	if a, ok := h.Hypervisor.(virt.GuestAgent); ok {
		must.ErrorIs(t, a.PingGuest(h.ctx(t), id), virt.ErrNotFound)
		must.ErrorIs(t, a.ShutdownGuest(h.ctx(t), id), virt.ErrNotFound)
	}
	if s, ok := h.Hypervisor.(virt.CPUSetter); ok {
		must.ErrorIs(t, s.SetCPUs(h.ctx(t), id, virt.CPU{Weight: 1000}), virt.ErrNotFound)
	}
}

func testEvents(t *testing.T, h *Host) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events, err := h.Hypervisor.Events(ctx)
	must.NoError(t, err)

	spec := h.start(t)
	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), spec.ID))
	end := h.nextEnd(t, events, spec.ID)
	must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff}, end.State)
	must.False(t, end.At.IsZero())

	cancel()
	h.mustClose(t, events)
}

func testConsoleEnds(t *testing.T, h *Host) {
	consoler, ok := h.Hypervisor.(virt.Consoler)
	if !ok {
		t.Skip("this hypervisor has no console")
	}
	spec := h.start(t)
	ctx, cancel := context.WithCancel(t.Context())
	console, err := consoler.OpenConsole(ctx, spec.ID)
	must.NoError(t, err)
	defer console.Close()

	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for buf := make([]byte, 4096); err == nil; {
			_, err = console.Read(buf)
		}
	}()

	// The context was only for the opening.
	cancel()
	select {
	case <-ended:
		t.Fatalf("the console ended with the context of its opening: %v", err)
	case <-time.After(h.interval()):
	}

	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), spec.ID))
	select {
	case <-ended:
	case <-time.After(h.Timeout):
		t.Fatal("the VM ended, and its console is still open")
	}
}

func testContextEndedBefore(t *testing.T, h *Host) {
	spec := h.define(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for _, c := range h.calls(t, spec) {
		must.Error(t, h.inTime(t, ctx, c), must.Sprintf("%s did not see that its context has ended", c.name))
	}
	// Nothing was done.
	defined := virt.State{Phase: virt.PhaseDefined}
	must.Eq(t, []virt.Info{{ID: spec.ID, Owner: spec.Owner, State: defined}}, h.list(t, spec.ID))
}

func testContextEndsCall(t *testing.T, h *Host) {
	if h.Hang == nil {
		t.Skip("this host cannot hang")
	}
	spec := h.define(t)
	release := h.Hang(t)
	// Cleanups run in the reverse order: the host answers again before the VM is
	// removed.
	t.Cleanup(release)

	for _, c := range h.calls(t, spec) {
		ctx, cancel := context.WithTimeout(t.Context(), h.interval())
		err := h.inTime(t, ctx, c)
		cancel()
		must.Error(t, err, must.Sprintf("%s had an answer from a host that does not answer", c.name))
	}

	release()
	h.eventually(t, "the host answers again", func() bool {
		_, err := h.Hypervisor.List(h.ctx(t))
		return err == nil
	})
}

func testLostHost(t *testing.T, h *Host) {
	if h.Lose == nil {
		t.Skip("this host cannot go away")
	}
	spec := h.start(t)
	events, err := h.Hypervisor.Events(t.Context())
	must.NoError(t, err)

	back := h.Lose(t)
	t.Cleanup(back)

	// The caller learns that events can be missing.
	h.mustClose(t, events)
	// Nothing says that the VM ended, and the list does not leave it out.
	state, _ := h.Hypervisor.State(h.ctx(t), spec.ID)
	must.Eq(t, virt.State{}, state)
	if infos, err := h.Hypervisor.List(h.ctx(t)); err == nil {
		must.SliceContainsFunc(t, infos, spec.ID, func(i virt.Info, id virt.VMID) bool {
			return i.ID == id && i.State == virt.State{}
		})
	}

	back()
	h.eventually(t, "the VM is seen again", func() bool {
		state, err := h.Hypervisor.State(h.ctx(t), spec.ID)
		return err == nil && state.Phase == virt.PhaseRunning
	})
	must.Len(t, 1, h.list(t, spec.ID))
	_, err = h.Hypervisor.Events(t.Context())
	must.NoError(t, err)
}

// call is one method, with an error also for an answer that says nothing.
type call struct {
	name string
	do   func(ctx context.Context) error
}

// calls returns each method that takes a context, for the VM of spec.
func (h *Host) calls(t *testing.T, spec *virt.Spec) []call {
	other := *spec
	other.Owner.Start += "-other"
	v, id := h.Hypervisor, spec.ID

	calls := []call{
		{"Capabilities", func(ctx context.Context) error { _, err := v.Capabilities(ctx); return err }},
		{"Define", func(ctx context.Context) error { return v.Define(ctx, &other) }},
		{"Start", func(ctx context.Context) error { return v.Start(ctx, id) }},
		{"Shutdown", func(ctx context.Context) error { return v.Shutdown(ctx, id) }},
		{"PowerOff", func(ctx context.Context) error { return v.PowerOff(ctx, id) }},
		{"Remove", func(ctx context.Context) error { return v.Remove(ctx, id) }},
		{"List", func(ctx context.Context) error { _, err := v.List(ctx); return err }},
		{"State", func(ctx context.Context) error {
			state, err := v.State(ctx, id)
			if state != (virt.State{}) {
				t.Errorf("State knows nothing and says %s", state.Phase)
			}
			if err == nil {
				err = errors.New("unknown")
			}
			return err
		}},
		{"Events", func(ctx context.Context) error {
			events, err := v.Events(ctx)
			if err != nil {
				return err
			}
			for range events { // until it is closed
			}
			return ctx.Err()
		}},
	}
	if m, ok := v.(virt.Meter); ok {
		calls = append(calls, call{"Usage", func(ctx context.Context) error { _, err := m.Usage(ctx, id); return err }})
	}
	if c, ok := v.(virt.Consoler); ok {
		calls = append(calls, call{"OpenConsole", func(ctx context.Context) error { _, err := c.OpenConsole(ctx, id); return err }})
	}
	if a, ok := v.(virt.GuestAgent); ok {
		calls = append(calls,
			call{"PingGuest", func(ctx context.Context) error { return a.PingGuest(ctx, id) }},
			call{"ShutdownGuest", func(ctx context.Context) error { return a.ShutdownGuest(ctx, id) }})
	}
	if s, ok := v.(virt.CPUSetter); ok {
		calls = append(calls, call{"SetCPUs", func(ctx context.Context) error { return s.SetCPUs(ctx, id, spec.CPU) }})
	}
	return calls
}

// inTime makes a call and fails the test if it goes on for longer than Timeout
// after its context ended.
func (h *Host) inTime(t *testing.T, ctx context.Context, c call) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.do(ctx) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-done:
		return err
	case <-time.After(h.Timeout):
		t.Fatalf("%s goes on after its context ended", c.name)
		return nil
	}
}

func (h *Host) ctx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), h.Timeout)
	t.Cleanup(cancel)
	return ctx
}

// define makes a VM that is gone at the end of the test.
func (h *Host) define(t *testing.T) *virt.Spec {
	t.Helper()
	spec := h.NewSpec(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), h.Timeout)
		defer cancel()
		// A host that was away or did not answer can need more than one try.
		for {
			err := errors.Join(h.Hypervisor.PowerOff(ctx, spec.ID), h.Hypervisor.Remove(ctx, spec.ID))
			if err == nil {
				return
			}
			select {
			case <-ctx.Done():
				t.Errorf("the VM %s was not removed: %v", spec.ID, err)
				return
			case <-time.After(h.interval()):
			}
		}
	})
	must.NoError(t, h.Hypervisor.Define(h.ctx(t), spec))
	return spec
}

func (h *Host) start(t *testing.T) *virt.Spec {
	t.Helper()
	spec := h.define(t)
	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	return spec
}

func (h *Host) mustState(t *testing.T, id virt.VMID, exp virt.State) {
	t.Helper()
	got, err := h.Hypervisor.State(h.ctx(t), id)
	must.NoError(t, err)
	must.Eq(t, exp, got)
}

// list returns what the host lists for this ID.
func (h *Host) list(t *testing.T, id virt.VMID) []virt.Info {
	t.Helper()
	infos, err := h.Hypervisor.List(h.ctx(t))
	must.NoError(t, err)
	return slices.DeleteFunc(infos, func(i virt.Info) bool { return i.ID != id })
}

// interval is a short time for this host: between two looks at it, and for a
// call that gets no answer.
func (h *Host) interval() time.Duration { return h.Timeout / 100 }

func (h *Host) eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(h.Timeout); !ok(); time.Sleep(h.interval()) {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", h.Timeout, what)
		}
	}
}

// nextEnd waits for the event that says that this VM ended.
func (h *Host) nextEnd(t *testing.T, events <-chan virt.Event, id virt.VMID) virt.Event {
	t.Helper()
	timeout := time.After(h.Timeout)
	for {
		select {
		case event, open := <-events:
			must.True(t, open, must.Sprint("the events ended before that of the VM"))
			if event.ID == id && event.State.Phase == virt.PhaseEnded {
				return event
			}
		case <-timeout:
			t.Fatalf("no event says that %s ended", id)
		}
	}
}

// mustClose waits until the channel of the events is closed.
func (h *Host) mustClose(t *testing.T, events <-chan virt.Event) {
	t.Helper()
	timeout := time.After(h.Timeout)
	for {
		select {
		case _, open := <-events:
			if !open {
				return
			}
		case <-timeout:
			t.Fatal("the channel of the events is still open")
		}
	}
}
