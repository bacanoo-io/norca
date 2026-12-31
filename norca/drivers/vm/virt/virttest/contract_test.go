// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

func TestContract(t *testing.T) {
	RunHypervisorTests(t, func(testing.TB) *Host {
		f := New()
		return newHost(f, f)
	})
}

// TestContract_LateWork: the same with a daemon that does, when it answers
// again, what its callers gave up.
func TestContract_LateWork(t *testing.T) {
	RunHypervisorTests(t, func(testing.TB) *Host {
		f := New()
		h := newHost(f, f)
		h.Hang = hangAll(f, f.HangThenDo)
		return h
	})
}

// hangAll holds up all calls of the fake.
func hangAll(f *Fake, hang func(call string) (release func())) func(testing.TB) func() {
	return func(testing.TB) func() {
		var releases []func()
		for call := range f.known {
			releases = append(releases, hang(call))
		}
		return func() {
			for _, release := range releases {
				release()
			}
		}
	}
}

// newHost is a host with the fake, seen through h.
func newHost(f *Fake, h virt.Hypervisor) *Host {
	n := 0
	next := func(testing.TB) *virt.Spec {
		n++
		return newSpec(fmt.Sprintf("vm%d", n))
	}
	return &Host{
		Hypervisor:   h,
		NewSpec:      next,
		NewAgentSpec: next,
		NewBrokenSpec: func(t testing.TB) *virt.Spec {
			spec := next(t)
			spec.Disks[0].Path = ""
			return spec
		},
		Timeout: 2 * time.Second,
		Alive:   func(_ testing.TB, id virt.VMID) bool { return f.Alive(id) },
		Hang:    hangAll(f, f.Hang),
		Lose: func(testing.TB) func() {
			f.Lose()
			return f.Return
		},
		Reboot: func(testing.TB) { f.Reboot() },
	}
}

const alloc = "8f2c1a9e-5b7d-4c3e-9a10-6d4e2b8f7c55"

func newSpec(task string) *virt.Spec {
	return &virt.Spec{
		ID: virt.NewVMID(alloc, task),
		Owner: virt.Owner{
			Cluster: "cluster", NodeID: "node", Namespace: "default", JobID: "job", AllocID: alloc, Task: task, Start: alloc + "/" + task + "/1",
		},
		VCPUs:       2,
		CPU:         virt.CPU{Weight: 100, Shared: []int{0, 1}},
		MemoryBytes: 512 * virt.MiB,
		LimitBytes:  1 * virt.GiB,
		Firmware:    virt.FirmwareUEFI,
		Disks:       []virt.Disk{{Name: "root", Path: "root.disk", Format: "qcow2"}},
		Cards:       []virt.Card{{Name: "main", Device: "card0", MAC: "02:00:00:00:00:02", MTU: 1500}},
		GuestAgent:  true,
		Options:     map[string]string{"machine": "fake-2.0"},
	}
}

