// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"os"

	"golang.org/x/sys/windows"
)

// There are no fifos in a directory.
const (
	nonblock = 0
	asDir    = ""
)

// Owner returns -1 for both: files have no such owner here.
func Owner(os.FileInfo) (uid, gid int) { return -1, -1 }

// linkCount needs the open file. The check before the open has none, and only
// the one after it counts.
func linkCount(f *os.File, _ os.FileInfo) (uint64, error) {
	if f == nil {
		return 1, nil
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return 0, err
	}
	return uint64(info.NumberOfLinks), nil
}
