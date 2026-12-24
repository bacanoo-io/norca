// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows
// +build !windows

package host

import (
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// uname returns the syscall like `uname -a`
func uname() string {
	u := &unix.Utsname{}
	err := unix.Uname(u)
	if err != nil {
		return err.Error()
	}

	uname := strings.Join([]string{
		nullStr(u.Machine[:]),
		nullStr(u.Nodename[:]),
		nullStr(u.Release[:]),
		nullStr(u.Sysname[:]),
		nullStr(u.Version[:]),
	}, " ")

	return uname
}

func etcHosts() string {
	return slurp("/etc/hosts")
}

func resolvConf() string {
	return slurp("/etc/resolv.conf")
}

func nullStr(bs []byte) string {
	// find the null byte
	var i int
	var b byte
	for i, b = range bs {
		if b == 0 {
			break
		}
	}

	return string(bs[:i])
}

type df struct {
	s *syscall.Statfs_t
}

func makeDf(path string) (*df, error) {
	var s syscall.Statfs_t
	err := syscall.Statfs(path, &s)
	return &df{s: &s}, err
}

func (d *df) total() uint64 {
	return d.s.Blocks * uint64(d.s.Bsize)
}

func (d *df) available() uint64 {
	return nonNegative(d.s.Bavail) * uint64(d.s.Bsize)
}

// nonNegative converts a block count of Statfs_t to uint64. Bavail is signed on
// FreeBSD, where it goes negative once a filesystem is filled into its reserve,
// and unsigned on Linux and Darwin.
func nonNegative[T ~int64 | ~uint64](v T) uint64 {
	if v < 0 {
		return 0
	}
	return uint64(v)
}
