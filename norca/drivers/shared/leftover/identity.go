// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package leftover

// Process names one process, also after it has ended. A PID alone does not: the system gives it
// to another process later, and to any other after a restart of the machine. It is part of the
// saved state of drivers.
type Process struct {
	PID int

	// Started is when the process started, in the unit of the system
	Started int64

	// Boot is the run of the system in which Started counts, where it counts from its start
	Boot string
}

// Identify returns the process that has the PID now. The caller has to know that it is the
// one it means, as the parent of a process does until it has waited for it.
func Identify(pid int) (Process, error) {
	started, _, err := startOf(pid)
	if err != nil {
		return Process{}, err
	}
	return Process{PID: pid, Started: started, Boot: bootID()}, nil
}

// Running tells whether the process still runs. One that has ended and waits for its parent
// does not.
func (p Process) Running() bool {
	if p.PID <= 0 || p.Started == 0 || p.Boot != bootID() {
		return false
	}
	started, ended, err := startOf(p.PID)
	return err == nil && !ended && started == p.Started
}
