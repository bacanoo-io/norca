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
	// call returned. Its guest must react to a request to shut down. The guest of
	// NewAgentSpec also has a guest agent.
	NewSpec      func(t testing.TB) *virt.Spec
	NewAgentSpec func(t testing.TB) *virt.Spec

	// NewBrokenSpec returns a VM that can be defined and not started, for example
	// because the file of its disk is missing.
	NewBrokenSpec func(t testing.TB) *virt.Spec

	// Timeout is how long this host can need for one step, for example until a
	// guest has booted and shut down. Only a test that fails waits that long.
	Timeout time.Duration

	// Alive says if the guest of this VM can still write. It must not ask the
	// hypervisor, because it is there to find out if the hypervisor is right. For
	// example, it looks for the process of the VM.
	Alive func(t testing.TB, id virt.VMID) bool

	// Hang makes the hypervisor take calls and not answer them, until release is
	// called. Lose makes it go away until back is called, while the VMs go on. Both
	// release and back can be called twice.
	Hang func(t testing.TB) (release func())
	Lose func(t testing.TB) (back func())

	// Reboot does to the VMs and the hypervisor what a restart of the host does,
	// and returns when the hypervisor can be asked again. What does not outlive a
	// restart, for example a file in memory, is gone then.
	Reboot func(t testing.TB)

	// Skip has the tests that this host cannot run, each with the reason. A
	// function that is nil without an entry here is a failure, so that no test is
	// left out unseen.
	Skip map[string]string
}

// RunHypervisorTests checks what the interfaces of virt promise. It uses
// nothing but the interfaces and Host, so it holds for every hypervisor. newHost
// is called once for each test.
func RunHypervisorTests(t *testing.T, newHost func(t testing.TB) *Host) {
	for _, tc := range hypervisorTests {
		t.Run(tc.name, func(t *testing.T) { runHypervisorTest(t, tc, newHost(t)) })
	}
}

type hypervisorTest struct {
	name string
	run  func(t testing.TB, h *Host)
}

// hypervisorTests take a testing.TB and not a *testing.T, so that
// TestWrongHypervisors can see them fail.
var hypervisorTests = []hypervisorTest{
	{"capabilities", testCapabilities},
	{"define_start_state", testDefineStartState},
	{"define_twice_replaces", testDefineTwice},
	{"wrong_cpu_weight_is_error", testCPUWeight},
	{"start_of_running_is_error", testStartOfRunning},
	{"start_after_end", testStartAfterEnd},
	{"start_that_fails_is_an_end", testStartFails},
	{"shutdown_is_reason_shutdown", testShutdown},
	{"shutdown_of_stopped_changes_nothing", testShutdownOfStopped},
	{"poweroff_twice_is_no_error", testPowerOffTwice},
	{"remove_forgets_the_vm", testRemove},
	{"remove_of_running_is_error", testRemoveOfRunning},
	{"state_of_unknown_id", testUnknownID},
	{"events_after_register", testEvents},
	{"usage_of_running", testUsage},
	{"guest_agent_shuts_down", testGuestAgent},
	{"console_ends_with_the_vm", testConsoleEnds},
	{"context_ended_before_call", testContextEndedBefore},
	{"context_ends_call", testContextEndsCall},
	{"remove_ends_a_start_that_was_given_up", testRemoveAfterGivenUpStart},
	{"late_call_misses_the_next_vm", testLateCall},
	{"lost_host_is_no_end", testLostHost},
	{"host_restart_is_an_end", testReboot},
}

func runHypervisorTest(t testing.TB, tc hypervisorTest, h *Host) {
	for name := range h.Skip {
		if !slices.ContainsFunc(hypervisorTests, func(tc hypervisorTest) bool { return tc.name == name }) {
			t.Fatalf("Host.Skip names %q, and there is no such test", name)
		}
	}
	if reason, ok := h.Skip[tc.name]; ok {
		t.Skip("this host cannot run it: " + reason)
	}
	need(t, "Hypervisor", h.Hypervisor != nil)
	need(t, "NewSpec", h.NewSpec != nil)
	need(t, "Alive", h.Alive != nil)
	need(t, "Timeout", h.Timeout > 0)
	tc.run(t, h)
}

