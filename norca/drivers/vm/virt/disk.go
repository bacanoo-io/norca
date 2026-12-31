// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import (
	"context"
	"errors"
)

var (
	// ErrNeedsMore says that the file of a disk needs more than maxBytes.
	ErrNeedsMore = errors.New("the disk needs more space than it may take")

	// ErrBadImage says that a file is no image of its format, or one that is not
	// supported. That does not change, whoever looks at it again.
	ErrBadImage = errors.New("the image cannot be used")
)

// DiskFormat makes the disks of VMs in the format of one hypervisor. All calls
// end with their context.
//
// Convert and Clone make a new file at dst, and never write over one that is
// there. After an error the new file is gone again. After a call without an error
// its whole content is on the disk of the host, also if the host loses its power
// then. That is not so for its name: who renames the file syncs the directory. If
// the agent ends in a call, a part of the file can stay.
type DiskFormat interface {
	// Name is the format of the disks that Convert and Clone make, for example
	// "qcow2".
	Name() string

	// Check looks if this host can make disks now. The error says what is missing and
	// what to do. No VM can start here then.
	Check(ctx context.Context) error

	// Inspect returns the size that a guest would see. It refuses a file that has
	// another format, or that names further files.
	Inspect(ctx context.Context, path, format string) (virtualSize int64, err error)

	// Convert writes the content of src into a new disk of this format. A small
	// image can become a very large disk, whatever its own size is. So maxBytes is
	// the most that the new file may take, and an image that needs more gets
	// ErrNeedsMore.
	// The caller gives what it can spare. Calls at the same time do not know of each
	// other, so while one runs, its maxBytes is not there for the next one. There is no
	// value for "no limit": 0 or less is an error too.
	Convert(ctx context.Context, src, srcFormat, dst string, maxBytes int64) error

	// Clone makes the disk dst with this size from base, a disk of this format. A
	// size below that of base is refused. shared says that dst needs base as long
	// as dst exists.
	Clone(ctx context.Context, base, dst string, size int64) (shared bool, err error)
}
