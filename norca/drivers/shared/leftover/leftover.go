// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package leftover finds and stops the processes of a task that nothing supervises any more:
// the client ended before it saved the handle of the task, or the executor of the task is gone.
package leftover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hashicorp/consul-template/signals"
	"github.com/hashicorp/go-hclog"
)

const (
	// pollInterval is the time between two looks at the processes of the machine
	pollInterval = 250 * time.Millisecond

	// killTimeout is how long killed processes may take to be gone
	killTimeout = 15 * time.Second
)

// Search says which processes belong to a task. Each of the first three finds them.
type Search struct {
	// Owner tells by its arguments whether a process is the one of this program that runs
	// the task. Its descendants belong to the task. Nil when there is none.
	Owner func(args []string) bool

	// Cgroup is the directory of the cgroup that holds the task and nothing else, empty when
	// there is none
	Cgroup string

	// Main is the main process of the task, empty when it is not known. Its descendants belong
	// to the task.
	Main Process

	// SignalAll sends the kill signal to all processes of the task, and not only to its
	// main process
	SignalAll bool
}

// process is a process of the machine. The time of its start tells it from another one that
// got the same ID later.
type process struct {
	pid     int
	started int64
}

// status is what the system says of a process that runs.
type status struct {
	process
	ppid int
	sid  int // 0 where there are no sessions
}

// Stop stops the processes: with the signal first, SIGINT when it is empty, then by force
// after the timeout. It returns when all are gone, and false when there was none.
func (s Search) Stop(ctx context.Context, logger hclog.Logger, timeout time.Duration, signal string) (bool, error) {
	owners, err := s.owners()
	if err != nil {
		return false, err
	}
	task, err := s.task(owners)
	if err != nil {
		return false, err
	}
	if len(owners)+len(task) == 0 {
		return false, nil
	}
	logger.Info("stopping the processes that are left of a task", "owners", pids(owners), "processes", pids(task))

	// Windows has no signal to send to the processes of another console
	if timeout > 0 && len(task) > 0 && runtime.GOOS != "windows" {
		if err := s.stopGracefully(ctx, logger, owners, timeout, signal); err != nil {
			return true, err
		}
	}
	return true, s.kill(ctx, logger, owners)
}

// stopGracefully sends the signal and waits until the task has ended or the time is over.
func (s Search) stopGracefully(ctx context.Context, logger hclog.Logger, owners []process, timeout time.Duration, signal string) error {
	task, err := open(func() ([]process, error) {
		if s.SignalAll {
			return s.task(owners)
		}
		return s.mains(owners)
	})
	if err != nil {
		return err
	}
	sig := parseSignal(logger, signal)
	for p, handle := range task {
		if err := handle.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
			logger.Warn("failed to signal a process that is left of a task", "pid", p.pid, "error", err)
		}
		_ = handle.Release()
	}

	_, err = waitFor(ctx, timeout, func() (bool, error) {
		task, err := s.task(owners)
		return len(task) == 0, err
	})
	return err
}

