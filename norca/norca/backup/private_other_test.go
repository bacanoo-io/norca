// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package backup

import (
	"errors"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func openToAll(t *testing.T, dir string) {
	t.Helper()
	must.NoError(t, os.Chmod(dir, 0o777)) //nolint:gosec // G302: the test needs an open directory
}

// directory is one with a mode and an owner that a test can't always make.
type directory struct {
	fs.FileInfo
	mode     fs.FileMode
	uid, gid int
	acl      bool
	aclErr   error
}

func (d directory) Mode() fs.FileMode { return fs.ModeDir | d.mode }
func (d directory) Sys() any          { return &syscall.Stat_t{Uid: uint32(d.uid), Gid: uint32(d.gid)} }

func (d directory) hasACL() (bool, error) { return d.acl, d.aclErr }

func TestCheckOnlyOurs(t *testing.T) {
	ci.Parallel(t)
	const (
		me       = 1234567 // nobody has this ID
		dir      = "/srv/it's a backup"
		openToIt = `others can write to it: run chmod go-w '/srv/it'\''s a backup', or name a new directory`
		byList   = "others may write to it by its access control list (ACL): name a new directory"
	)
	for name, tc := range map[string]struct {
		dir  directory
		euid int
		err  string
	}{
		"private":                     {directory{mode: 0o700, uid: me}, me, ""},
		"others can read":             {directory{mode: 0o755, uid: me}, me, ""},
		"the group can write":         {directory{mode: 0o775, uid: me}, me, openToIt},
		"others can write":            {directory{mode: 0o757, uid: me}, me, openToIt},
		"of another user":             {directory{mode: 0o700, uid: me + 1}, me, "it belongs to another user: name a new directory"},
		"of another user, writable":   {directory{mode: 0o777, uid: me + 1}, me, "it belongs to another user: name a new directory"},
		"root, of a user":             {directory{mode: 0o700, uid: me}, 0, ""},
		"root, others can write":      {directory{mode: 0o757, uid: me}, 0, openToIt},
		"open to all, as tmp is":      {directory{mode: fs.ModeSticky | 0o777, uid: me}, me, "others can write to it: name a new directory"},
		"private, with a sticky bit":  {directory{mode: fs.ModeSticky | 0o700, uid: me}, me, ""},
		"a list, the group can write": {directory{mode: 0o775, uid: me, acl: true}, me, byList},
		"a list, all can write":       {directory{mode: 0o777, uid: me, acl: true}, me, byList},
		"root, a list":                {directory{mode: 0o775, uid: me, acl: true}, 0, byList},
		// The rights of the group are the most that a list gives.
		"a list, nobody can write":      {directory{mode: 0o755, uid: me, acl: true}, me, ""},
		"a list, of another user":       {directory{mode: 0o775, uid: me + 1, acl: true}, me, "it belongs to another user: name a new directory"},
		"a list that can't be read":     {directory{mode: 0o775, uid: me, aclErr: fs.ErrPermission}, me, "its access control list (ACL) can't be read: permission denied: name a new directory"},
		"private, no answer for a list": {directory{mode: 0o700, uid: me, aclErr: fs.ErrPermission}, me, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkOnlyOurs(dir, tc.dir, tc.euid, tc.dir.hasACL)
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.EqError(t, err, tc.err)
			}
		})
	}
}

// Many systems give each user a group with the name of the user, and let it write to what the user
// makes: a directory from mkdir has the mode 0775 there. Usually nobody else is in this group.
func TestCheckOnlyOurs_OwnGroup(t *testing.T) {
	ci.Parallel(t)
	uid, gid := systemUser(t, true)
	other, otherGroup := systemUser(t, false)
	const refused = "others can write to it: run chmod go-w '/srv/backup', or name a new directory"
	for name, tc := range map[string]struct {
		dir  directory
		euid int
		err  string
	}{
		"the group of the user":        {directory{mode: 0o775, uid: uid, gid: gid}, uid, ""},
		"others by a list":             {directory{mode: 0o775, uid: uid, gid: gid, acl: true}, uid, "others may write to it by its access control list (ACL): name a new directory"},
		"others can write too":         {directory{mode: 0o777, uid: uid, gid: gid}, uid, refused},
		"only others can write":        {directory{mode: 0o757, uid: uid, gid: gid}, uid, refused},
		"another group":                {directory{mode: 0o775, uid: uid, gid: otherGroup}, uid, refused},
		"a group for several users":    {directory{mode: 0o775, uid: other, gid: otherGroup}, other, refused},
		"root, the group of a user":    {directory{mode: 0o775, uid: uid, gid: gid}, 0, refused},
		"root, a user with its group":  {directory{mode: 0o775, uid: uid, gid: 0}, 0, refused},
		"a user that the system lacks": {directory{mode: 0o775, uid: 1234567, gid: 1234567}, 1234567, refused},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkOnlyOurs("/srv/backup", tc.dir, tc.euid, tc.dir.hasACL)
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.EqError(t, err, tc.err)
			}
		})
	}
}

// systemUser returns a user of this system, but not root, and the primary group of that user, which
// has the name of the user or another one.
func systemUser(t *testing.T, ownGroup bool) (uid, gid int) {
	t.Helper()
	content, err := os.ReadFile("/etc/passwd")
	must.NoError(t, err)
	for line := range strings.Lines(string(content)) {
		fields := strings.Split(line, ":")
		if len(fields) < 4 {
			continue
		}
		g, err := user.LookupGroupId(fields[3])
		if err != nil || (g.Name == fields[0]) != ownGroup {
			continue
		}
		uid, uerr := strconv.Atoi(fields[2])
		gid, gerr := strconv.Atoi(fields[3])
		if uerr == nil && gerr == nil && uid > 0 && gid >= 0 {
			return uid, gid
		}
	}
	t.Fatalf("no user in /etc/passwd with a group of the same name: %t", ownGroup)
	return 0, 0
}

// A named pipe in the place of a file is not opened: this would wait for a program that writes to it.
func TestCopyDir_PipeOfOthers(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	d, err := openCopyDir(t.Context(), dir)
	must.NoError(t, err)
	defer d.close()
	must.NoError(t, d.Put(t.Context(), LatestKey, strings.NewReader("content"), 7, ""))
	file := filepath.Join(dir, LatestKey)
	must.NoError(t, os.Remove(file))
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Skipf("the file system of the test has no named pipes: %v", err)
	}
	must.EqError(t, d.undo(t.Context(), errors.New("no copy")),
		"no copy; not removed, because another program may have changed it: "+quoted(file))
}

// keepFiles has the removal of the files of a backup fail, also for root: there is a file in the place
// of their folder. It returns what is left then, as far as the copy knows.
func keepFiles(t *testing.T, file string) []string {
	t.Helper()
	folder := filepath.Dir(file)
	must.NoError(t, os.Rename(folder, folder+"-moved"))
	must.NoError(t, os.WriteFile(folder, nil, 0o600))
	return []string{filepath.Join(folder, StateKey), filepath.Join(folder, SecretStoreKeyKey),
		filepath.Join(folder, KeyringKey), filepath.Join(folder, ConsulKVKey)}
}

// link makes a link to a directory.
func link(t *testing.T, dir, link string) {
	t.Helper()
	must.NoError(t, os.Symlink(dir, link))
}

// private reports whether only the user has rights on a file.
func private(t *testing.T, file string) bool {
	t.Helper()
	info, err := os.Stat(file)
	must.NoError(t, err)
	return info.Mode().Perm()&0o077 == 0
}
