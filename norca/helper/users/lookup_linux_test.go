// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package users

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

func TestLookup_Linux(t *testing.T) {
	cases := []struct {
		username string

		expErr  error
		expUser *user.User
	}{
		{username: "nobody", expUser: &user.User{Username: "nobody", Uid: "65534", Gid: "65534", Name: "nobody", HomeDir: "/nonexistent"}}, // ubuntu
		{username: "root", expUser: &user.User{Username: "root", Uid: "0", Gid: "0", Name: "root", HomeDir: "/root"}},
		{username: "doesnotexist", expErr: errors.New("user: unknown user doesnotexist")},
	}

	for _, tc := range cases {
		t.Run(tc.username, func(t *testing.T) {
			u, err := Lookup(tc.username)
			if tc.expErr != nil {
				must.EqError(t, tc.expErr, err.Error())
			} else {
				must.Eq(t, tc.expUser, u)
			}
		})
	}
}

// openDir opens the directory of path.
func openDir(t *testing.T, path string) *taskfs.Dir {
	t.Helper()
	d, err := taskfs.OpenDir(filepath.Dir(path), filepath.Dir(path))
	must.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestWriteFileFor_Linux(t *testing.T) {
	// This is really how you have to retrieve umask. See `man 2 umask`
	umask := unix.Umask(0)
	unix.Umask(umask)

	path := filepath.Join(t.TempDir(), "secret.txt")
	contents := []byte("TOO MANY SECRETS")

	must.NoError(t, WriteFileFor(testlog.HCLogger(t), openDir(t, path), filepath.Base(path), contents, "nobody"))

	stat, err := os.Lstat(path)
	must.NoError(t, err)
	must.True(t, stat.Mode().IsRegular(),
		must.Sprintf("expected %s to be a regular file but found %#o", path, stat.Mode()))

	linuxStat, ok := stat.Sys().(*syscall.Stat_t)
	must.True(t, ok, must.Sprintf("expected stat.Sys() to be a *syscall.Stat_t but found %T", stat.Sys()))

	current, err := Current()
	must.NoError(t, err)

	if current.Username == "root" {
		t.Logf("Running as root: asserting %s is owned by nobody", path)
		nobody, err := Lookup("nobody")
		must.NoError(t, err)
		must.Eq(t, nobody.Uid, fmt.Sprintf("%d", linuxStat.Uid))
		must.Eq(t, 0o600&(^umask), int(stat.Mode()))
	} else {
		t.Logf("Running as non-root: asserting %s is world readable", path)
		must.Eq(t, current.Uid, fmt.Sprintf("%d", linuxStat.Uid))
		must.Eq(t, 0o666&(^umask), int(stat.Mode()))
	}
}

// TestSocketFileFor_Linux asserts that when running as root on Linux socket
// files are created with least permissions. If running as non-root then we
// leave the socket file as world writable.
func TestSocketFileFor_Linux(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.sock")

	logger := testlog.HCLogger(t)
	ln, err := SocketFileFor(logger, openDir(t, path), filepath.Base(path), "nobody")
	must.NoError(t, err)
	must.NotNil(t, ln)
	t.Cleanup(func() {
		_ = ln.Close()
	})

	stat, err := os.Lstat(path)
	must.NoError(t, err)
	must.False(t, stat.Mode().IsRegular(),
		must.Sprintf("expected %s to be a regular file but found %#o", path, stat.Mode()))

	linuxStat, ok := stat.Sys().(*syscall.Stat_t)
	must.True(t, ok, must.Sprintf("expected stat.Sys() to be a *syscall.Stat_t but found %T", stat.Sys()))

	current, err := Current()
	must.NoError(t, err)

	if current.Username == "root" {
		t.Logf("Running as root: asserting %s is owned by nobody", path)
		nobody, err := Lookup("nobody")
		must.NoError(t, err)
		must.Eq(t, nobody.Uid, fmt.Sprintf("%d", linuxStat.Uid))
		must.Eq(t, 0o600, int(stat.Mode().Perm()))
	} else {
		t.Logf("Running as non-root: asserting %s is world writable", path)
		must.Eq(t, current.Uid, fmt.Sprintf("%d", linuxStat.Uid))
		must.Eq(t, 0o666, int(stat.Mode().Perm()))
	}
}

// The task can put a link at the name before the client writes. The file behind it
// keeps its contents, its owner and its mode.
func TestWriteFileFor_Links(t *testing.T) {
	for _, tc := range []struct {
		name string
		link func(host, path string) error
	}{
		{"symbolic link", os.Symlink},
		{"hard link", os.Link},
	} {
		for _, username := range []string{"nobody", "", "doesnotexist"} {
			t.Run(tc.name+" for user "+username, func(t *testing.T) {
				host := filepath.Join(t.TempDir(), "host")
				must.NoError(t, os.WriteFile(host, []byte("host content"), 0o640))
				before, err := os.Stat(host)
				must.NoError(t, err)
				dir := t.TempDir()
				path := filepath.Join(dir, "norca_token")
				must.NoError(t, tc.link(host, path))

				must.NoError(t, WriteFileFor(testlog.HCLogger(t), openDir(t, path), "norca_token", []byte("token"), username))
				b, err := os.ReadFile(path)
				must.NoError(t, err)
				must.Eq(t, "token", string(b))
				fi, err := os.Lstat(path)
				must.NoError(t, err)
				must.True(t, fi.Mode().IsRegular())

				b, err = os.ReadFile(host)
				must.NoError(t, err)
				must.Eq(t, "host content", string(b))
				after, err := os.Stat(host)
				must.NoError(t, err)
				must.Eq(t, before.Mode(), after.Mode())
				must.Eq(t, before.Sys().(*syscall.Stat_t).Uid, after.Sys().(*syscall.Stat_t).Uid)
				entries, err := os.ReadDir(dir)
				must.NoError(t, err)
				must.Len(t, 1, entries)
			})
		}
	}
}

// When neither way works, the error says why the first one failed too.
func TestWriteFileFor_BothErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.txt")
	must.NoError(t, os.MkdirAll(filepath.Join(path, "sub"), 0o755))
	err := WriteFileFor(testlog.HCLogger(t), openDir(t, path), "secret.txt", []byte("x"), "doesnotexist")
	must.ErrorContains(t, err, "doesnotexist")
	must.ErrorContains(t, err, "secret.txt")
}

