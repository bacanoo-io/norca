// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mkdirPrivate makes a directory whose files only the user can reach, besides the system and its
// administrators. Windows ignores the mode of a file: without rights of its own a directory gets
// those of its parent, which often let every user of the computer read and write.
func mkdirPrivate(dir string) error {
	err := func() error {
		sd, err := onlyUser()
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

// mkdirPrivateAt is mkdirPrivate for a directory below one that is open. The os package can't give
// rights to a directory that it makes there.
func mkdirPrivateAt(root *os.Root, name string) error {
	err := func() error {
		sd, err := onlyUser()
		if err != nil {
			return err
		}
		parent, err := root.Open(path.Dir(name))
		if err != nil {
			return err
		}
		defer parent.Close()
		base, err := windows.NewNTUnicodeString(path.Base(name))
		if err != nil {
			return err
		}
		oa := &windows.OBJECT_ATTRIBUTES{
			RootDirectory:      windows.Handle(parent.Fd()),
			ObjectName:         base,
			Attributes:         windows.OBJ_CASE_INSENSITIVE,
			SecurityDescriptor: sd,
		}
		oa.Length = uint32(unsafe.Sizeof(*oa))
		var dir windows.Handle
		err = windows.NtCreateFile(&dir, windows.FILE_READ_ATTRIBUTES, oa, &windows.IO_STATUS_BLOCK{}, nil,
			windows.FILE_ATTRIBUTE_NORMAL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
		if status, ok := errors.AsType[windows.NTStatus](err); ok {
			return status.Errno()
		}
		if err != nil {
			return err
		}
		return windows.CloseHandle(dir)
	}()
	if err != nil {
		return &fs.PathError{Op: "mkdir", Path: filepath.Join(root.Name(), filepath.FromSlash(name)), Err: err}
	}
	return nil
}

// onlyUser returns the rights for the user, the system and its administrators.
func onlyUser() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	// Not from the parent (P), and for all files and directories below it (OICI).
	const full = "(A;OICI;FA;;;"
	return windows.SecurityDescriptorFromString("D:P" + full + user.User.Sid.String() + ")" + full + "SY)" + full + "BA)")
}

// quoted returns a path as a shell takes it, because people copy it from a message into a command.
// No path of Windows has a quotation mark in it.
func quoted(p string) string {
	return `"` + p + `"`
}

// checkOnlyOurs accepts every directory. Who can write to one follows from a list of rights, and
// often includes every user of the computer: the documentation says to name a new directory.
func checkOnlyOurs(string, fs.FileInfo, int, func() (bool, error)) error { return nil }
