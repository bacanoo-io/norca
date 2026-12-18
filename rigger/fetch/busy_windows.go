// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows

package fetch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// busyWait is how long an operation on a file another goroutine or process
// holds open is tried again.
const busyWait = 2 * time.Second

// errSharingViolation is ERROR_SHARING_VIOLATION, which syscall does not
// name.
const errSharingViolation = syscall.Errno(32)

// whileBusy runs op until it does not fail because the file is in use:
// Windows refuses to rename over a file that is open without
// FILE_SHARE_DELETE (as os.Open opens one) with ERROR_ACCESS_DENIED, and
// an open while the file is renamed over with ERROR_SHARING_VIOLATION. Two
// fetches of one tree in one process write and read its record at once.
func whileBusy(op func() error) error {
	deadline := time.Now().Add(busyWait)

	for wait := time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		err := op()

		busy := errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errSharingViolation)
		if !busy || time.Now().After(deadline) {
			return err
		}

		time.Sleep(wait)
	}
}

// openShared opens name for reading like os.Open, but shares it for delete
// as well: os.Open does not pass FILE_SHARE_DELETE, and while a reader holds
// the file that way Windows refuses a rename over it (writeRecord of another
// fetch) with ERROR_ACCESS_DENIED.
func openShared(name string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(extendedPath(name))
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}

	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}

	return os.NewFile(uintptr(h), name), nil
}

// extendedPath gives a long absolute local path the \\?\ prefix, which
// os.Open adds by itself and CreateFile needs past MAX_PATH.
func extendedPath(name string) string {
	abs, err := filepath.Abs(name)
	if err != nil || len(abs) < 248 || strings.HasPrefix(abs, `\\`) {
		return name
	}

	return `\\?\` + abs
}

// fileRenameInfo is FILE_RENAME_INFO of SetFileInformationByHandle, with the
// Flags member of its union.
type fileRenameInfo struct {
	Flags          uint32
	RootDirectory  windows.Handle
	FileNameLength uint32
	FileName       [1]uint16
}

// renameReplace renames the file from to the name to, replacing the file
// there with POSIX semantics: a reader that holds it open with
// FILE_SHARE_DELETE (openShared) keeps the old file, and the rename does not
// wait for it. os.Rename uses MoveFileEx, which refuses to replace a file
// that is open at all. Where the file system does not support POSIX
// semantics, it falls back to os.Rename.
func renameReplace(from, to string) error {
	err := renamePOSIX(from, to)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) {
		return os.Rename(from, to)
	}

	return err
}

func renamePOSIX(from, to string) error {
	if err := setRenameInfo(from, to); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}

	return nil
}

// setRenameInfo renames the file from to the name to with
// SetFileInformationByHandle and FILE_RENAME_FLAG_POSIX_SEMANTICS.
func setRenameInfo(from, to string) error {
	src, err := windows.UTF16PtrFromString(extendedPath(from))
	if err != nil {
		return err
	}

	abs, err := filepath.Abs(to)
	if err != nil {
		return err
	}

	dst, err := windows.UTF16FromString(extendedPath(abs))
	if err != nil {
		return err
	}

	if len(dst) > windows.MAX_LONG_PATH {
		return windows.ERROR_FILENAME_EXCED_RANGE
	}

	h, err := windows.CreateFile(src, windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return err
	}

	defer func() { _ = windows.CloseHandle(h) }()

	// FILE_RENAME_INFO ends in a variable-length name, so it is laid over a
	// byte buffer. FileNameLength counts bytes without the terminating NUL,
	// which the buffer still carries. The lengths are bounded by
	// MAX_LONG_PATH above.
	buf := make([]byte, int(unsafe.Offsetof(fileRenameInfo{}.FileName))+len(dst)*2)
	info := (*fileRenameInfo)(unsafe.Pointer(&buf[0])) //nolint:gosec // G103: FILE_RENAME_INFO over its buffer
	info.Flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	info.FileNameLength = uint32((len(dst) - 1) * 2)     //nolint:gosec // G115: at most MAX_LONG_PATH characters
	copy(unsafe.Slice(&info.FileName[0], len(dst)), dst) //nolint:gosec // G103: the name part of the buffer

	return windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, &buf[0],
		uint32(len(buf))) //nolint:gosec // G115: at most MAX_LONG_PATH characters
}