// A file that does not get its owner is readable for everyone on the node, and
// the log says so, with a warning when it should have worked.
func TestWriteFileFor_LogsFallback(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	// a user that the node knows, and to whom no file can be given
	globalCache.lock.Lock()
	globalCache.users["brokenid"] = &entry[*user.User]{&user.User{Username: "brokenid", Uid: "x"}, time.Now()}
	globalCache.lock.Unlock()

	for _, tc := range []struct {
		username string
		want     string
	}{
		{username: "nobody"},
		{username: ""},
		{username: "doesnotexist", want: "[DEBUG] file is readable for all users"},
		{username: "brokenid", want: "[WARN]  file is readable for all users"},
	} {
		t.Run(tc.username, func(t *testing.T) {
			var out bytes.Buffer
			logger := hclog.New(&hclog.LoggerOptions{Output: &out, Level: hclog.Debug})
			path := filepath.Join(t.TempDir(), "secret.txt")
			must.NoError(t, WriteFileFor(logger, openDir(t, path), "secret.txt", []byte("SECRET"), tc.username))
			fi, err := os.Stat(path)
			must.NoError(t, err)
			if tc.want == "" {
				must.Eq(t, "", out.String())
				return
			}
			must.Eq(t, 0o004, fi.Mode().Perm()&0o004)
			must.StrContains(t, out.String(), tc.want)
			must.StrContains(t, out.String(), path)
			must.StrNotContains(t, out.String(), "SECRET")
		})
	}
}
