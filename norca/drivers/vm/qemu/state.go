// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// answer is what libvirt says about a domain.
type answer struct {
	uuid   string
	state  golibvirt.DomainState
	reason int32     // its meaning depends on state
	ours   bool      // it has the element of Norca
	meta   *metadata // nil if it has none, or one that cannot be read
}

// off says that libvirt sees no guest. A domain that crashed and still has its
// QEMU is not off.
func (a *answer) off() bool { return a.state == golibvirt.DomainShutoff }

// evidence is what the host itself says about a VM, past libvirt.
type evidence struct {
	boot     string // the boot ID of the host
	proof    *proof // nil if there is none
	alive    bool   // the QEMU of the proof, or any QEMU with the name of the VM
	starting bool   // a call of this agent starts it now
}

// judge says what is known of a VM. a is nil if libvirt did not answer, or does
// not know the VM. Only two things are an end: libvirt says that the VM is off
// and its QEMU is gone too, or the QEMU that was written down is gone. With
// lost the VM ended, and the caller has to find out why.
func judge(a *answer, e evidence) (state virt.State, lost bool) {
	unknown := virt.State{}
	hostRestart := virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonHostRestart}

	p := e.proof
	if a != nil && p != nil && a.uuid != p.UUID {
		p = nil // it is about another definition
	}
	switch {
	case e.starting:
		return unknown, false
	case a != nil && !a.off():
		return virt.State{Phase: phaseOf(a.state, a.reason)}, false
	case e.alive:
		return unknown, false
	case p == nil && a == nil:
		return unknown, false
	case p == nil && a.meta != nil && a.meta.Boot != e.boot:
		return hostRestart, false
	case p == nil:
		// Nobody can tell this from a VM that did not start yet.
		return virt.State{Phase: virt.PhaseEnded}, true
	case p.Ended:
		return virt.State{Phase: virt.PhaseEnded, Reason: p.Reason}, false
	case p.Boot != e.boot && (p.Started || a != nil):
		return hostRestart, false
	case !p.Started && a != nil:
		return virt.State{Phase: virt.PhaseDefined}, false
	case a != nil || p.PID > 0:
		return virt.State{Phase: virt.PhaseEnded}, true
	}
	return unknown, false
}

// phaseOf is for a domain that is not off.
func phaseOf(state golibvirt.DomainState, reason int32) virt.Phase {
	switch state {
	case golibvirt.DomainRunning, golibvirt.DomainBlocked, golibvirt.DomainShutdown:
		return virt.PhaseRunning
	case golibvirt.DomainPmsuspended:
		return virt.PhasePaused
	case golibvirt.DomainPaused:
		switch golibvirt.DomainPausedReason(reason) {
		case golibvirt.DomainPausedIoerror:
			// The disks have the policy "enospace", so it stands still for no other error.
			return virt.PhaseNoSpace
		case golibvirt.DomainPausedShuttingDown:
			return virt.PhaseRunning
		case golibvirt.DomainPausedStartingUp, golibvirt.DomainPausedUnknown:
			return virt.PhaseUnknown
		}
		return virt.PhasePaused
	}
	return virt.PhaseUnknown
}

// clues are what the host knows about the end of a QEMU, past libvirt.
type clues struct {
	forMemory bool // the kernel ended it for its memory
	byHost    bool // a program of the host ended it, not the guest
	byDaemon  bool // the daemon of libvirt ended it, also after a shutdown by the guest

	// bySomebody: it was the one or the other. Nothing on the host tells which.
	bySomebody bool

	said golibvirt.DomainShutoffReason // what libvirt wrote into the log of the VM
}

// writtenReasons are the words of libvirt in the log.
var writtenReasons = map[string]golibvirt.DomainShutoffReason{
	"shutdown":  golibvirt.DomainShutoffShutdown,
	"destroyed": golibvirt.DomainShutoffDestroyed,
	"crashed":   golibvirt.DomainShutoffCrashed,
	"failed":    golibvirt.DomainShutoffFailed,
	"daemon":    golibvirt.DomainShutoffDaemon,
}

// endReason says why a VM is off. libvirt does not name the memory. It also does
// not say if a program of the host sent a signal to QEMU: it calls that a
// shutdown, or a crash if its daemon was away.
func endReason(reason golibvirt.DomainShutoffReason, c clues) virt.Reason {
	if reason == golibvirt.DomainShutoffUnknown {
		reason = c.said // libvirt forgets it when its daemon restarts
	}
	switch {
	case reason == golibvirt.DomainShutoffDestroyed, reason == golibvirt.DomainShutoffDaemon:
		// The second is a VM that was turned off just when a new daemon took it over, or
		// one that the daemon could not take over.
		return virt.ReasonPowerOff
	case c.forMemory:
		return virt.ReasonOutOfMemory
	case c.bySomebody && reason == golibvirt.DomainShutoffShutdown:
		return virt.ReasonUnknown
	case c.byHost, c.bySomebody:
		return virt.ReasonPowerOff
	case reason == golibvirt.DomainShutoffShutdown:
		return virt.ReasonShutdown
	case reason == golibvirt.DomainShutoffCrashed:
		return virt.ReasonCrashed
	case reason == golibvirt.DomainShutoffFailed:
		return virt.ReasonFailed
	}
	return virt.ReasonUnknown
}

// stoppedReasons has the reason of the state for each detail of the event that a
// domain stopped. In the event libvirt calls a QEMU that was killed "failed", as
// a start that failed. Start itself knows if it failed.
var stoppedReasons = map[golibvirt.DomainEventStoppedDetailType]golibvirt.DomainShutoffReason{
	golibvirt.DomainEventStoppedShutdown:     golibvirt.DomainShutoffShutdown,
	golibvirt.DomainEventStoppedDestroyed:    golibvirt.DomainShutoffDestroyed,
	golibvirt.DomainEventStoppedCrashed:      golibvirt.DomainShutoffCrashed,
	golibvirt.DomainEventStoppedMigrated:     golibvirt.DomainShutoffMigrated,
	golibvirt.DomainEventStoppedSaved:        golibvirt.DomainShutoffSaved,
	golibvirt.DomainEventStoppedFailed:       golibvirt.DomainShutoffCrashed,
	golibvirt.DomainEventStoppedFromSnapshot: golibvirt.DomainShutoffFromSnapshot,
}
