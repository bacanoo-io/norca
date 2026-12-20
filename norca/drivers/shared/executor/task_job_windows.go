// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows

package executor

import (
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	executorJobOnce sync.Once
	executorJobErr  error

	// executorJob is the job object of the executor process. Its handle is
	// held, never closed, for the life of the process.
	executorJob windows.Handle
)

// tieTaskToExecutor puts the executor process into a job object that ends
// every process in it when its last handle closes. The task is a child of
// the executor, so it is in the job too. The executor holds the only handle:
// when the executor exits, crashed or killed while the main process of the
// task runs, Windows closes the handle and ends the processes of the task,
// which nothing would stop otherwise while the client starts the task again.
//
// The executor is put in the job before it starts the task, so that no child
// of the task is started outside it. It is done once per executor.
func tieTaskToExecutor() error {
	executorJobOnce.Do(func() {
		executorJob, executorJobErr = newKillOnCloseJob()
		if executorJobErr != nil {
			return
		}
		if err := windows.AssignProcessToJobObject(executorJob, windows.CurrentProcess()); err != nil {
			_ = windows.CloseHandle(executorJob)
			executorJob = 0
			executorJobErr = fmt.Errorf("failed to put the executor into its job object: %w", err)
		}
	})
	return executorJobErr
}

// untieTaskFromExecutor lifts the limit of the job object once the main
// process of the task is gone, exited by itself or stopped by the executor:
// processes the task left behind then outlive the executor, as they did
// before the executor was tied to its task. Calling it again does no harm.
func untieTaskFromExecutor() error {
	if executorJob == 0 {
		return nil
	}
	return setJobLimits(executorJob, 0)
}

// newKillOnCloseJob creates a job object that ends its processes when its
// last handle is closed.
func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create a job object: %w", err)
	}
	if err := setJobLimits(job, windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// setJobLimits sets the limit flags of a job object.
func setJobLimits(job windows.Handle, flags uint32) error {
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: flags,
		},
	}
	if _, err := windows.SetInformationJobObject(job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info))); err != nil {
		return fmt.Errorf("failed to set the limits of a job object: %w", err)
	}
	return nil
}
