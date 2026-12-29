// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"crypto/rand"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// openUnnamedFile makes a temporary file that is gone when it is closed, and when the process ends
// in whatever way. Windows can't take away the name of an open file. It deletes the file at its
// close, and until then nobody else can open it. So no other program can keep it either.
func openUnnamedFile(prefix string) (*os.File, error) {
	file := filepath.Join(os.TempDir(), prefix+rand.Text())
	name, err := windows.UTF16PtrFromString(file)
	if err != nil {
		return nil, err
	}
	const nobodyElse = 0
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, nobodyElse, nil,
		windows.CREATE_NEW, windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: file, Err: err}
	}
	return os.NewFile(uintptr(h), file), nil
}