// wrongHypervisors break one promise of the interface each. foundBy is the test
// of the suite that has to see it. stop is closed at the end of the test.
var wrongHypervisors = []struct {
	name    string
	foundBy string
	make    func(f *Fake, stop <-chan struct{}) virt.Hypervisor
}{
	{"features_without_their_interfaces", "capabilities", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return struct{ virt.Hypervisor }{f}
	}},
	{"loses_the_owner", "define_start_state", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongList{f, func(i virt.Info) (virt.Info, bool) { i.Owner = virt.Owner{}; return i, true }}
	}},
	{"keeps_the_old_definition", "define_twice_replaces", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongDefine{f, func(ctx context.Context, s *virt.Spec) error {
			if f.Spec(s.ID) != nil {
				return nil
			}
			return f.Define(ctx, s)
		}}
	}},
	{"define_takes_every_weight", "wrong_cpu_weight_is_error", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongDefine{f, func(ctx context.Context, s *virt.Spec) error {
			right := *s
			right.CPU.Weight = min(max(s.CPU.Weight, virt.CPUWeightMin), virt.CPUWeightMax)
			return f.Define(ctx, &right)
		}}
	}},
	{"set_cpus_takes_every_weight", "wrong_cpu_weight_is_error", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return anyWeight{f}
	}},
	{"start_of_running_is_quiet", "start_of_running_is_error", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return quietStart{f}
	}},
	{"ended_cannot_start", "start_after_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return onlyFirstStart{f}
	}},
	{"start_that_failed_is_as_defined", "start_that_fails_is_an_end", changeState(ended(virt.ReasonFailed), defined)},
	{"start_that_failed_is_quiet", "start_that_fails_is_an_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongStart{f, func(context.Context, virt.VMID, error) error { return nil }}
	}},
	{"ended_when_shutdown_was_asked", "shutdown_is_reason_shutdown", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return &endsEarly{Fake: f, shutdown: true, said: map[virt.VMID]virt.State{}}
	}},
	{"shutdown_of_stopped_is_error", "shutdown_of_stopped_changes_nothing", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return strictShutdown{f}
	}},
	{"guest_goes_on_after_poweroff", "poweroff_twice_is_no_error", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return &endsEarly{Fake: f, said: map[virt.VMID]virt.State{}}
	}},
	{"list_leaves_out_ended", "poweroff_twice_is_no_error", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongList{f, func(i virt.Info) (virt.Info, bool) { return i, i.State.Phase != virt.PhaseEnded }}
	}},
	{"list_has_no_reason", "poweroff_twice_is_no_error", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongList{f, func(i virt.Info) (virt.Info, bool) { i.State.Reason = virt.ReasonUnknown; return i, true }}
	}},
	{"list_says_running", "poweroff_twice_is_no_error", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongList{f, func(i virt.Info) (virt.Info, bool) {
			if i.State.Phase == virt.PhaseEnded {
				i.State = virt.State{Phase: virt.PhaseRunning}
			}
			return i, true
		}}
	}},
	{"remove_does_nothing", "remove_forgets_the_vm", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongRemove{f, func(ctx context.Context, id virt.VMID) error { return ctx.Err() }}
	}},
	{"remove_turns_off", "remove_of_running_is_error", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongRemove{f, func(ctx context.Context, id virt.VMID) error {
			return errors.Join(f.PowerOff(ctx, id), f.Remove(ctx, id))
		}}
	}},
	{"unknown_vm_has_ended", "state_of_unknown_id", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongState{f, func(s virt.State, err error) (virt.State, error) {
			if errors.Is(err, virt.ErrNotFound) {
				return virt.State{Phase: virt.PhaseEnded}, nil
			}
			return s, err
		}}
	}},
	{"no_event_for_running", "events_after_register", dropEvents(virt.State{Phase: virt.PhaseRunning})},
	{"no_event_for_shutdown", "events_after_register", dropEvents(virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown})},
	{"no_event_for_poweroff", "events_after_register", dropEvents(virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff})},
	{"event_says_failed", "events_after_register", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongEvents{Fake: f, change: func(e virt.Event) (virt.Event, bool) {
			if e.State.Reason == virt.ReasonShutdown {
				e.State.Reason = virt.ReasonFailed
			}
			return e, true
		}}
	}},
	{"event_comes_before_the_end", "events_after_register", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return earlyEvent{f, make(chan virt.Event)}
	}},
	{"events_are_dropped", "events_after_register", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongEvents{Fake: f, drop: true}
	}},
	{"events_register_late", "events_after_register", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongEvents{Fake: f, wait: 50 * time.Millisecond}
	}},
	{"events_register_late_on_a_slow_host", "events_after_register", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return slowPowerOff{wrongEvents{Fake: f, wait: 50 * time.Millisecond}}
	}},
	{"usage_is_empty", "usage_of_running", func(f *Fake, _ <-chan struct{}) virt.Hypervisor { return noUsage{f} }},
	{"agent_does_nothing", "guest_agent_shuts_down", func(f *Fake, _ <-chan struct{}) virt.Hypervisor { return idleAgent{f} }},
	{"console_stays_open", "console_ends_with_the_vm", func(f *Fake, stop <-chan struct{}) virt.Hypervisor {
		return wrongConsole{f, func(_ context.Context, c io.ReadWriteCloser) io.ReadWriteCloser { return openConsole{c, stop} }}
	}},
	{"console_ends_with_its_context", "console_ends_with_the_vm", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongConsole{f, func(ctx context.Context, c io.ReadWriteCloser) io.ReadWriteCloser {
			context.AfterFunc(ctx, func() { c.Close() })
			return c
		}}
	}},
	{"context_is_not_looked_at", "context_ended_before_call", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongStart{f, func(ctx context.Context, id virt.VMID, err error) error {
			if ctx.Err() != nil {
				return f.Start(context.WithoutCancel(ctx), id)
			}
			return err
		}}
	}},
	{"usage_of_running_never_ends", "context_ends_call", endless("Usage")},
	{"ping_of_running_never_ends", "context_ends_call", endless("PingGuest")},
	{"agent_shutdown_never_ends", "context_ends_call", endless("ShutdownGuest")},
	{"hung_poweroff_is_quiet", "context_ends_call", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return quietPowerOff{f, context.DeadlineExceeded}
	}},
	{"starts_after_remove", "remove_ends_a_start_that_was_given_up", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return lateStart{f}
	}},
	{"late_shutdown_ends_the_next_vm", "late_call_misses_the_next_vm", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return lateShutdown{f}
	}},
	{"mark_before_connect", "lost_host_is_no_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return &earlyMark{Fake: f, marked: map[virt.VMID]bool{}}
	}},
	{"lost_poweroff_is_quiet", "lost_host_is_no_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return quietPowerOff{f, errAway}
	}},
	{"lost_remove_is_quiet", "lost_host_is_no_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongRemove{f, func(ctx context.Context, id virt.VMID) error { return quiet(f.Remove(ctx, id)) }}
	}},
	{"lost_start_is_quiet", "lost_host_is_no_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongStart{f, func(_ context.Context, _ virt.VMID, err error) error { return quiet(err) }}
	}},
	{"lost_define_is_quiet", "lost_host_is_no_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongDefine{f, func(ctx context.Context, s *virt.Spec) error { return quiet(f.Define(ctx, s)) }}
	}},
	{"lost_vm_is_not_found", "lost_host_is_no_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongState{f, func(s virt.State, err error) (virt.State, error) {
			if errors.Is(err, errAway) {
				err = virt.ErrNotFound
			}
			return s, err
		}}
	}},
	{"defined_after_a_reboot", "host_restart_is_an_end", changeState(ended(virt.ReasonHostRestart), defined)},
	{"no_reason_after_a_reboot", "host_restart_is_an_end", changeState(ended(virt.ReasonHostRestart), ended(virt.ReasonUnknown))},
	{"not_found_after_a_reboot", "host_restart_is_an_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongState{f, func(s virt.State, err error) (virt.State, error) {
			if s.Reason == virt.ReasonHostRestart {
				return virt.State{}, virt.ErrNotFound
			}
			return s, err
		}}
	}},
	{"lost_list_is_empty", "lost_host_is_no_end", func(f *Fake, _ <-chan struct{}) virt.Hypervisor { return emptyList{f} }},
}

