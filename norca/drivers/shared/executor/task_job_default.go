// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package executor

// tieTaskToExecutor and untieTaskFromExecutor are the Windows job object of
// the executor (task_job_windows.go); they do nothing on the other platforms.
func tieTaskToExecutor() error { return nil }

func untieTaskFromExecutor() error { return nil }
