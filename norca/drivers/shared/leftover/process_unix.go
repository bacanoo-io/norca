// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package leftover

import (
	"os"
	"syscall"

	ps "github.com/shirou/gopsutil/v3/process"
)

// arguments returns the command line of a process with the program.
func arguments(pid int) ([]string, error) {
	return (&ps.Process{Pid: int32(pid)}).CmdlineSlice()
}

// suspend stops a process until it is killed or continued.
func suspend(p *os.Process) error {
	return p.Signal(syscall.SIGSTOP)
}