// TestWrongHypervisors is the proof that the suite is strict: it finds each
// wrong hypervisor, and each of its tests finds at least one.
func TestWrongHypervisors(t *testing.T) {
	tests := map[string]hypervisorTest{}
	for _, tc := range hypervisorTests {
		tests[tc.name] = tc
	}
	useful := map[string]bool{}
	for _, wrong := range wrongHypervisors {
		useful[wrong.foundBy] = true
		t.Run(wrong.name, func(t *testing.T) {
			must.MapContainsKey(t, tests, wrong.foundBy)
			run := func(wrap func(*Fake, <-chan struct{}) virt.Hypervisor) (failures []string, skipped string) {
				synctest.Test(t, func(*testing.T) {
					stop := make(chan struct{})
					defer close(stop)
					f := New()
					h := newHost(f, wrap(f, stop))
					failures, skipped = record(time.Hour, func(t testing.TB) { runHypervisorTest(t, tests[wrong.foundBy], h) }).result()
				})
				return failures, skipped
			}

			failures, skipped := run(wrong.make)
			must.SliceNotEmpty(t, failures, must.Sprintf("%s did not find it", wrong.foundBy))
			must.Eq(t, "", skipped)
			t.Log(failures[0])

			// It is this fault that it found: without it there is no failure.
			failures, skipped = run(func(f *Fake, _ <-chan struct{}) virt.Hypervisor { return f })
			must.SliceEmpty(t, failures)
			must.Eq(t, "", skipped)
		})
	}
	for name := range tests {
		must.True(t, useful[name], must.Sprintf("no wrong hypervisor shows that %s finds something", name))
	}
}

