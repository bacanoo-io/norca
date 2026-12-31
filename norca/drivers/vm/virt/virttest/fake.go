// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package virttest has fakes for the interfaces of virt, and RunHypervisorTests,
// the tests that every hypervisor passes.
package virttest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

var (
	_ virt.Hypervisor = (*Fake)(nil)
	_ virt.Meter      = (*Fake)(nil)
	_ virt.Consoler   = (*Fake)(nil)
	_ virt.GuestAgent = (*Fake)(nil)
	_ virt.CPUSetter  = (*Fake)(nil)
	_ virt.OtherNodes = (*Fake)(nil)
)

// errAway is the answer while the daemon is away.
var errAway = errors.New("the daemon is away")

// eventBuffer is how many events a reader can leave unread.
const eventBuffer = 64

// Fake is a hypervisor in memory. Its guests answer at once, and they end only
// when a call or the test says so. A VM with a disk that has no path can be
// defined, but its start fails.
type Fake struct {
	*faults

	mu           sync.Mutex
	away         bool
	deaf         bool
	capabilities *virt.Capabilities
	vms          map[virt.VMID]*machine
	readers      map[*reader]bool
	others       []virt.Info
}

type machine struct {
	spec    *virt.Spec
	state   virt.State
	console *console
}

// runs says if the guest is there, also if it stands still.
func (m *machine) runs() bool {
	return m.state.Phase != virt.PhaseDefined && m.state.Phase != virt.PhaseEnded
}

// reader is one caller of Events.
type reader struct {
	events chan virt.Event
	stop   func() bool // ends the watch of its context
}

// New returns a host without VMs that can do everything.
func New() *Fake {
	return &Fake{
		faults: newFaults(reflect.TypeFor[virt.Hypervisor](), reflect.TypeFor[virt.Meter](),
			reflect.TypeFor[virt.Consoler](), reflect.TypeFor[virt.GuestAgent](), reflect.TypeFor[virt.CPUSetter](),
			reflect.TypeFor[virt.OtherNodes]()),
		capabilities: &virt.Capabilities{
			Version:    "2.0",
			Healthy:    true,
			Attributes: map[string]string{"fake.version": "2.0"},
			Features:   map[virt.Feature]bool{virt.FeatureConsole: true, virt.FeatureGuestAgent: true, virt.FeatureUEFI: true},
			Options:    map[string][]string{"machine": {"fake-2.0", "fake-1.0"}},
		},
		vms:     map[virt.VMID]*machine{},
		readers: map[*reader]bool{},
	}
}

// Lose lets the daemon go away: each call fails at once, and the readers of
// events are cut off. The VMs go on.
func (f *Fake) Lose() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.away = true
	for r := range f.readers {
		f.cut(r)
	}
}

// Return lets the daemon come back. The events in between are lost.
func (f *Fake) Return() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.away = false
}

// Reboot starts the host again. The definitions stay, no guest runs, and nobody
// knows any more why a VM had ended before.
func (f *Fake) Reboot() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for r := range f.readers {
		f.cut(r)
	}
	for _, vm := range f.vms {
		if vm.state.Phase != virt.PhaseDefined {
			f.set(vm, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonHostRestart})
		}
	}
}

// End lets the guest end by itself. While the daemon is away nobody sees why, so
// the reason is ReasonUnknown then.
func (f *Fake) End(id virt.VMID, reason virt.Reason) {
	f.SetState(id, virt.State{Phase: virt.PhaseEnded, Reason: reason})
}

// SetState gives a VM a state, for example PhaseNoSpace, with its event.
func (f *Fake) SetState(id virt.VMID, state virt.State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vm := f.vms[id]
	if vm == nil {
		panic(fmt.Sprintf("virttest: this fake has no VM %q", id))
	}
	if f.away {
		state.Reason = virt.ReasonUnknown
	}
	f.set(vm, state)
}

// IgnoreShutdown lets the guests take each request to shut down and go on.
func (f *Fake) IgnoreShutdown() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deaf = true
}

// SetCapabilities changes what Capabilities returns.
func (f *Fake) SetCapabilities(c *virt.Capabilities) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.capabilities = cloneCapabilities(c)
}

// Spec returns the definition of a VM, or nil if there is none.
func (f *Fake) Spec(id virt.VMID) *virt.Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	if vm := f.vms[id]; vm != nil {
		return cloneSpec(vm.spec)
	}
	return nil
}

// Alive says if the guest runs, whatever the daemon says. A guest that stands
// still is alive.
func (f *Fake) Alive(id virt.VMID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	vm := f.vms[id]
	return vm != nil && vm.runs()
}

