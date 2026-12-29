// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

// mkdirPrivate makes a directory that only the user can reach.
func mkdirPrivate(dir string) error {
	return os.Mkdir(dir, 0o700)
}

// mkdirPrivateAt is mkdirPrivate for a directory below one that is open.
func mkdirPrivateAt(root *os.Root, name string) error {
	return root.Mkdir(name, 0o700)
}

// quoted returns a path as a shell takes it, because people copy it from a message into a command.
func quoted(p string) string {
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

// checkOnlyOurs returns an error if somebody else can change what is in a directory: they could put a
// link in the place of one below it, and the files would go elsewhere. Root may use a directory
// of any user, but not one that others can write to either.
func checkOnlyOurs(dir string, info fs.FileInfo, euid int) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && euid != 0 && int(st.Uid) != euid {
		return errors.New("it belongs to another user: name a new directory")
	}
	if info.Mode().Perm()&0o022 != 0 {
		if info.Mode()&fs.ModeSticky != 0 {
			// As /tmp, which has to stay open.
			return errors.New("others can write to it: name a new directory")
		}
		return fmt.Errorf("others can write to it: run chmod go-w %s, or name a new directory", quoted(dir))
	}
	return nil
}
