// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package taskrunner

import (
	"os"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
)

// fifoOwner returns the user that a fifo belongs to.
func fifoOwner(path string) (int, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return 0, false
	}
	uid, _ := taskfs.Owner(info)
	return uid, true
}