// goesOn is how long a guest runs after a wrong hypervisor said that it ended.
const goesOn = 300 * time.Millisecond

// endsEarly says that a VM ended when it was only asked to end.
type endsEarly struct {
	*Fake
	shutdown bool // after Shutdown, otherwise after PowerOff

	mu   sync.Mutex
	said map[virt.VMID]virt.State
}

func (h *endsEarly) end(ctx context.Context, id virt.VMID, reason virt.Reason, end func(context.Context, virt.VMID) error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state, err := h.Fake.State(ctx, id); err != nil || state.Phase != virt.PhaseRunning || h.said[id].Phase != 0 {
		return err
	}
	h.said[id] = virt.State{Phase: virt.PhaseEnded, Reason: reason}
	time.AfterFunc(goesOn, func() { _ = end(context.Background(), id) })
	return nil
}

func (h *endsEarly) Shutdown(ctx context.Context, id virt.VMID) error {
	if !h.shutdown {
		return h.Fake.Shutdown(ctx, id)
	}
	return h.end(ctx, id, virt.ReasonShutdown, h.Fake.Shutdown)
}

func (h *endsEarly) PowerOff(ctx context.Context, id virt.VMID) error {
	if h.shutdown {
		return h.Fake.PowerOff(ctx, id)
	}
	return h.end(ctx, id, virt.ReasonPowerOff, h.Fake.PowerOff)
}

func (h *endsEarly) State(ctx context.Context, id virt.VMID) (virt.State, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if state, ok := h.said[id]; ok {
		return state, nil
	}
	return h.Fake.State(ctx, id)
}

func (h *endsEarly) List(ctx context.Context) ([]virt.Info, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	infos, err := h.Fake.List(ctx)
	for i := range infos {
		if state, ok := h.said[infos[i].ID]; ok {
			infos[i].State = state
		}
	}
	return infos, err
}

type wrongList struct {
	*Fake
	change func(virt.Info) (_ virt.Info, keep bool)
}

func (h wrongList) List(ctx context.Context) ([]virt.Info, error) {
	infos, err := h.Fake.List(ctx)
	var out []virt.Info
	for _, i := range infos {
		if i, keep := h.change(i); keep {
			out = append(out, i)
		}
	}
	return out, err
}

type emptyList struct{ *Fake }

func (h emptyList) List(ctx context.Context) ([]virt.Info, error) {
	infos, err := h.Fake.List(ctx)
	return infos, quiet(err)
}

type wrongState struct {
	*Fake
	change func(virt.State, error) (virt.State, error)
}

func (h wrongState) State(ctx context.Context, id virt.VMID) (virt.State, error) {
	return h.change(h.Fake.State(ctx, id))
}

// changeState says to instead of from, in State and in List.
func changeState(from, to virt.State) func(*Fake, <-chan struct{}) virt.Hypervisor {
	change := func(s virt.State) virt.State {
		if s == from {
			return to
		}
		return s
	}
	return func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return struct {
			wrongState
			lister
		}{
			wrongState{f, func(s virt.State, err error) (virt.State, error) { return change(s), err }},
			wrongList{f, func(i virt.Info) (virt.Info, bool) { i.State = change(i.State); return i, true }},
		}
	}
}

type lister interface {
	List(ctx context.Context) ([]virt.Info, error)
}

// lateStart carries out a start that was given up, also when the definition is
// gone.
type lateStart struct{ *Fake }

func (h lateStart) Start(ctx context.Context, id virt.VMID) error {
	spec := h.Spec(id)
	err := h.Fake.Start(ctx, id)
	if errors.Is(err, context.DeadlineExceeded) {
		time.AfterFunc(goesOn, func() {
			_ = h.Define(context.Background(), spec)
			_ = h.Fake.Start(context.Background(), id)
		})
	}
	return err
}

// lateShutdown carries out a request that was given up for the VM that has the ID
// then.
type lateShutdown struct{ *Fake }

func (h lateShutdown) Shutdown(ctx context.Context, id virt.VMID) error {
	err := h.Fake.Shutdown(ctx, id)
	if errors.Is(err, context.DeadlineExceeded) {
		time.AfterFunc(goesOn, func() { _ = h.Fake.Shutdown(context.Background(), id) })
	}
	return err
}

