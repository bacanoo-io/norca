// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package cgutil

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// OOMKills follows the OOM kill count of the cgroup in which a task process
// runs, for the drivers that run tasks with an executor of their own
// (raw_exec, qemu, exec). The kernel counts there every process of the
// cgroup that an OOM killer ended, whether the limit of the cgroup or the
// memory of the host ran out:
//
//   - cgroups v2: oom_kill of memory.events;
//   - cgroups v1: oom_kill of memory.oom_control of the memory cgroup.
//
// The count is read when the task starts and again when it exits. A cgroup
// can outlive one run of a task (a restart reuses the scope of the task), so
// only a count that grew in between means the task was OOM killed.
type OOMKills struct {
	file  string
	start uint64
}

// WatchOOMKills reads the OOM kill count of the cgroup of the process pid.
// It returns nil, which reports no OOM kill, when the process has no cgroup
// of its own (it shares the cgroup of the agent, as a raw_exec task run
// without cgroups does) or the count cannot be read.
func WatchOOMKills(pid int) *OOMKills {
	if runtime.GOOS != "linux" {
		return nil
	}
	return watchOOMKills("/proc", CgroupRoot, UseV2, pid)
}

func watchOOMKills(procRoot, cgroupRoot string, v2 bool, pid int) *OOMKills {
	own, err := memoryCgroupOf(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"), v2)
	if err != nil {
		return nil
	}
	agent, err := memoryCgroupOf(filepath.Join(procRoot, "self", "cgroup"), v2)
	if err != nil || own == agent {
		return nil
	}

	o := &OOMKills{file: filepath.Join(cgroupRoot, "memory", own, "memory.oom_control")}
	if v2 {
		o.file = filepath.Join(cgroupRoot, own, "memory.events")
	}
	if o.start, err = readOOMKillCount(o.file); err != nil {
		return nil
	}
	return o
}

// Killed reports whether a process of the cgroup was OOM killed since the
// count was read at the start. It is false for a nil OOMKills.
func (o *OOMKills) Killed() bool {
	if o == nil {
		return false
	}
	n, err := readOOMKillCount(o.file)
	return err == nil && n > o.start
}

// memoryCgroupOf returns the path of the cgroup that accounts the memory of
// a process, from its /proc/<pid>/cgroup file: the unified entry ("0::") in
// v2, the entry of the memory controller in v1.
func memoryCgroupOf(file string, v2 bool) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		// hierarchy-ID:controller-list:cgroup-path
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if v2 && parts[0] == "0" && parts[1] == "" {
			return parts[2], nil
		}
		if !v2 {
			for _, c := range strings.Split(parts[1], ",") {
				if c == "memory" {
					return parts[2], nil
				}
			}
		}
	}
	return "", fmt.Errorf("no memory cgroup in %s", file)
}

// readOOMKillCount returns the value of the oom_kill line of a memory.events
// (v2) or memory.oom_control (v1) file.
func readOOMKillCount(file string) (uint64, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "oom_kill" {
			return strconv.ParseUint(fields[1], 10, 64)
		}
	}
	return 0, fmt.Errorf("no oom_kill count in %s", file)
}
