// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package virt has the interfaces between the VM driver and what runs the VMs
// of a host: Hypervisor, DiskFormat and HostNetwork.
//
// They are made so that a second hypervisor, also one on Windows, needs no
// change here. So nothing in this package is a type of libvirt, XML, a rule for
// paths of one system or the number of a process, and the package needs only
// the standard library.
package virt

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound says that the hypervisor has no VM with this ID.
var ErrNotFound = errors.New("no such VM")

// Hypervisor runs the VMs of one host. All calls end with their context.
//
// A call whose context has ended before does nothing and returns an error. If
// the context ends during a call, the error does not say if the host still did
// the work, or will do it later. The caller reads the state and does not repeat
// the call blindly.
//
// What is done later is done only to the VM that had this ID at the time of the
// call. Each start of a task has the same ID, so after Remove and a new Define the
// next VM is not ended or changed by it.
//
// virttest.RunHypervisorTests is the contract as tests. A new implementation is
// ready when it passes them.
type Hypervisor interface {
	// Name is the value of "hypervisor" in a job, for example "qemu".
	Name() string

	// Capabilities says what this host can do, and if it can run VMs at all. It is
	// an error if the hypervisor does not answer.
	Capabilities(ctx context.Context) (*Capabilities, error)

	// Define makes a VM that does not run yet. It replaces a VM with the same ID
	// that does not run, and refuses it if that one runs.
	Define(ctx context.Context, vm *Spec) error

	// Start starts a VM that was defined, or one that ended. A VM that runs
	// already is an error. If the host cannot start it, it is ended with
	// ReasonFailed. If the call does not reach the hypervisor, the VM stays as it
	// was. So an implementation that keeps a mark for a start connects first, and
	// then writes the mark.
	Start(ctx context.Context, id VMID) error

	// Shutdown asks the guest to shut down and does not wait for it. A guest can
	// miss the request, for example while it boots, so it can be sent again. It is
	// no error if the VM does not run.
	Shutdown(ctx context.Context, id VMID) error

	// PowerOff turns the VM off. After it returned without an error, the guest
	// does not run and cannot write any more. So it is no error if the VM does not
	// run, or if there is none.
	PowerOff(ctx context.Context, id VMID) error

	// Remove deletes the definition of a VM and what the hypervisor keeps for it,
	// but not its disks. A VM that runs is refused. It is no error if there is none.
	// After it returned without an error, a start that was given up before cannot
	// run the guest any more.
	Remove(ctx context.Context, id VMID) error

	// List returns the VMs that belong to this node, also those that the client
	// does not know. If it cannot see all of them, it returns an error.
	List(ctx context.Context) ([]Info, error)

	// State says PhaseEnded only when the guest cannot write any more, and
	// PhaseUnknown when in doubt. With an error the phase is always PhaseUnknown.
	// The error is ErrNotFound if the host answers and has no such VM, neither a
	// definition nor a guest.
	//
	// A caller that started a VM and then finds it with PhaseDefined, or not at
	// all, knows that it ended and that nobody saw why. Somebody defined it again
	// or removed it past the caller.
	//
	// This holds only for a start that returned without an error. After one that
	// was given up, neither PhaseDefined nor PhaseEnded is an end, because the host
	// can still carry it out. Only Remove without an error makes sure that it does
	// not.
	State(ctx context.Context, id VMID) (State, error)

	// Events sends each change of the state of a VM from now on, until ctx ends.
	// Then the channel is closed. It is also closed when events can be missing, for
	// example because the connection broke or nobody read them. The caller then
	// calls Events again and compares with List after that.
	Events(ctx context.Context) (<-chan Event, error)
}

// The next interfaces are for what not every hypervisor has. The driver finds
// them by a type assertion. If a feature is in Capabilities, the hypervisor has
// the interface for it. All of them return ErrNotFound if there is no such VM.

// Meter measures what a running VM uses.
type Meter interface {
	Usage(ctx context.Context, id VMID) (*Usage, error)
}

// Consoler opens the serial console of a running VM (FeatureConsole).
type Consoler interface {
	// OpenConsole returns the console. The context is for the opening only.
	// Reading ends with an error or io.EOF when the VM ends. A VM has one console:
	// the caller closes it before it opens another one.
	OpenConsole(ctx context.Context, id VMID) (io.ReadWriteCloser, error)
}

