// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux && !windows

package structs

import (
	"github.com/shirou/gopsutil/v3/process"
)

// processStartStamp returns the creation time of the process in milliseconds,
// as the system reports it with the process.
func processStartStamp(pid int) (uint64, error) {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0, err
	}
	ms, err := p.CreateTime()
	if err != nil {
		return 0, err
	}
	return uint64(ms), nil
}