// Console returns the side of the guest of the console that is open now. It is
// nil if none is open. Writing waits until the other side reads.
func (f *Fake) Console(id virt.VMID) io.ReadWriter {
	f.mu.Lock()
	defer f.mu.Unlock()
	if vm := f.vms[id]; vm != nil && vm.console != nil {
		return vm.console.guest
	}
	return nil
}

func (f *Fake) Name() string { return "fake" }

func (f *Fake) Capabilities(ctx context.Context) (*virt.Capabilities, error) {
	return locked(ctx, f, "Capabilities", func() (*virt.Capabilities, error) {
		return cloneCapabilities(f.capabilities), nil
	})
}

func (f *Fake) Define(ctx context.Context, spec *virt.Spec) error {
	return f.locked(ctx, "Define", func() error {
		if err := checkWeight(spec.CPU); err != nil {
			return err
		}
		if old := f.vms[spec.ID]; old != nil && old.runs() {
			return fmt.Errorf("the VM %s runs", spec.ID)
		}
		f.vms[spec.ID] = &machine{spec: cloneSpec(spec), state: virt.State{Phase: virt.PhaseDefined}}
		return nil
	})
}

func (f *Fake) Start(ctx context.Context, id virt.VMID) error {
	return f.locked(ctx, "Start", func() error {
		vm, err := f.vm(id)
		if err != nil {
			return err
		}
		if vm.runs() {
			return fmt.Errorf("the VM %s runs already", id)
		}
		if slices.ContainsFunc(vm.spec.Disks, func(d virt.Disk) bool { return d.Path == "" }) {
			f.set(vm, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonFailed})
			return fmt.Errorf("the VM %s has a disk without a path", id)
		}
		f.set(vm, virt.State{Phase: virt.PhaseRunning})
		return nil
	})
}

func (f *Fake) Shutdown(ctx context.Context, id virt.VMID) error {
	return f.locked(ctx, "Shutdown", func() error {
		vm, err := f.vm(id)
		if err != nil {
			return err
		}
		f.shutdown(vm)
		return nil
	})
}

func (f *Fake) PowerOff(ctx context.Context, id virt.VMID) error {
	return f.locked(ctx, "PowerOff", func() error {
		if vm := f.vms[id]; vm != nil && vm.runs() {
			f.set(vm, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff})
		}
		return nil
	})
}

func (f *Fake) Remove(ctx context.Context, id virt.VMID) error {
	return f.locked(ctx, "Remove", func() error {
		if vm := f.vms[id]; vm != nil && vm.runs() {
			return fmt.Errorf("the VM %s runs", id)
		}
		delete(f.vms, id)
		return nil
	})
}

func (f *Fake) List(ctx context.Context) ([]virt.Info, error) {
	return locked(ctx, f, "List", func() ([]virt.Info, error) {
		infos := make([]virt.Info, 0, len(f.vms))
		for id, vm := range f.vms {
			infos = append(infos, virt.Info{ID: id, Owner: vm.spec.Owner, State: vm.state})
		}
		slices.SortFunc(infos, func(a, b virt.Info) int { return cmp.Compare(a.ID, b.ID) })
		return infos, nil
	})
}

// SetOthers sets the VMs of another node ID on this host.
func (f *Fake) SetOthers(vms ...virt.Info) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.others = vms
}

func (f *Fake) ListOthers(ctx context.Context) ([]virt.Info, error) {
	return locked(ctx, f, "ListOthers", func() ([]virt.Info, error) { return slices.Clone(f.others), nil })
}

func (f *Fake) State(ctx context.Context, id virt.VMID) (virt.State, error) {
	return locked(ctx, f, "State", func() (virt.State, error) {
		vm, err := f.vm(id)
		if err != nil {
			return virt.State{}, err
		}
		return vm.state, nil
	})
}

func (f *Fake) Events(ctx context.Context) (<-chan virt.Event, error) {
	return locked(ctx, f, "Events", func() (<-chan virt.Event, error) {
		r := &reader{events: make(chan virt.Event, eventBuffer)}
		f.readers[r] = true
		r.stop = context.AfterFunc(ctx, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.cut(r)
		})
		return r.events, nil
	})
}

// Usage returns fixed values: the guest uses half of its memory.
func (f *Fake) Usage(ctx context.Context, id virt.VMID) (*virt.Usage, error) {
	return locked(ctx, f, "Usage", func() (*virt.Usage, error) {
		vm, err := f.running(id)
		if err != nil {
			return nil, err
		}
		memory := uint64(vm.spec.MemoryBytes)
		return &virt.Usage{CPUTime: time.Second, HostBytes: memory, GuestUsedBytes: memory / 2, GuestTotalBytes: memory}, nil
	})
}

