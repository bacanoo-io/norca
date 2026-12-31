// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"testing"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

func TestState_Table(t *testing.T) {
	says := func(state golibvirt.DomainState, reason int) *answer {
		return &answer{uuid: "u", state: state, reason: int32(reason), ours: true, meta: &metadata{Boot: "now"}}
	}
	off := says(golibvirt.DomainShutoff, 0)
	ran := &proof{UUID: "u", Boot: "now", Started: true, PID: 7}
	waits := &proof{UUID: "u", Boot: "now"}
	over := &proof{UUID: "u", Boot: "now", Started: true, PID: 7, Ended: true, Reason: virt.ReasonShutdown}
	with := func(p proof, change func(*proof)) *proof { change(&p); return &p }
	phase := func(p virt.Phase) virt.State { return virt.State{Phase: p} }
	restarted := virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonHostRestart}

	for name, tc := range map[string]struct {
		a    *answer
		e    evidence
		exp  virt.State
		lost bool
	}{
		"no state":                      {says(golibvirt.DomainNostate, 0), evidence{proof: ran}, virt.State{}, false},
		"no state, nothing written":     {says(golibvirt.DomainNostate, 0), evidence{}, virt.State{}, false},
		"running":                       {says(golibvirt.DomainRunning, 0), evidence{proof: ran, alive: true}, phase(virt.PhaseRunning), false},
		"running, nothing written":      {says(golibvirt.DomainRunning, 0), evidence{alive: true}, phase(virt.PhaseRunning), false},
		"shutting down":                 {says(golibvirt.DomainShutdown, 0), evidence{proof: ran, alive: true}, phase(virt.PhaseRunning), false},
		"paused":                        {says(golibvirt.DomainPaused, int(golibvirt.DomainPausedUser)), evidence{proof: ran}, phase(virt.PhasePaused), false},
		"no space":                      {says(golibvirt.DomainPaused, int(golibvirt.DomainPausedIoerror)), evidence{proof: ran}, phase(virt.PhaseNoSpace), false},
		"starting up":                   {says(golibvirt.DomainPaused, int(golibvirt.DomainPausedStartingUp)), evidence{proof: ran}, virt.State{}, false},
		"crashed, QEMU is there":        {says(golibvirt.DomainCrashed, 0), evidence{proof: ran, alive: true}, virt.State{}, false},
		"off, never started":            {off, evidence{proof: waits}, phase(virt.PhaseDefined), false},
		"off after it ran":              {off, evidence{proof: ran}, phase(virt.PhaseEnded), true},
		"off, but QEMU is there":        {off, evidence{proof: ran, alive: true}, virt.State{}, false},
		"off, the end is known":         {off, evidence{proof: over}, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown}, false},
		"off, a start goes on":          {off, evidence{proof: ran, starting: true}, virt.State{}, false},
		"off, nothing written":          {off, evidence{}, phase(virt.PhaseEnded), true},
		"off, of another definition":    {off, evidence{proof: with(*over, func(p *proof) { p.UUID = "v" })}, phase(virt.PhaseEnded), true},
		"off since a restart":           {off, evidence{proof: with(*ran, func(p *proof) { p.Boot = "old" })}, restarted, false},
		"ended before a restart":        {off, evidence{proof: with(*over, func(p *proof) { p.Boot = "old" })}, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown}, false},
		"no answer, QEMU is there":      {nil, evidence{proof: ran, alive: true}, virt.State{}, false},
		"no answer, QEMU is gone":       {nil, evidence{proof: ran}, phase(virt.PhaseEnded), true},
		"no answer, nothing written":    {nil, evidence{}, virt.State{}, false},
		"no answer, never started":      {nil, evidence{proof: waits}, virt.State{}, false},
		"no answer, no number of QEMU":  {nil, evidence{proof: with(*ran, func(p *proof) { p.PID = 0 })}, virt.State{}, false},
		"no answer, ran at a restart":   {nil, evidence{proof: with(*ran, func(p *proof) { p.Boot = "old" })}, restarted, false},
		"no answer, defined at restart": {nil, evidence{proof: with(*waits, func(p *proof) { p.Boot = "old" })}, virt.State{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			tc.e.boot = "now"
			state, lost := judge(tc.a, tc.e)
			must.Eq(t, tc.exp, state)
			must.Eq(t, tc.lost, lost)
		})
	}

	old := *off
	old.meta = &metadata{Boot: "old"}
	state, lost := judge(&old, evidence{boot: "now"})
	must.Eq(t, restarted, state, must.Sprint("nothing written, and defined before a restart"))
	must.False(t, lost)
}

func TestEndReason(t *testing.T) {
	for _, tc := range []struct {
		reason golibvirt.DomainShutoffReason
		clues  clues
		exp    virt.Reason
	}{
		{golibvirt.DomainShutoffShutdown, clues{}, virt.ReasonShutdown},
		{golibvirt.DomainShutoffShutdown, clues{byHost: true}, virt.ReasonPowerOff},
		{golibvirt.DomainShutoffDestroyed, clues{}, virt.ReasonPowerOff},
		{golibvirt.DomainShutoffDestroyed, clues{byHost: true}, virt.ReasonPowerOff},
		{golibvirt.DomainShutoffDaemon, clues{byDaemon: true}, virt.ReasonPowerOff},
		{golibvirt.DomainShutoffUnknown, clues{byDaemon: true, said: golibvirt.DomainShutoffDaemon}, virt.ReasonPowerOff},
		{golibvirt.DomainShutoffCrashed, clues{said: golibvirt.DomainShutoffShutdown}, virt.ReasonCrashed},
		{golibvirt.DomainShutoffCrashed, clues{}, virt.ReasonCrashed},
		{golibvirt.DomainShutoffCrashed, clues{forMemory: true}, virt.ReasonOutOfMemory},
		// What libvirt says if QEMU ended while its daemon was away.
		{golibvirt.DomainShutoffCrashed, clues{byHost: true}, virt.ReasonPowerOff},
		{golibvirt.DomainShutoffUnknown, clues{byHost: true}, virt.ReasonPowerOff},
		// The guest or a program of the host, and nobody can say any more which.
		{golibvirt.DomainShutoffShutdown, clues{bySomebody: true}, virt.ReasonUnknown},
		{golibvirt.DomainShutoffUnknown, clues{bySomebody: true, said: golibvirt.DomainShutoffShutdown}, virt.ReasonUnknown},
		{golibvirt.DomainShutoffCrashed, clues{bySomebody: true}, virt.ReasonPowerOff},
		{golibvirt.DomainShutoffFailed, clues{}, virt.ReasonFailed},
		{golibvirt.DomainShutoffUnknown, clues{}, virt.ReasonUnknown},
		{golibvirt.DomainShutoffUnknown, clues{forMemory: true}, virt.ReasonOutOfMemory},
		{golibvirt.DomainShutoffSaved, clues{}, virt.ReasonUnknown},
	} {
		must.Eq(t, tc.exp, endReason(tc.reason, tc.clues), must.Sprintf("reason %d %+v", tc.reason, tc.clues))
	}
}
