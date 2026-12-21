// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

//go:build darwin || freebsd
// +build darwin freebsd

package host

func mountedPaths() []string {
	return []string{"/"}
}
