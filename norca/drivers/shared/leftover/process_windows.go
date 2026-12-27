// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows

package leftover

import (
	"errors"
	"os"
	"unsafe"

	ps "github.com/shirou/gopsutil/v3/process"
	"golang.org/x/sys/windows"
)

// arguments returns the command line of a process with the program.
func arguments(pid int) ([]string, error) {
	line, err := (&ps.Process{Pid: int32(pid)}).Cmdline()
	if err != nil {
		return nil, err
	}
	return windows.DecomposeCommandLine(line)
}

// list returns the processes that run. All come from one snapshot: gopsutil takes one for the
// parent of each process, which takes many seconds on a machine with hundreds of them.
func list() ([]status, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()

	var running []status
	started := make(map[int]int64)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		created, ended, err := startOf(int(entry.ProcessID))
		if err != nil || ended {
			continue // it has ended, or it is one of the system
		}
		pid := int(entry.ProcessID)
		started[pid] = created
		running = append(running, status{process: process{pid: pid, started: created}, ppid: int(entry.ParentProcessID)})
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, err
	}

	// Windows keeps the ID of a parent that has ended, and gives it to other processes. One
	// that started later than the child is not its parent.
	for i, p := range running {
		if started[p.ppid] > p.started {
			running[i].ppid = 0
		}
	}
	return running, nil
}

// startOf returns the time at which the process with the PID started, and whether it has ended
// and somebody still has a handle of it.
func startOf(pid int) (started int64, ended bool, err error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return 0, false, err
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return 0, false, err
	}
	return created.Nanoseconds(), code != uint32(windows.STATUS_PENDING), nil
}

// suspend does nothing: the job object of the executor ends what the task starts meanwhile.
func suspend(*os.Process) error { return nil }
