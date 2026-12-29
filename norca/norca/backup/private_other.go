// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"strconv"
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
func checkOnlyOurs(dir string, info fs.FileInfo, euid int, hasACL func() (bool, error)) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if ok && euid != 0 && int(st.Uid) != euid {
		return errors.New("it belongs to another user: name a new directory")
	}
	others := info.Mode().Perm() & 0o022
	if others&0o020 != 0 {
		// With an access control list these are not the rights of the group, but the most that the
		// list gives to anybody but the owner.
		acl, err := hasACL()
		if err != nil {
			return fmt.Errorf("its access control list (ACL) can't be read: %w: name a new directory", err)
		}
		if acl {
			return errors.New("others may write to it by its access control list (ACL): name a new directory")
		}
	}
	if others == 0o020 && ok && int(st.Uid) == euid && ownGroup(euid, st.Gid) {
		others = 0
	}
	if others != 0 {
		if info.Mode()&fs.ModeSticky != 0 {
			// As /tmp, which has to stay open.
			return errors.New("others can write to it: name a new directory")
		}
		return fmt.Errorf("others can write to it: run chmod go-w %s, or name a new directory", quoted(dir))
	}
	return nil
}

// ownGroup reports whether a group is the primary group of a user and has the name of the user. Many
// systems make such a group for each user, let it write to what the user makes (umask 002), and look
// at the same names for that. Usually nobody else is in it, but this does not look at who was added.
func ownGroup(uid int, gid uint32) bool {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil || u.Gid != strconv.FormatUint(uint64(gid), 10) {
		return false
	}
	g, err := user.LookupGroupId(u.Gid)
	return err == nil && g.Name == u.Username
}