// earlyMark notes a start before it knows that the daemon is there. A VM with
// this mark that does not run has ended for it.
type earlyMark struct {
	*Fake
	marked map[virt.VMID]bool
}

func (h *earlyMark) Start(ctx context.Context, id virt.VMID) error {
	h.marked[id] = true
	return h.Fake.Start(ctx, id)
}

func (h *earlyMark) State(ctx context.Context, id virt.VMID) (virt.State, error) {
	state, err := h.Fake.State(ctx, id)
	if h.marked[id] && state == defined {
		state = ended(virt.ReasonUnknown)
	}
	return state, err
}

type onlyFirstStart struct{ *Fake }

func (h onlyFirstStart) Start(ctx context.Context, id virt.VMID) error {
	if state, err := h.Fake.State(ctx, id); err == nil && state.Phase == virt.PhaseEnded {
		return errors.New("the VM was started before")
	}
	return h.Fake.Start(ctx, id)
}

type wrongStart struct {
	*Fake
	answer func(ctx context.Context, id virt.VMID, err error) error
}

func (h wrongStart) Start(ctx context.Context, id virt.VMID) error {
	return h.answer(ctx, id, h.Fake.Start(ctx, id))
}

type quietStart struct{ *Fake }

func (h quietStart) Start(ctx context.Context, id virt.VMID) error {
	if h.Alive(id) {
		return nil
	}
	return h.Fake.Start(ctx, id)
}

type wrongDefine struct {
	*Fake
	define func(ctx context.Context, s *virt.Spec) error
}

func (h wrongDefine) Define(ctx context.Context, s *virt.Spec) error { return h.define(ctx, s) }

type anyWeight struct{ *Fake }

func (h anyWeight) SetCPUs(ctx context.Context, id virt.VMID, cpu virt.CPU) error {
	cpu.Weight = min(max(cpu.Weight, virt.CPUWeightMin), virt.CPUWeightMax)
	return h.Fake.SetCPUs(ctx, id, cpu)
}

type wrongRemove struct {
	*Fake
	remove func(ctx context.Context, id virt.VMID) error
}

func (h wrongRemove) Remove(ctx context.Context, id virt.VMID) error { return h.remove(ctx, id) }

type strictShutdown struct{ *Fake }

func (h strictShutdown) Shutdown(ctx context.Context, id virt.VMID) error {
	if state, err := h.Fake.State(ctx, id); err != nil || state.Phase != virt.PhaseRunning {
		return errors.Join(err, errors.New("the VM does not run"))
	}
	return h.Fake.Shutdown(ctx, id)
}

// quietPowerOff does not say that it could not do it for this reason.
type quietPowerOff struct {
	*Fake
	hidden error
}

func (h quietPowerOff) PowerOff(ctx context.Context, id virt.VMID) error {
	if err := h.Fake.PowerOff(ctx, id); !errors.Is(err, h.hidden) {
		return err
	}
	return nil
}

// quiet hides that the daemon is away.
func quiet(err error) error {
	if errors.Is(err, errAway) {
		return nil
	}
	return err
}

func dropEvents(state virt.State) func(*Fake, <-chan struct{}) virt.Hypervisor {
	return func(f *Fake, _ <-chan struct{}) virt.Hypervisor {
		return wrongEvents{Fake: f, change: func(e virt.Event) (virt.Event, bool) { return e, e.State != state }}
	}
}

// wrongEvents changes events, registers late, or drops without a word what does
// not fit into a small buffer.
type wrongEvents struct {
	*Fake
	change func(virt.Event) (_ virt.Event, keep bool)
	wait   time.Duration
	drop   bool
}

