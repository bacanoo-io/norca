// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build darwin || freebsd

package docker

func setCPUSetCgroup(path string, pid int) error {
	return nil
}
