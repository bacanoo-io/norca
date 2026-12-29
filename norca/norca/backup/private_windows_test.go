// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/shoenig/test/must"
	"golang.org/x/sys/windows"

	"github.com/bacanoo-io/norca/norca/ci"
)

// The rights stay when those of the parent change later, and go to what is in the directory.
func TestMkdirPrivate(t *testing.T) {
	ci.Parallel(t)
	for name, mkdir := range map[string]func(parent, name string) error{
		"by its path": func(parent, name string) error { return mkdirPrivate(filepath.Join(parent, name)) },
		"in an open directory": func(parent, name string) error {
			root, err := os.OpenRoot(filepath.Dir(parent))
			must.NoError(t, err)
			defer root.Close()
			return mkdirPrivateAt(root, filepath.Base(parent)+"/"+name)
		},
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "copy")
			must.NoError(t, mkdir(parent, "copy"))
			openToAll(t, parent)
			must.True(t, private(t, dir))

			sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
			must.NoError(t, err)
			dacl, _, err := sd.DACL()
			must.NoError(t, err)
			must.Eq(t, 3, dacl.AceCount)
			for i := range uint32(dacl.AceCount) {
				var ace *windows.ACCESS_ALLOWED_ACE
				must.NoError(t, windows.GetAce(dacl, i, &ace))
				must.Eq(t, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE, int(ace.Header.AceFlags))
			}

			err = mkdir(parent, "copy")
			must.ErrorIs(t, err, fs.ErrExist)
			must.ErrorContains(t, err, "mkdir "+dir+": ")
		})
	}
}

// keepFiles has the removal of a file of a backup fail, as another program does that reads it. It
// returns what is left then: the directory of the year has nothing else in it.
func keepFiles(t *testing.T, file string) []string {
	t.Helper()
	f, err := os.Open(file)
	must.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	return []string{filepath.Join(file, "..", "..", "..", "..")}
}

// Nobody is told to delete a directory that has something of others in it, and the first error of
// the removal is the one that is told.
func TestCopyToDirectory_NotRemovedBesideOthers(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, t.TempDir())
	folder := filepath.Join(opts.Dir, filepath.FromSlash(env.record.Path))
	var expected map[string]string
	opts.ReadState = func(r io.Reader) error {
		_, err := io.Copy(io.Discard, r)
		must.NoError(t, err)
		keepFiles(t, filepath.Join(folder, KeyringKey))
		expected = env.backupOfOthers(t, opts.Dir)
		return errors.New("not a state")
	}
	_, err := CopyToDirectory(t.Context(), env.from, opts)
	month := filepath.Join(folder, "..", "..") // the one of the year has another backup too
	must.ErrorContains(t, err, "not a state; before the next run delete "+quoted(month)+
		", which this run could not remove: removeat "+env.record.Path+"/"+KeyringKey+": ")
	left := contents(t, opts.Dir)
	delete(left, env.record.Path+"/"+KeyringKey)
	must.Eq(t, expected, left)
}

// A virus scanner reads the temporary file of an object when it gets its name. That fails then, and
// the file is removed as soon as the scanner is done. If it never is, the error names the file.
func TestCopyDir_ScannerAtTheRename(t *testing.T) {
	ci.Parallel(t)
	for _, ends := range []bool{true, false} {
		t.Run(map[bool]string{true: "it ends", false: "it does not end"}[ends], func(t *testing.T) {
			ci.Parallel(t)
			dir := t.TempDir()
			d, err := openCopyDir(dir)
			must.NoError(t, err)
			defer d.close()
			must.NoError(t, d.makeFolder("2026/12/29/a"))

			var scanner *os.File
			err = d.Put(t.Context(), LatestKey, readerFunc(func([]byte) (int, error) {
				tmp, err := filepath.Glob(filepath.Join(dir, "."+LatestKey+tmpMarker+"*"))
				must.NoError(t, err)
				must.Len(t, 1, tmp)
				scanner, err = os.Open(tmp[0])
				must.NoError(t, err)
				return 0, io.EOF
			}), 0, "")
			must.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
			t.Cleanup(func() { scanner.Close() })

			if ends {
				time.AfterFunc(300*time.Millisecond, func() { scanner.Close() })
				must.EqError(t, d.undo(t.Context(), errors.New("no copy")), "no copy")
				d.close()
				must.NoError(t, os.Remove(dir), must.Sprint("something is left"))
				return
			}
			must.ErrorContains(t, d.undo(t.Context(), errors.New("no copy")),
				"no copy; before the next run delete "+quoted(scanner.Name())+", which this run could not remove: ")
			must.Len(t, 1, files(t, dir))
		})
	}
}

// A virus scanner reads new files for a moment, and Windows does not remove them in this time.
func TestCopyToDirectory_Scanner(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, filepath.Join(t.TempDir(), "copy"))
	opts.ReadState = func(io.Reader) error {
		f, err := os.Open(filepath.Join(opts.Dir, filepath.FromSlash(env.record.Path), KeyringKey))
		must.NoError(t, err)
		time.AfterFunc(300*time.Millisecond, func() { f.Close() })
		return errors.New("not a state")
	}
	_, err := CopyToDirectory(t.Context(), env.from, opts)
	must.ErrorContains(t, err, "not a state")
	_, err = os.Stat(opts.Dir)
	must.ErrorIs(t, err, fs.ErrNotExist)
}

// link makes a link to a directory: a junction, as a symbolic link needs a right of its own.
func link(t *testing.T, dir, link string) {
	t.Helper()
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, dir).CombinedOutput()
	must.NoError(t, err, must.Sprint(string(out)))
}

// openToAll gives everybody all rights on a directory and what is made in it, as a disk of its
// own often does.
func openToAll(t *testing.T, dir string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)")
	must.NoError(t, err)
	dacl, _, err := sd.DACL()
	must.NoError(t, err)
	must.NoError(t, windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
}

// private reports whether only the user, the system and its administrators have rights on a file.
func private(t *testing.T, file string) bool {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(file, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	must.NoError(t, err)
	dacl, _, err := sd.DACL()
	must.NoError(t, err)
	must.NotNil(t, dacl)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	must.NoError(t, err)
	mine := false
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		must.NoError(t, windows.GetAce(dacl, i, &ace))
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case sid.Equals(user.User.Sid):
			mine = true
		case sid.IsWellKnown(windows.WinLocalSystemSid), sid.IsWellKnown(windows.WinBuiltinAdministratorsSid):
		default:
			return false
		}
	}
	return mine
}
