// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package backup

import (
	"io/fs"
	"os"
	"path/filepath"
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
}

func (d directory) Mode() fs.FileMode { return fs.ModeDir | d.mode }
func (d directory) Sys() any          { return &syscall.Stat_t{Uid: uint32(d.uid), Gid: uint32(d.gid)} }

func TestCheckOnlyOurs(t *testing.T) {
	ci.Parallel(t)
	const (
		me       = 1234567 // nobody has this ID
		dir      = "/srv/it's a backup"
		openToIt = `others can write to it: run chmod go-w '/srv/it'\''s a backup', or name a new directory`
	)
	for name, tc := range map[string]struct {
		dir  directory
		euid int
		err  string
	}{
		"private":                    {directory{mode: 0o700, uid: me}, me, ""},
		"others can read":            {directory{mode: 0o755, uid: me}, me, ""},
		"the group can write":        {directory{mode: 0o775, uid: me}, me, openToIt},
		"others can write":           {directory{mode: 0o757, uid: me}, me, openToIt},
		"of another user":            {directory{mode: 0o700, uid: me + 1}, me, "it belongs to another user: name a new directory"},
		"of another user, writable":  {directory{mode: 0o777, uid: me + 1}, me, "it belongs to another user: name a new directory"},
		"root, of a user":            {directory{mode: 0o700, uid: me}, 0, ""},
		"root, others can write":     {directory{mode: 0o757, uid: me}, 0, openToIt},
		"open to all, as tmp is":     {directory{mode: fs.ModeSticky | 0o777, uid: me}, me, "others can write to it: name a new directory"},
		"private, with a sticky bit": {directory{mode: fs.ModeSticky | 0o700, uid: me}, me, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkOnlyOurs(dir, tc.dir, tc.euid)
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.EqError(t, err, tc.err)
			}
		})
	}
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