func (f *Fake) OpenConsole(ctx context.Context, id virt.VMID) (io.ReadWriteCloser, error) {
	return locked(ctx, f, "OpenConsole", func() (io.ReadWriteCloser, error) {
		vm, err := f.running(id)
		if err != nil {
			return nil, err
		}
		if vm.console != nil {
			return nil, fmt.Errorf("the console of the VM %s is in use", id)
		}
		host, guest := net.Pipe()
		vm.console = &console{Conn: host, guest: guest, closed: func(c *console) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if vm.console == c {
				vm.console = nil
			}
		}}
		return vm.console, nil
	})
}

func (f *Fake) PingGuest(ctx context.Context, id virt.VMID) error {
	return f.locked(ctx, "PingGuest", func() error {
		_, err := f.agent(id)
		return err
	})
}

func (f *Fake) ShutdownGuest(ctx context.Context, id virt.VMID) error {
	return f.locked(ctx, "ShutdownGuest", func() error {
		vm, err := f.agent(id)
		if err != nil {
			return err
		}
		f.shutdown(vm)
		return nil
	})
}

func (f *Fake) SetCPUs(ctx context.Context, id virt.VMID, cpu virt.CPU) error {
	return f.locked(ctx, "SetCPUs", func() error {
		vm, err := f.vm(id)
		if err != nil {
			return err
		}
		if err := checkWeight(cpu); err != nil {
			return err
		}
		vm.spec.CPU = cloneCPU(cpu)
		return nil
	})
}

// locked is one call to the daemon.
func locked[T any](ctx context.Context, f *Fake, call string, work func() (T, error)) (T, error) {
	return answer(ctx, f.faults, call, func() (T, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.away {
			var none T
			return none, errAway
		}
		return work()
	})
}

func (f *Fake) locked(ctx context.Context, call string, work func() error) error {
	_, err := locked(ctx, f, call, func() (struct{}, error) { return struct{}{}, work() })
	return err
}

// The functions below need f.mu.

func (f *Fake) vm(id virt.VMID) (*machine, error) {
	if vm := f.vms[id]; vm != nil {
		return vm, nil
	}
	return nil, fmt.Errorf("%s: %w", id, virt.ErrNotFound)
}

func (f *Fake) running(id virt.VMID) (*machine, error) {
	vm, err := f.vm(id)
	if err == nil && !vm.runs() {
		return nil, fmt.Errorf("the VM %s does not run", id)
	}
	return vm, err
}

func (f *Fake) agent(id virt.VMID) (*machine, error) {
	vm, err := f.running(id)
	if err == nil && !vm.spec.GuestAgent {
		return nil, fmt.Errorf("the VM %s has no guest agent", id)
	}
	return vm, err
}

func (f *Fake) shutdown(vm *machine) {
	if vm.runs() && !f.deaf {
		f.set(vm, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown})
	}
}

// set changes the state of a VM and tells the readers. One that does not read is
// cut off, so that it can see that events are missing.
func (f *Fake) set(vm *machine, state virt.State) {
	vm.state = state
	if !vm.runs() && vm.console != nil {
		vm.console.guest.Close()
		vm.console = nil
	}
	event := virt.Event{ID: vm.spec.ID, State: state, At: time.Now()}
	for r := range f.readers {
		select {
		case r.events <- event:
		default:
			f.cut(r)
		}
	}
}

// cut ends a reader. A second call does nothing.
func (f *Fake) cut(r *reader) {
	if f.readers[r] {
		delete(f.readers, r)
		r.stop()
		close(r.events)
	}
}

// console is the side of the host.
type console struct {
	net.Conn
	guest  net.Conn
	closed func(*console)
}

func (c *console) Close() error {
	c.closed(c)
	return c.Conn.Close()
}

func checkWeight(cpu virt.CPU) error {
	if cpu.Weight < virt.CPUWeightMin || cpu.Weight > virt.CPUWeightMax {
		return fmt.Errorf("the CPU weight %d is not between %d and %d", cpu.Weight, virt.CPUWeightMin, virt.CPUWeightMax)
	}
	return nil
}

func cloneSpec(s *virt.Spec) *virt.Spec {
	c := *s
	c.CPU = cloneCPU(s.CPU)
	c.Disks = slices.Clone(s.Disks)
	c.Cards = slices.Clone(s.Cards)
	c.Options = maps.Clone(s.Options)
	return &c
}

func cloneCPU(c virt.CPU) virt.CPU {
	c.Dedicated = slices.Clone(c.Dedicated)
	c.Shared = slices.Clone(c.Shared)
	return c
}

func cloneCapabilities(c *virt.Capabilities) *virt.Capabilities {
	clone := *c
	clone.Attributes = maps.Clone(c.Attributes)
	clone.Features = maps.Clone(c.Features)
	clone.Options = maps.Clone(c.Options)
	for key, values := range clone.Options {
		clone.Options[key] = slices.Clone(values)
	}
	return &clone
}
