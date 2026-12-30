// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package cgutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/lib/cpuset"
	"github.com/opencontainers/cgroups"
	"github.com/opencontainers/cgroups/fs2"
)

// controllerHold is the name of the cgroup in the parent cgroup of the client that keeps the
// controllers of the parent on. It is empty, and has all controllers on for children that it
// does not have.
//
// The client makes the cgroups of its tasks by hand. A container runtime that works with
// systemd makes units in the same parent, so systemd takes the parent for its own: when the
// last unit there ends, it turns off the controllers that no unit needs, and each task loses
// its limits. The kernel refuses that for a controller that a child of the parent has on for
// its own children. A cgroup of a task cannot do this, as it has processes. The hold needs no
// process, so it also works while the agent is off, and nobody removes it but the one who
// removes the parent: tasks can run longer than the agent.
const controllerHold = "norca.hold"

// taskControllers are the controllers that the limits of the tasks need.
var taskControllers = []string{"cpuset", "cpu", "io", "memory", "pids"}

// hold makes sure that the controllers of the tasks stay on. When the hold is missing, they
// may have been off for a while: the log names the running tasks that lost their limits.
//
// must be called while holding c.lock, before the cores of the tasks are written
func (c *cpusetManagerV2) hold() {
	made, err := holdControllers(c.parentAbs)
	if err != nil {
		if err.Error() == c.holdErr {
			return
		}
		c.holdErr = err.Error()
		c.logger.Error("cannot keep the cgroup controllers on, tasks can lose their limits when a container ends",
			"path", c.parentAbs, "error", err)
	} else {
		c.holdErr = ""
	}
	if !made {
		return
	}
	if lost := c.lostLimits(); len(lost) > 0 {
		c.logger.Warn("the cgroup controllers were off for a while: running tasks lost their limits, restart them to set the limits again",
			"path", c.parentAbs, "tasks", lost)
	}
}

// holdControllers makes the hold in the parent, and turns the controllers on in both. It
// reports whether there was something to do.
func holdControllers(parent string) (bool, error) {
	dir := filepath.Join(parent, controllerHold)
	if len(controllersOff(dir)) == 0 {
		return false, nil
	}

	// This turns all controllers on in the parent, and above it.
	if err := fs2.CreateCgroupPath(dir, &cgroups.Cgroup{Resources: new(cgroups.Resources)}); err != nil {
		return true, fmt.Errorf("failed to make the cgroup %s: %w", controllerHold, err)
	}
	available, err := cgroups.ReadFile(dir, "cgroup.controllers")
	if err != nil {
		return true, err
	}

	// One by one: the kernel takes all of a line or nothing.
	var errs []error
	for _, controller := range strings.Fields(available) {
		if err := cgroups.WriteFile(dir, "cgroup.subtree_control", "+"+controller); err != nil {
			errs = append(errs, err)
		}
	}
	if off := controllersOff(dir); len(off) > 0 {
		errs = append(errs, fmt.Errorf("controllers that are off: %s", strings.Join(off, ", ")))
		return true, errors.Join(errs...)
	}
	return true, nil
}

// controllersOff returns the controllers of the tasks that a cgroup does not have on for its
// children: all of them when there is no such cgroup.
func controllersOff(dir string) []string {
	content, _ := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
	on := strings.Fields(string(content))
	return slices.DeleteFunc(slices.Clone(taskControllers), func(controller string) bool {
		return slices.Contains(on, controller)
	})
}

// lostLimits returns the running tasks whose limits are gone. The cores show it, which the
// client gives to every task: they go together with the other limits.
//
// must be called while holding c.lock
func (c *cpusetManagerV2) lostLimits() []string {
	var lost []string
	check := func(id identity, cores cpuset.CPUSet) {
		path := c.pathOf(id)
		// The cgroup of a container of Docker is another one, and this one is empty.
		if events, err := cgroups.ReadFile(path, "cgroup.events"); err != nil || !strings.Contains(events, "populated 1") {
			return
		}
		content, err := cgroups.ReadFile(path, "cpuset.cpus")
		if err == nil {
			if now, err := cpuset.Parse(content); err == nil && now.Equal(cores) {
				return
			}
		}
		lost = append(lost, string(id))
	}
	for id := range c.sharing {
		check(id, c.shared)
	}
	for id, cores := range c.isolating {
		check(id, c.pool.Union(cores))
	}
	slices.Sort(lost)
	return lost
}

// MemoryLimitGone reports whether the cgroup of a task that was started with a memory limit
// has none any more. It is false when there is no such cgroup, and with cgroups v1.
func MemoryLimitGone(path string) bool {
	if !UseV2 || path == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(path, "cgroup.procs")); err != nil {
		return false
	}
	limit, err := os.ReadFile(filepath.Join(path, "memory.max"))
	if err != nil {
		return errors.Is(err, os.ErrNotExist) // the memory controller is off
	}
	return strings.TrimSpace(string(limit)) == "max"
}
