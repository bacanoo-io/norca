// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"fmt"
)

// ErrPluginProcessChanged is returned for a reattach config whose PID is held
// by another process than the plugin the config was made for: the plugin
// exited and the operating system gave its PID to a new process.
var ErrPluginProcessChanged = errors.New("the process of the plugin is gone")

// pluginProcessStart returns a stamp of the start of the process that has the
// PID now. Two processes that held the same PID one after the other have
// different stamps. Tests replace it.
var pluginProcessStart = processStartStamp

// stampPluginProcess returns the start stamp of the process with the PID, or
// 0 when it cannot be read; 0 turns the check of checkPluginProcess off.
func stampPluginProcess(pid int) uint64 {
	if pid <= 0 {
		return 0
	}
	stamp, err := pluginProcessStart(pid)
	if err != nil {
		return 0
	}
	return stamp
}

// checkPluginProcess checks that the process with the PID is the one whose
// start stamp was recorded. A config without a stamp is not checked.
func checkPluginProcess(pid int, recorded uint64) error {
	if recorded == 0 || pid <= 0 {
		return nil
	}
	now, err := pluginProcessStart(pid)
	if err != nil {
		return fmt.Errorf("%w: pid %d: %v", ErrPluginProcessChanged, pid, err)
	}
	if now != recorded {
		return fmt.Errorf("%w: pid %d belongs to a process started later (start stamp %d, the plugin's was %d)",
			ErrPluginProcessChanged, pid, now, recorded)
	}
	return nil
}
