// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package process

import (
	"fmt"
	"os"
	"syscall"

	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
)

// A Signaler is used to issue a signal to a process group.
type Signaler interface {
	// Send uses the kill syscall to issue a given signal. The error is
	// os.ErrProcessDone when the process has ended.
	Send(syscall.Signal) error
}

// Signals returns a Signaler for the process group that p leads. The group
// ends with p, so its number is only used while p runs.
func Signals(p leftover.Process) Signaler {
	return &system{process: p}
}

type system struct {
	process leftover.Process
}

func (s *system) Send(signal syscall.Signal) error {
	if s.process.PID <= 1 {
		return fmt.Errorf("not a valid PID to signal: %d", s.process.PID)
	}
	if !s.process.Running() {
		return os.ErrProcessDone
	}
	return syscall.Kill(-s.process.PID, signal)
}
