// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows && !linux

package leftover

import (
	ps "github.com/shirou/gopsutil/v3/process"
	"golang.org/x/sys/unix"
)

// startOf returns the time at which the process with the PID started. One that has ended and
// waits for its parent is not told from others.
func startOf(pid int) (started int64, ended bool, err error) {
	started, err = (&ps.Process{Pid: int32(pid)}).CreateTime()
	return started, false, err
}

// list returns the processes that run.
func list() ([]status, error) {
	processes, err := ps.Processes()
	if err != nil {
		return nil, err
	}
	running := make([]status, 0, len(processes))
	for _, p := range processes {
		created, err := p.CreateTime()
		if err != nil {
			continue // it has ended, or it is one of the system
		}
		ppid, err := p.Ppid()
		if err != nil {
			continue
		}
		pid := int(p.Pid)
		sid, err := unix.Getsid(pid)
		if err != nil {
			sid = 0
		}
		running = append(running, status{process: process{pid: pid, started: created}, ppid: int(ppid), sid: sid})
	}
	return running, nil
}
