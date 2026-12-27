// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package process

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"golang.org/x/sys/unix"
)

// ErrGone is the error of a process that has ended, and nobody knows how.
var ErrGone = errors.New("the process of the task is gone, and its exit status is not known")

// WaitCh gets the result of a process once.
type WaitCh <-chan *drivers.ExitResult

// WaitProc makes use of the os.Process handle to wait on the child process.
// This is the handle returned from directly launching the process through
// the exec package.
func WaitProc(p *os.Process) WaitCh {
	ch := make(chan *drivers.ExitResult, 1)
	go func() {
		ps, err := p.Wait()
		ch <- resultOf(ps, err)
	}()
	return ch
}

func resultOf(ps *os.ProcessState, err error) *drivers.ExitResult {
	result := &drivers.ExitResult{ExitCode: ps.ExitCode(), Err: err}
	if ps == nil {
		return result
	}
	if status, ok := ps.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		result.Signal = int(status.Signal())
		result.ExitCode = 128 + result.Signal // preserve bash-ism
	}
	return result
}

// WaitPID waits for a process that is no child of this one: the task of a
// client that has restarted. Its exit status is in the file that the shim has
// left. A process that is gone already gives its status at once, and ErrGone
// without one.
func WaitPID(p leftover.Process, statusFile string) (WaitCh, error) {
	ch := make(chan *drivers.ExitResult, 1)

	// The descriptor keeps to one process. Whether that is the process of
	// the task is only certain when it is looked at after the open.
	fd, err := unix.PidfdOpen(p.PID, 0)
	if err != nil || !p.Running() {
		if err == nil {
			_ = unix.Close(fd)
		}
		code, err := readStatus(statusFile)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrGone, err)
		}
		ch <- &drivers.ExitResult{ExitCode: code}
		return ch, nil
	}

	go func() {
		err := waitFD(fd)
		_ = unix.Close(fd)
		code, statusErr := readStatus(statusFile)
		switch {
		case err != nil:
			ch <- &drivers.ExitResult{ExitCode: drivers.ExitCodeUnknown, Err: fmt.Errorf("failed to wait for the process of the task: %w", err)}
		case statusErr != nil:
			ch <- &drivers.ExitResult{ExitCode: drivers.ExitCodeUnknown, Err: fmt.Errorf("%w: %w", ErrGone, statusErr)}
		default:
			ch <- &drivers.ExitResult{ExitCode: code}
		}
	}()
	return ch, nil
}

// waitFD returns when the process of the descriptor has ended.
func waitFD(fd int) error {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		_, err := unix.Poll(fds, -1)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
