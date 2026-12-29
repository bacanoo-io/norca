// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"io/fs"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mkdirPrivate makes a directory whose files only the user can reach, besides the system and its
// administrators. Windows ignores the mode of a file: without rights of its own a directory gets
// those of its parent, which often let every user of the computer read and write.
func mkdirPrivate(dir string) error {
	err := func() error {
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			return err
		}
		// Not from the parent (P), and for all files and directories below it (OICI).
		const full = "(A;OICI;FA;;;"
		sd, err := windows.SecurityDescriptorFromString("D:P" + full + user.User.Sid.String() + ")" + full + "SY)" + full + "BA)")
		if err != nil {
			return err
		}
		name, err := windows.UTF16PtrFromString(dir)
		if err != nil {
			return err
		}
		sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
		sa.Length = uint32(unsafe.Sizeof(*sa))
		return windows.CreateDirectory(name, sa)
	}()
	if err != nil {
		return &fs.PathError{Op: "mkdir", Path: dir, Err: err}
	}
	return nil
}

// checkOnlyOurs accepts every directory. Who can write to one follows from a list of rights, and
// often includes every user of the computer: the documentation says to name a new directory.
func checkOnlyOurs(string, fs.FileInfo, int) error { return nil }
