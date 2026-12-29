// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// interruptible prepares a command that an interrupt can reach alone, and not the test program too.
func interruptible(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// interrupts are the ways in which a person or another program ends the command.
var interrupts = map[string]func(*exec.Cmd) error{
	"Ctrl-Break": func(cmd *exec.Cmd) error {
		return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid))
	},
}
