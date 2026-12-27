// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package leftover

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/opencontainers/cgroups"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// list returns the processes that run. One that has ended and waits for its parent is none.
func list() ([]status, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var running []status
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue // it has ended
		}
		p, ended, err := parseStat(pid, string(stat))
		if err != nil {
			return nil, err
		}
		if !ended {
			running = append(running, p)
		}
	}
	return running, nil
}

// startOf returns when the process with the PID started, in clock ticks since the start of the
// system, and whether it has ended and waits for its parent.
func startOf(pid int) (started int64, ended bool, err error) {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false, err
	}
	p, ended, err := parseStat(pid, string(stat))
	return p.started, ended, err
}

// BootID returns the name of this run of the system.
func BootID() string {
	id, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(id))
}

// parseStat reads the content of /proc/<pid>/stat.
func parseStat(pid int, stat string) (p status, ended bool, err error) {
	// The name of the command, in parentheses, may have spaces and parentheses in it. The
	// fields after it are the state, the parent, the process group and the session; the time
	// of the start is the 22nd of the whole line.
	const stateField, startField = 3, 22
	fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(fields) <= startField-stateField {
		return p, false, fmt.Errorf("the status of process %d has only %d fields", pid, len(fields))
	}
	p.pid = pid
	if p.ppid, err = strconv.Atoi(fields[1]); err != nil {
		return p, false, err
	}
	if p.sid, err = strconv.Atoi(fields[3]); err != nil {
		return p, false, err
	}
	if p.started, err = strconv.ParseInt(fields[startField-stateField], 10, 64); err != nil {
		return p, false, err
	}
	return p, fields[0] == "Z" || fields[0] == "X", nil
}

// TaskCgroup returns the directory of the cgroup of a task alone, empty when it has none that
// the client knows. With cgroups v1 the path can be that of the cgroup which tasks share.
func TaskCgroup(start *drivers.TaskStart) string {
	if !cgutil.UseV2 || filepath.Base(start.CgroupPath) != cgutil.CgroupScope(start.AllocID, start.Name) {
		return ""
	}
	return start.CgroupPath
}

// ownCgroup returns the directory of the cgroup that an executor made for itself and its task.
// With cgroups v2 the client knows the cgroup of the task, and it is empty.
func ownCgroup(pid int) string {
	if cgutil.UseV2 {
		return ""
	}
	groups, err := cgroups.ParseCgroupFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return ""
	}
	group := groups["freezer"]
	if filepath.Dir(group) != cgutil.DefaultCgroupV1Parent {
		return ""
	}
	dir, err := cgutil.GetCgroupPathHelperV1("freezer", group)
	if err != nil {
		return ""
	}
	return dir
}

// cgroupPIDs returns the processes of the cgroup and of those below it.
func cgroupPIDs(dir string) ([]int, error) {
	pids, err := cgroups.GetAllPids(dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENODEV) {
		return nil, nil
	}
	return pids, err
}

// killCgroup ends the processes of a cgroup at once, where the kernel can do that.
func killCgroup(dir string) error {
	err := cgroups.WriteFile(dir, "cgroup.kill", "1")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
