// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package leftover

import "github.com/bacanoo-io/norca/norca/plugins/drivers"

// bootID returns nothing: the start of a process is a time of the clock.
func bootID() string { return "" }

// TaskCgroup returns nothing: there are no cgroups.
func TaskCgroup(*drivers.TaskStart) string { return "" }

func ownCgroup(int) string { return "" }

func cgroupPIDs(string) ([]int, error) { return nil, nil }

func killCgroup(string) error { return nil }
