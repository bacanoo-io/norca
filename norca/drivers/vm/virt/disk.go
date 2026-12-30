// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import "context"

// DiskFormat makes the disks of VMs in the format of one hypervisor. All calls
// end with their context. Convert and Clone make a new file at dst. After an
// error a part of it can be there, and the caller deletes it.
type DiskFormat interface {
	// Name is the format of the disks that Convert and Clone make, for example
	// "qcow2".
	Name() string

	// Inspect returns the size that a guest would see. It refuses a file that has
	// another format, or that names further files.
	Inspect(ctx context.Context, path, format string) (virtualSize int64, err error)

	// Convert writes the content of src into a new disk of this format.
	Convert(ctx context.Context, src, srcFormat, dst string) error

	// Clone makes the disk dst with this size from base, a disk of this format. A
	// size below that of base is refused. shared says that dst needs base as long
	// as dst exists.
	Clone(ctx context.Context, base, dst string, size int64) (shared bool, err error)
}
