// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows
// +build windows

package host

import (
	"os"

	"golang.org/x/sys/windows"
)

func uname() string {
	return ""
}

func resolvConf() string {
	return ""
}

func etcHosts() string {
	return ""
}

func mountedPaths() (disks []string) {
	for _, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
		d := string(c) + ":\\"
		_, err := os.Stat(d)
		if err == nil {
			disks = append(disks, d)
		}
	}
	return disks
}

type df struct {
	size  uint64
	avail uint64
}

func makeDf(path string) (*df, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}

	df := &df{}
	if err := windows.GetDiskFreeSpaceEx(name, &df.avail, &df.size, nil); err != nil {
		return nil, err
	}
	return df, nil
}

func (d *df) total() uint64 {
	return d.size
}

func (d *df) available() uint64 {
	return d.avail
}