func need(t testing.TB, field string, ok bool) {
	t.Helper()
	if !ok {
		t.Fatalf("Host.%s is not set, and Host.Skip has no reason for it", field)
	}
}

func testCapabilities(t testing.TB, h *Host) {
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

func testDefineStartState(t testing.TB, h *Host) {
	spec := h.define(t)
	h.mustState(t, spec, defined)
	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	h.mustState(t, spec, running)
}

func testDefineTwice(t testing.TB, h *Host) {
	spec := h.define(t)
	second := *spec
	second.Owner.Start += "-second"
	must.NoError(t, h.Hypervisor.Define(h.ctx(t), &second))
	h.mustState(t, &second, defined)

	// A VM that runs keeps its definition.
	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	must.Error(t, h.Hypervisor.Define(h.ctx(t), spec))
	h.mustState(t, &second, running)

	// One that ended is as new.
	h.powerOff(t, spec)
	must.NoError(t, h.Hypervisor.Define(h.ctx(t), spec))
	h.mustState(t, spec, defined)
}

// testCPUWeight: a number in another unit must not be taken as a weight.
func testCPUWeight(t testing.TB, h *Host) {
	spec := h.NewSpec(t)
	h.removeAtEnd(t, spec)
	for _, weight := range []uint64{0, virt.CPUWeightMax + 1} {
		wrong := *spec
		wrong.CPU.Weight = weight
		must.Error(t, h.Hypervisor.Define(h.ctx(t), &wrong), must.Sprintf("Define with the weight %d", weight))
		must.SliceEmpty(t, h.list(t, spec.ID))
	}

	setter, ok := h.Hypervisor.(virt.CPUSetter)
	if !ok {
		return
	}
	spec = h.start(t)
	for _, weight := range []uint64{0, virt.CPUWeightMax + 1} {
		wrong := spec.CPU
		wrong.Weight = weight
		must.Error(t, setter.SetCPUs(h.ctx(t), spec.ID, wrong), must.Sprintf("SetCPUs with the weight %d", weight))
	}
	for _, weight := range []uint64{virt.CPUWeightMin, virt.CPUWeightMax} {
		right := spec.CPU
		right.Weight = weight
		must.NoError(t, setter.SetCPUs(h.ctx(t), spec.ID, right), must.Sprintf("SetCPUs with the weight %d", weight))
	}
}

func testStartOfRunning(t testing.TB, h *Host) {
	spec := h.start(t)
	must.Error(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	h.mustState(t, spec, running)
}

func testStartAfterEnd(t testing.TB, h *Host) {
	spec := h.start(t)
	h.powerOff(t, spec)
	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	h.mustState(t, spec, running)
}

func testStartFails(t testing.TB, h *Host) {
	need(t, "NewBrokenSpec", h.NewBrokenSpec != nil)
	spec := h.defineSpec(t, h.NewBrokenSpec(t))
	h.mustState(t, spec, defined)
	must.Error(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	h.mustState(t, spec, ended(virt.ReasonFailed))
}

func testShutdown(t testing.TB, h *Host) {
	spec := h.start(t)
	h.eventually(t, "the guest shuts down", func() bool {
		// A guest that still boots does not hear the request.
		must.NoError(t, h.Hypervisor.Shutdown(h.ctx(t), spec.ID))
		return h.ended(t, spec.ID)
	})
	h.mustState(t, spec, ended(virt.ReasonShutdown))
}

func testShutdownOfStopped(t testing.TB, h *Host) {
	spec := h.define(t)
	must.NoError(t, h.Hypervisor.Shutdown(h.ctx(t), spec.ID))
	h.mustState(t, spec, defined)

	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	h.powerOff(t, spec)
	must.NoError(t, h.Hypervisor.Shutdown(h.ctx(t), spec.ID))
	h.mustState(t, spec, ended(virt.ReasonPowerOff))
}

func testPowerOffTwice(t testing.TB, h *Host) {
	spec := h.start(t)
	h.powerOff(t, spec)
	h.mustState(t, spec, ended(virt.ReasonPowerOff))
	h.powerOff(t, spec)
	h.mustState(t, spec, ended(virt.ReasonPowerOff))
}

func testRemove(t testing.TB, h *Host) {
	stopped, off := h.define(t), h.start(t)
	h.powerOff(t, off)
	for _, spec := range []*virt.Spec{stopped, off} {
		must.NoError(t, h.Hypervisor.Remove(h.ctx(t), spec.ID))
		_, err := h.Hypervisor.State(h.ctx(t), spec.ID)
		must.ErrorIs(t, err, virt.ErrNotFound)
		must.SliceEmpty(t, h.list(t, spec.ID))
	}
}

func testRemoveOfRunning(t testing.TB, h *Host) {
	spec := h.start(t)
	must.Error(t, h.Hypervisor.Remove(h.ctx(t), spec.ID))
	h.mustState(t, spec, running)
}

func testUnknownID(t testing.TB, h *Host) {
	id := h.NewSpec(t).ID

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
		must.ErrorIs(t, s.SetCPUs(h.ctx(t), id, h.NewSpec(t).CPU), virt.ErrNotFound)
	}
}

func testEvents(t testing.TB, h *Host) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events, err := h.Hypervisor.Events(ctx)
	must.NoError(t, err)

	// Nobody reads for a moment. No event is lost for that.
	off := h.start(t)
	h.powerOff(t, off)
	time.Sleep(h.interval())
	h.nextEvent(t, events, off.ID, running, nil)
	h.nextEvent(t, events, off.ID, ended(virt.ReasonPowerOff), nil)

	down := h.start(t)
	h.nextEvent(t, events, down.ID, running, nil)
	h.nextEvent(t, events, down.ID, ended(virt.ReasonShutdown), func() {
		must.NoError(t, h.Hypervisor.Shutdown(h.ctx(t), down.ID))
	})

	cancel()
	h.mustClose(t, events)
}

func testUsage(t testing.TB, h *Host) {
	meter, ok := h.Hypervisor.(virt.Meter)
	if !ok {
		t.Skip("this hypervisor has no Meter")
	}
	spec := h.start(t)
	h.eventually(t, "the VM uses CPU time and memory", func() bool {
		usage, err := meter.Usage(h.ctx(t), spec.ID)
		must.NoError(t, err)
		return usage.CPUTime > 0 && usage.HostBytes > 0
	})
}

func testGuestAgent(t testing.TB, h *Host) {
	agent, ok := h.Hypervisor.(virt.GuestAgent)
	if !ok {
		t.Skip("this hypervisor has no GuestAgent")
	}
	need(t, "NewAgentSpec", h.NewAgentSpec != nil)
	spec := h.defineSpec(t, h.NewAgentSpec(t))
	must.True(t, spec.GuestAgent)
	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	h.eventually(t, "the guest agent answers", func() bool {
		return agent.PingGuest(h.ctx(t), spec.ID) == nil
	})
	must.NoError(t, agent.ShutdownGuest(h.ctx(t), spec.ID))
	h.eventually(t, "the guest shuts down", func() bool { return h.ended(t, spec.ID) })
	h.mustState(t, spec, ended(virt.ReasonShutdown))
}

func testConsoleEnds(t testing.TB, h *Host) {
	consoler, ok := h.Hypervisor.(virt.Consoler)
	if !ok {
		t.Skip("this hypervisor has no Consoler")
	}
	spec := h.start(t)
	ctx, cancel := context.WithCancel(t.Context())
	console, err := consoler.OpenConsole(ctx, spec.ID)
	must.NoError(t, err)
	defer console.Close()

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for buf := make([]byte, 4096); err == nil; {
			_, err = console.Read(buf)
		}
	}()

	// The context was only for the opening.
	cancel()
	select {
	case <-closed:
		t.Fatalf("the console ended with the context of its opening: %v", err)
	case <-time.After(h.interval()):
	}

	h.powerOff(t, spec)
	select {
	case <-closed:
	case <-time.After(h.Timeout):
		t.Fatal("the VM ended, and its console is still open")
	}
}

