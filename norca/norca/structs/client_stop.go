// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import "time"

// clientStopReserve is how long a client may take for each step of a stop after the kill_timeout
// of its tasks: the executor waits that long for the end of a process that it killed. Without
// it, only heartbeat_grace is left for the work of the client, and that is for the network. A host
// that stands still for longer, or a process that waits for a dead disk, is not covered.
const clientStopReserve = 15 * time.Second

// ClientStopTimes are the times with which a client stops an allocation by itself when it is cut
// off from the servers.
type ClientStopTimes struct {
	// After is stop_after_client_disconnect.
	After time.Duration

	// Stop is how long the end of the tasks takes then.
	Stop time.Duration
}

// clientStopTimes returns the times of the job of the allocation, and false when its client does
// not stop it by itself.
func (a *Allocation) clientStopTimes() (ClientStopTimes, bool) {
	tg := a.Job.LookupTaskGroup(a.TaskGroup)
	if tg == nil || tg.StopAfterClientDisconnect == nil || *tg.StopAfterClientDisconnect == 0 {
		return ClientStopTimes{}, false
	}
	return ClientStopTimes{After: *tg.StopAfterClientDisconnect, Stop: tg.stopTime()}, true
}

// longer returns the longer one of each of the times. Those of o count when it is not nil.
func (t ClientStopTimes) longer(o *ClientStopTimes) ClientStopTimes {
	if o == nil {
		return t
	}
	return ClientStopTimes{After: max(t.After, o.After), Stop: max(t.Stop, o.Stop)}
}

// ClientStopAfter returns the ClientStop of the allocation after the servers changed it to the
// update: the client may be cut off, and stop it with the times of a job that it had before.
func (a *Allocation) ClientStopAfter(update *Allocation) *ClientStopTimes {
	if update.Job == nil || a.Job == update.Job || a.ServerTerminalStatus() {
		return a.ClientStop
	}
	had, stops := a.clientStopTimes()
	if !stops && a.ClientStop == nil {
		return nil
	}
	tg := update.Job.LookupTaskGroup(update.TaskGroup)
	if tg == nil || tg.MaxClientDisconnect != nil {
		return nil // the job lets another one run beside it
	}
	had = had.longer(a.ClientStop)
	if has, _ := update.clientStopTimes(); has.longer(&had) == has {
		return nil
	}
	return &had
}
