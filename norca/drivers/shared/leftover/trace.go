// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package leftover

// Trace leads to the processes of a task when its executor is gone. It is part of the saved
// state of drivers.
type Trace struct {
	// Main is the main process of the task, empty when it ended at once
	Main Process

	// Cgroup is the directory of the cgroup that the executor made for itself and the task,
	// empty when it made none
	Cgroup string
}

// TraceOf returns the trace of the task with the main process pid, which the executor started.
// Both are PIDs, and the executor runs. The main process may have ended: another process that
// got its PID is not a child of the executor.
func TraceOf(pid, executor int) Trace {
	trace := Trace{Cgroup: ownCgroup(executor)}
	main, err := Identify(pid)
	if err != nil {
		return trace
	}
	running, err := list()
	if err != nil {
		return trace
	}
	for _, p := range running {
		if p.pid == pid && p.ppid == executor && p.started == main.Started {
			trace.Main = main
		}
	}
	return trace
}