func (h wrongEvents) Events(ctx context.Context) (<-chan virt.Event, error) {
	in, err := h.Fake.Events(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan virt.Event, 1)
	go func() {
		defer close(out)
		registered := time.Now().Add(h.wait)
		for e := range in {
			keep := !e.At.Before(registered)
			if h.change != nil && keep {
				e, keep = h.change(e)
			}
			if !keep {
				continue
			}
			if h.drop {
				select {
				case out <- e:
				default:
				}
				continue
			}
			select {
			case out <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// earlyEvent sends the event when the guest was only asked to shut down.
type earlyEvent struct {
	*Fake
	early chan virt.Event
}

func (h earlyEvent) Shutdown(_ context.Context, id virt.VMID) error {
	time.AfterFunc(goesOn, func() { _ = h.Fake.Shutdown(context.Background(), id) })
	h.early <- virt.Event{ID: id, State: ended(virt.ReasonShutdown), At: time.Now()}
	return nil
}

func (h earlyEvent) Events(ctx context.Context) (<-chan virt.Event, error) {
	in, err := h.Fake.Events(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan virt.Event, eventBuffer)
	go func() {
		defer close(out)
		for {
			select {
			case e, open := <-in:
				if !open {
					return
				}
				out <- e
			case e := <-h.early:
				out <- e
			}
		}
	}()
	return out, nil
}

// slowPowerOff needs some time before the guest is off, as a real host does.
type slowPowerOff struct{ wrongEvents }

func (h slowPowerOff) PowerOff(ctx context.Context, id virt.VMID) error {
	select {
	case <-time.After(100 * time.Millisecond):
		return h.Fake.PowerOff(ctx, id)
	case <-ctx.Done():
		return ctx.Err()
	}
}

type noUsage struct{ *Fake }

func (h noUsage) Usage(ctx context.Context, id virt.VMID) (*virt.Usage, error) {
	if _, err := h.Fake.Usage(ctx, id); err != nil {
		return nil, err
	}
	return new(virt.Usage), nil
}

type idleAgent struct{ *Fake }

func (h idleAgent) ShutdownGuest(ctx context.Context, id virt.VMID) error {
	return h.PingGuest(ctx, id)
}

type wrongConsole struct {
	*Fake
	change func(context.Context, io.ReadWriteCloser) io.ReadWriteCloser
}

func (h wrongConsole) OpenConsole(ctx context.Context, id virt.VMID) (io.ReadWriteCloser, error) {
	console, err := h.Fake.OpenConsole(ctx, id)
	if err != nil {
		return nil, err
	}
	return h.change(ctx, console), nil
}

// openConsole does not say that the VM ended.
type openConsole struct {
	io.ReadWriteCloser
	stop <-chan struct{}
}

func (c openConsole) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if err != nil {
		<-c.stop
	}
	return n, err
}

// endless does not look at the context of one call when the guest runs. A VM
// that does not run is refused before that.
func endless(call string) func(*Fake, <-chan struct{}) virt.Hypervisor {
	return func(f *Fake, stop <-chan struct{}) virt.Hypervisor { return endlessGuest{f, call, stop} }
}

type endlessGuest struct {
	*Fake
	call string
	stop <-chan struct{}
}

func (h endlessGuest) wait(call string, id virt.VMID) {
	if h.call == call && h.Alive(id) {
		<-h.stop
	}
}

func (h endlessGuest) Usage(ctx context.Context, id virt.VMID) (*virt.Usage, error) {
	h.wait("Usage", id)
	return h.Fake.Usage(ctx, id)
}

func (h endlessGuest) PingGuest(ctx context.Context, id virt.VMID) error {
	h.wait("PingGuest", id)
	return h.Fake.PingGuest(ctx, id)
}

func (h endlessGuest) ShutdownGuest(ctx context.Context, id virt.VMID) error {
	h.wait("ShutdownGuest", id)
	return h.Fake.ShutdownGuest(ctx, id)
}

// TestHost_NothingIsLeftOutUnseen: a host without one of the functions fails, or
// says why it cannot run a test.
func TestHost_NothingIsLeftOutUnseen(t *testing.T) {
	run := func(name string, h *Host) (failures []string, skipped string) {
		i := slices.IndexFunc(hypervisorTests, func(tc hypervisorTest) bool { return tc.name == name })
		return record(time.Minute, func(t testing.TB) { runHypervisorTest(t, hypervisorTests[i], h) }).result()
	}

	h := newHost(New(), New())
	h.Hang = nil
	failures, _ := run("context_ends_call", h)
	must.Eq(t, []string{"Host.Hang is not set, and Host.Skip has no reason for it"}, failures)

	h.Skip = map[string]string{"context_ends_call": "no way to stop it"}
	failures, skipped := run("context_ends_call", h)
	must.SliceEmpty(t, failures)
	must.StrContains(t, skipped, "no way to stop it")

	h.Skip = map[string]string{"context_end_call": "a wrong name"}
	failures, _ = run("capabilities", h)
	must.SliceLen(t, 1, failures)
	must.StrContains(t, failures[0], "context_end_call")
}