// kill ends the owners and the task by force.
func (s Search) kill(ctx context.Context, logger hclog.Logger, owners []process) error {
	all := func() ([]process, error) {
		running, err := list()
		if err != nil {
			return nil, err
		}
		task, err := s.taskOf(running, owners)
		return append(alive(running, owners), task...), err
	}

	// Nothing may start another process while they are killed one after the other. The owner
	// is the first to be suspended, so that it starts no task any more.
	held := make(map[process]*os.Process)
	defer func() {
		for _, handle := range held {
			_ = handle.Release()
		}
	}()
	for ctx.Err() == nil {
		fresh, err := open(func() ([]process, error) {
			found, err := all()
			return without(found, held), err
		})
		if err != nil {
			return err
		}
		if len(fresh) == 0 {
			break
		}
		for p, handle := range fresh {
			if err := suspend(handle); err != nil && !errors.Is(err, os.ErrProcessDone) {
				logger.Debug("failed to suspend a process that is left of a task", "pid", p.pid, "error", err)
			}
			held[p] = handle
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if s.Cgroup != "" {
		if err := killCgroup(s.Cgroup); err != nil {
			logger.Debug("failed to kill the cgroup of a task", "cgroup", s.Cgroup, "error", err)
		}
	}
	// The owners are the last: when the client ends here, they lead to the rest.
	var errs []error
	end := func(p process, handle *os.Process) {
		if err := handle.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			errs = append(errs, fmt.Errorf("process %d: %w", p.pid, err))
		}
	}
	for p, handle := range held {
		if !slices.Contains(owners, p) {
			end(p, handle)
		}
	}
	for _, p := range owners {
		if handle := held[p]; handle != nil {
			end(p, handle)
		}
	}

	var left []process
	gone, err := waitFor(ctx, killTimeout, func() (bool, error) {
		running, err := list()
		if err != nil {
			return false, err
		}
		if left, err = s.taskOf(running, owners); err != nil {
			return false, err
		}
		for p := range held {
			if !slices.Contains(left, p) {
				left = append(left, alive(running, []process{p})...)
			}
		}
		return len(left) == 0, nil
	})
	if err != nil {
		return err
	}
	if !gone {
		errs = append([]error{fmt.Errorf("processes %v of the task are still there", pids(left))}, errs...)
		return errors.Join(errs...)
	}
	return nil
}

// owners returns the processes of this program that run the task.
func (s Search) owners() ([]process, error) {
	if s.Owner == nil {
		return nil, nil
	}
	running, err := list()
	if err != nil {
		return nil, err
	}
	var found []process
	for _, p := range running {
		if args, err := arguments(p.pid); err == nil && s.Owner(args) {
			found = append(found, p.process)
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	// The ID may be of another process since the first look
	if running, err = list(); err != nil {
		return nil, err
	}
	return alive(running, found), nil
}

// task returns the processes of the task without the owners.
func (s Search) task(owners []process) ([]process, error) {
	running, err := list()
	if err != nil {
		return nil, err
	}
	return s.taskOf(running, owners)
}

func (s Search) taskOf(running []status, owners []process) ([]process, error) {
	family := make(map[int]bool)
	for _, p := range alive(running, owners) {
		family[p.pid] = true
	}
	owner := make(map[int]bool, len(family))
	for pid := range family {
		owner[pid] = true
	}

	if s.Main.Running() {
		family[s.Main.PID] = true
	}

	cgroups := []string{}
	if s.Cgroup != "" {
		cgroups = append(cgroups, s.Cgroup)
	}
	for pid := range owner {
		if dir := ownCgroup(pid); dir != "" {
			cgroups = append(cgroups, dir)
		}
	}
	for _, dir := range cgroups {
		members, err := cgroupPIDs(dir)
		if err != nil {
			return nil, err
		}
		for _, pid := range members {
			family[pid] = true
		}
	}

	// A process whose parent has ended is still in the session of the owner
	for grown := true; grown; {
		grown = false
		for _, p := range running {
			if !family[p.pid] && (family[p.ppid] || owner[p.sid]) {
				family[p.pid], grown = true, true
			}
		}
	}

	var task []process
	for _, p := range running {
		if family[p.pid] && !owner[p.pid] && p.pid != os.Getpid() {
			task = append(task, p.process)
		}
	}
	return task, nil
}

// mains returns the processes of the task that no other process of the task started.
func (s Search) mains(owners []process) ([]process, error) {
	running, err := list()
	if err != nil {
		return nil, err
	}
	task, err := s.taskOf(running, owners)
	if err != nil {
		return nil, err
	}
	inTask := make(map[int]bool, len(task))
	for _, p := range task {
		inTask[p.pid] = true
	}
	var mains []process
	for _, p := range running {
		if inTask[p.pid] && !inTask[p.ppid] {
			mains = append(mains, p.process)
		}
	}
	return mains, nil
}

// open returns handles of the processes that find returns. The processes are looked up once
// more after that: the handle of a process that is still there is not of another one that got
// its ID in between.
func open(find func() ([]process, error)) (map[process]*os.Process, error) {
	first, err := find()
	if err != nil {
		return nil, err
	}
	handles := make(map[process]*os.Process, len(first))
	for _, p := range first {
		if handle, err := os.FindProcess(p.pid); err == nil {
			handles[p] = handle
		}
	}
	if len(handles) == 0 {
		return nil, nil
	}
	second, err := find()
	for p, handle := range handles {
		if err != nil || !slices.Contains(second, p) {
			_ = handle.Release()
			delete(handles, p)
		}
	}
	return handles, err
}

// waitFor calls done until it is true or the time is over.
func waitFor(ctx context.Context, timeout time.Duration, done func() (bool, error)) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		if ok, err := done(); ok || err != nil {
			return ok, err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(min(left, pollInterval)):
		}
	}
}

// parseSignal returns the kill signal of a task; an unknown one must not keep the processes.
func parseSignal(logger hclog.Logger, name string) os.Signal {
	if name == "" {
		return syscall.SIGINT
	}
	if sig, ok := signals.SignalLookup[strings.ToUpper(name)]; ok {
		return sig
	}
	logger.Warn("unknown kill signal, using SIGINT instead", "signal", name)
	return syscall.SIGINT
}

// alive returns those of the processes that still run.
func alive(running []status, processes []process) []process {
	var still []process
	for _, p := range running {
		if slices.Contains(processes, p.process) {
			still = append(still, p.process)
		}
	}
	return still
}

func without(processes []process, held map[process]*os.Process) []process {
	var rest []process
	for _, p := range processes {
		if held[p] == nil {
			rest = append(rest, p)
		}
	}
	return rest
}

func pids(processes []process) []int {
	ids := make([]int, 0, len(processes))
	for _, p := range processes {
		ids = append(ids, p.pid)
	}
	return ids
}