// GuestAgent talks to a program in the guest (FeatureGuestAgent), in a VM that
// was defined with Spec.GuestAgent.
type GuestAgent interface {
	// PingGuest returns nil if the agent answered.
	PingGuest(ctx context.Context, id VMID) error
	// ShutdownGuest asks the agent to shut the guest down and does not wait for
	// the end.
	ShutdownGuest(ctx context.Context, id VMID) error
}

// CPUSetter changes weight and cores of a VM, also while it runs.
type CPUSetter interface {
	SetCPUs(ctx context.Context, id VMID, cpu CPU) error
}

// Phase is where a VM is in its life.
type Phase int

const (
	// PhaseUnknown: nobody can say it now. It is never an end.
	PhaseUnknown Phase = iota
	// PhaseDefined: it does not run and was not started since it was defined. If
	// the hypervisor cannot tell this from an end, it says PhaseEnded.
	PhaseDefined
	// PhaseRunning: the VM runs. The guest can still be booting.
	PhaseRunning
	// PhasePaused: the guest stands still and can go on.
	PhasePaused
	// PhaseNoSpace: the guest stands still because its disk has no space on the
	// host. It goes on when there is space again.
	PhaseNoSpace
	// PhaseEnded: the guest ended and cannot write any more.
	PhaseEnded
)

func (p Phase) String() string {
	switch p {
	case PhaseDefined:
		return "defined"
	case PhaseRunning:
		return "running"
	case PhasePaused:
		return "paused"
	case PhaseNoSpace:
		return "no space"
	case PhaseEnded:
		return "ended"
	default:
		return "unknown"
	}
}

// Reason is why a VM ended.
type Reason int

const (
	// ReasonUnknown: the VM ended and nobody saw why. This is not a success.
	ReasonUnknown Reason = iota
	// ReasonShutdown: the guest shut down, by itself or because it was asked.
	ReasonShutdown
	// ReasonPowerOff: the host turned the VM off.
	ReasonPowerOff
	// ReasonCrashed: the guest crashed.
	ReasonCrashed
	// ReasonOutOfMemory: the host ended the VM because it was over its limit of
	// memory.
	ReasonOutOfMemory
	// ReasonFailed: the hypervisor could not start the VM or go on with it.
	ReasonFailed
	// ReasonHostRestart: the host started again and the VM did not. A VM that ran
	// at that time always has this reason. One that had ended before can have it
	// too, if its own reason was lost.
	ReasonHostRestart
)

func (r Reason) String() string {
	switch r {
	case ReasonShutdown:
		return "shutdown"
	case ReasonPowerOff:
		return "power off"
	case ReasonCrashed:
		return "crashed"
	case ReasonOutOfMemory:
		return "out of memory"
	case ReasonFailed:
		return "failed"
	case ReasonHostRestart:
		return "host restart"
	default:
		return "unknown"
	}
}

// State is the phase of a VM. Reason has a meaning only with PhaseEnded.
type State struct {
	Phase  Phase
	Reason Reason
}

// Event is a new state of a VM. At is the time when the host saw it.
type Event struct {
	ID    VMID
	State State
	At    time.Time
}

// Info is a VM in the list of a host. What Hypervisor.State promises holds for
// its State too.
type Info struct {
	ID    VMID
	Owner Owner
	State State
}

// Usage is what a running VM uses. The two values of the guest are 0 if the
// guest does not report them.
type Usage struct {
	CPUTime         time.Duration
	HostBytes       uint64
	GuestUsedBytes  uint64
	GuestTotalBytes uint64
}

// Feature is something that not every hypervisor or host has.
type Feature string

const (
	FeatureConsole    Feature = "console"
	FeatureGuestAgent Feature = "guest_agent"
	FeatureUEFI       Feature = "uefi"
)

// Capabilities is what the hypervisor of a host can do.
type Capabilities struct {
	Version string

	// Healthy says if a VM may start here. If not, Problem is one sentence that
	// says why and what to do.
	Healthy bool
	Problem string

	// Attributes become attributes of the node, below "driver.vm.".
	Attributes map[string]string
	Features   map[Feature]bool

	// Options has the allowed values of each key of Spec.Options, the newest one
	// first.
	Options map[string][]string
}

// OtherNodes finds VMs that Norca made on this host under another node ID. A client gets a
// new ID when its state is lost, and List does not have its old VMs then. Nobody would ever
// see them.
type OtherNodes interface {
	ListOthers(ctx context.Context) ([]Info, error)
}