func testContextEndedBefore(t testing.TB, h *Host) {
	spec := h.define(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for _, c := range h.calls(t, spec) {
		must.Error(t, h.inTime(t, ctx, c), must.Sprintf("%s did not see that its context has ended", c.name))
	}
	// Nothing was done.
	h.mustState(t, spec, defined)
}

func testContextEndsCall(t testing.TB, h *Host) {
	need(t, "Hang", h.Hang != nil)
	stopped, runs := h.define(t), h.start(t)
	release := h.Hang(t)
	// Cleanups run in the reverse order: the host answers again before the VMs are
	// removed.
	t.Cleanup(release)

	for _, spec := range []*virt.Spec{stopped, runs} {
		for _, c := range h.calls(t, spec) {
			ctx, cancel := context.WithTimeout(t.Context(), h.interval())
			err := h.inTime(t, ctx, c)
			cancel()
			if err != nil {
				continue
			}
			must.True(t, c.direct, must.Sprintf("%s had an answer from a host that does not answer", c.name))
			if c.name == "PowerOff" {
				h.mustBeGone(t, spec.ID)
			}
		}
	}

	release()
	h.eventually(t, "the host answers again", func() bool {
		_, err := h.Hypervisor.List(h.ctx(t))
		return err == nil
	})
}

// testRemoveAfterGivenUpStart: the host can carry out the start later. After
// Remove the caller deletes the disk, so then it must be over.
func testRemoveAfterGivenUpStart(t testing.TB, h *Host) {
	need(t, "Hang", h.Hang != nil)
	spec := h.define(t)
	release := h.Hang(t)
	t.Cleanup(release)
	ctx, cancel := context.WithTimeout(t.Context(), h.interval())
	defer cancel()
	must.Error(t, h.Hypervisor.Start(ctx, spec.ID))

	release()
	h.eventually(t, "the VM is removed", func() bool {
		return h.Hypervisor.PowerOff(h.ctx(t), spec.ID) == nil && h.Hypervisor.Remove(h.ctx(t), spec.ID) == nil
	})
	for end := time.Now().Add(h.Timeout / 5); time.Now().Before(end); time.Sleep(h.interval()) {
		must.False(t, h.Alive(t, spec.ID), must.Sprint("the VM was removed, and its guest runs after that"))
	}
}

// testLateCall: each start of a task has a VM with the same ID. What a caller gave
// up for the one before must not end or change it.
func testLateCall(t testing.TB, h *Host) {
	need(t, "Hang", h.Hang != nil)
	spec := h.start(t)
	release := h.Hang(t)
	t.Cleanup(release)
	for _, c := range h.calls(t, spec) {
		switch c.name {
		case "Shutdown", "PowerOff", "Remove", "ShutdownGuest", "SetCPUs":
			ctx, cancel := context.WithTimeout(t.Context(), h.interval())
			_ = h.inTime(t, ctx, c)
			cancel()
		}
	}

	release()
	h.eventually(t, "the VM is removed", func() bool {
		return h.Hypervisor.PowerOff(h.ctx(t), spec.ID) == nil && h.Hypervisor.Remove(h.ctx(t), spec.ID) == nil
	})
	next := *spec
	next.Owner.Start += "-next"
	must.NoError(t, h.Hypervisor.Define(h.ctx(t), &next))
	must.NoError(t, h.Hypervisor.Start(h.ctx(t), next.ID))
	for end := time.Now().Add(h.Timeout / 5); time.Now().Before(end); time.Sleep(h.interval()) {
		h.mustState(t, &next, running)
	}
}

func testLostHost(t testing.TB, h *Host) {
	need(t, "Lose", h.Lose != nil)
	stopped, spec, unseen := h.define(t), h.start(t), h.NewSpec(t)
	h.removeAtEnd(t, unseen)
	events, err := h.Hypervisor.Events(t.Context())
	must.NoError(t, err)

	back := h.Lose(t)
	t.Cleanup(back)

	// The caller learns that events can be missing.
	h.mustClose(t, events)

	// Nothing says that the VM ended or that it is not there.
	must.True(t, h.Alive(t, spec.ID))
	state, err := h.Hypervisor.State(h.ctx(t), spec.ID)
	must.Eq(t, virt.State{}, state)
	must.False(t, errors.Is(err, virt.ErrNotFound), must.Sprint("without its host nobody knows that a VM is not there"))
	if infos, err := h.Hypervisor.List(h.ctx(t)); err == nil {
		must.SliceContainsFunc(t, infos, spec.ID, func(i virt.Info, id virt.VMID) bool {
			return i.ID == id && i.State == virt.State{}
		}, must.Sprint("the list leaves out what it cannot see"))
	}

	// Nothing says that it did what it cannot do now. A VM can be turned off past
	// the host, but only for real.
	must.Error(t, h.Hypervisor.Define(h.ctx(t), unseen), must.Sprint("Define without a host"))
	must.Error(t, h.Hypervisor.Start(h.ctx(t), stopped.ID), must.Sprint("Start without a host"))
	must.Error(t, h.Hypervisor.Remove(h.ctx(t), stopped.ID), must.Sprint("Remove without a host"))
	exp := virt.PhaseRunning
	if h.Hypervisor.PowerOff(h.ctx(t), spec.ID) == nil {
		h.mustBeGone(t, spec.ID)
		exp = virt.PhaseEnded
	}

	back()
	h.eventually(t, "the VM is seen again", func() bool {
		state, err := h.Hypervisor.State(h.ctx(t), spec.ID)
		return err == nil && state.Phase == exp
	})
	must.Len(t, 1, h.list(t, spec.ID))
	h.mustState(t, stopped, defined)
	_, err = h.Hypervisor.Events(t.Context())
	must.NoError(t, err)
}

func testReboot(t testing.TB, h *Host) {
	need(t, "Reboot", h.Reboot != nil)
	ran, off := h.start(t), h.start(t)
	h.powerOff(t, off)
	events, err := h.Hypervisor.Events(t.Context())
	must.NoError(t, err)

	h.Reboot(t)
	h.mustClose(t, events)

	// The definition is still there. It must not look like a VM that waits for its
	// first start, or its caller waits for ever.
	h.mustState(t, ran, ended(virt.ReasonHostRestart))
	must.True(t, h.ended(t, off.ID))
	h.mustBeGone(t, off.ID)

	must.NoError(t, h.Hypervisor.Start(h.ctx(t), ran.ID))
	h.mustState(t, ran, running)
}

// call is one method, with an error also for an answer that says nothing.
type call struct {
	name string
	do   func(ctx context.Context) error
	// direct says that an implementation can do it without its daemon, for example
	// through a socket of the VM.
	direct bool
}

// calls returns each method that takes a context, for the VM of spec.
func (h *Host) calls(t testing.TB, spec *virt.Spec) []call {
	other := *spec
	other.Owner.Start += "-other"
	v, id := h.Hypervisor, spec.ID

	calls := []call{
		{name: "Capabilities", do: func(ctx context.Context) error { _, err := v.Capabilities(ctx); return err }},
		{name: "Define", do: func(ctx context.Context) error { return v.Define(ctx, &other) }},
		{name: "Start", do: func(ctx context.Context) error { return v.Start(ctx, id) }},
		{name: "Shutdown", do: func(ctx context.Context) error { return v.Shutdown(ctx, id) }},
		{name: "Remove", do: func(ctx context.Context) error { return v.Remove(ctx, id) }},
		{name: "List", do: func(ctx context.Context) error { _, err := v.List(ctx); return err }},
		{name: "State", do: func(ctx context.Context) error {
			state, err := v.State(ctx, id)
			if state != (virt.State{}) {
				t.Errorf("State cannot know anything and says %s", state.Phase)
			}
			if err == nil {
				err = errors.New("unknown")
			}
			return err
		}},
		{name: "Events", do: func(ctx context.Context) error {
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
		calls = append(calls, call{"Usage", func(ctx context.Context) error { _, err := m.Usage(ctx, id); return err }, true})
	}
	if c, ok := v.(virt.Consoler); ok {
		calls = append(calls, call{"OpenConsole", func(ctx context.Context) error {
			console, err := c.OpenConsole(ctx, id)
			if err == nil {
				console.Close()
			}
			return err
		}, true})
	}
	if s, ok := v.(virt.CPUSetter); ok {
		calls = append(calls, call{"SetCPUs", func(ctx context.Context) error { return s.SetCPUs(ctx, id, spec.CPU) }, true})
	}
	if a, ok := v.(virt.GuestAgent); ok {
		calls = append(calls,
			call{"PingGuest", func(ctx context.Context) error { return a.PingGuest(ctx, id) }, true},
			call{"ShutdownGuest", func(ctx context.Context) error { return a.ShutdownGuest(ctx, id) }, true})
	}
	return append(calls, call{"PowerOff", func(ctx context.Context) error { return v.PowerOff(ctx, id) }, true})
}

// inTime makes a call and fails the test if it goes on for longer than Timeout
// after its context ended.
func (h *Host) inTime(t testing.TB, ctx context.Context, c call) error {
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

func (h *Host) ctx(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), h.Timeout)
	t.Cleanup(cancel)
	return ctx
}

// define makes a VM that is gone at the end of the test.
func (h *Host) define(t testing.TB) *virt.Spec {
	t.Helper()
	return h.defineSpec(t, h.NewSpec(t))
}

func (h *Host) defineSpec(t testing.TB, spec *virt.Spec) *virt.Spec {
	t.Helper()
	h.removeAtEnd(t, spec)
	must.NoError(t, h.Hypervisor.Define(h.ctx(t), spec))
	return spec
}

func (h *Host) removeAtEnd(t testing.TB, spec *virt.Spec) {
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
}

func (h *Host) start(t testing.TB) *virt.Spec {
	t.Helper()
	spec := h.define(t)
	must.NoError(t, h.Hypervisor.Start(h.ctx(t), spec.ID))
	return spec
}

// powerOff turns a VM off and looks if that is true.
func (h *Host) powerOff(t testing.TB, spec *virt.Spec) {
	t.Helper()
	must.NoError(t, h.Hypervisor.PowerOff(h.ctx(t), spec.ID))
	h.mustBeGone(t, spec.ID)
}

func (h *Host) mustBeGone(t testing.TB, id virt.VMID) {
	t.Helper()
	must.False(t, h.Alive(t, id), must.Sprintf("the VM %s is said to have ended, and its guest can still write", id))
}

var (
	defined = virt.State{Phase: virt.PhaseDefined}
	running = virt.State{Phase: virt.PhaseRunning}
)

func ended(reason virt.Reason) virt.State {
	return virt.State{Phase: virt.PhaseEnded, Reason: reason}
}

// mustState compares State, List and what the host really does.
func (h *Host) mustState(t testing.TB, spec *virt.Spec, exp virt.State) {
	t.Helper()
	got, err := h.Hypervisor.State(h.ctx(t), spec.ID)
	must.NoError(t, err)
	must.Eq(t, exp, got)
	must.Eq(t, []virt.Info{{ID: spec.ID, Owner: spec.Owner, State: exp}}, h.list(t, spec.ID),
		must.Sprint("the list says something else than State"))
	if exp == running {
		must.True(t, h.Alive(t, spec.ID))
	} else {
		h.mustBeGone(t, spec.ID)
	}
}

func (h *Host) ended(t testing.TB, id virt.VMID) bool {
	t.Helper()
	state, err := h.Hypervisor.State(h.ctx(t), id)
	must.NoError(t, err)
	return state.Phase == virt.PhaseEnded
}

// list returns what the host lists for this ID.
func (h *Host) list(t testing.TB, id virt.VMID) []virt.Info {
	t.Helper()
	infos, err := h.Hypervisor.List(h.ctx(t))
	must.NoError(t, err)
	return slices.DeleteFunc(infos, func(i virt.Info) bool { return i.ID != id })
}

// interval is a short time for this host: between two looks at it, and for a
// call that gets no answer.
func (h *Host) interval() time.Duration { return h.Timeout / 100 }

func (h *Host) eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(h.Timeout); !ok(); time.Sleep(h.interval()) {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", h.Timeout, what)
		}
	}
}

// nextEvent waits for the event with this state of this VM. An end with another
// reason is a failure, and other events are passed over. It calls ask, if there
// is one, again and again.
func (h *Host) nextEvent(t testing.TB, events <-chan virt.Event, id virt.VMID, exp virt.State, ask func()) {
	t.Helper()
	timeout := time.After(h.Timeout)
	for {
		if ask != nil {
			ask()
		}
		select {
		case event, open := <-events:
			must.True(t, open, must.Sprint("the events ended before that of the VM"))
			if event.ID != id || event.State != exp && event.State.Phase != virt.PhaseEnded {
				continue
			}
			must.Eq(t, exp, event.State)
			must.False(t, event.At.IsZero())
			if exp.Phase == virt.PhaseEnded {
				h.mustBeGone(t, id)
			}
			return
		case <-time.After(h.interval()):
		case <-timeout:
			t.Fatalf("no event says that %s is %s (%s)", id, exp.Phase, exp.Reason)
		}
	}
}

// mustClose waits until the channel of the events is closed.
func (h *Host) mustClose(t testing.TB, events <-chan virt.Event) {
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
