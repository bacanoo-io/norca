// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// TestSeed_InLinux gives the disk to the kernel, as a guest does, and runs the
// script of the vendor data as it is. It writes /etc/norca and a loop device, so
// it is only for a container that is thrown away: as root, with loop devices, and
// with NORCA_SEED_MOUNT_TESTS=1.
func TestSeed_InLinux(t *testing.T) {
	if os.Getenv("NORCA_SEED_MOUNT_TESTS") != "1" {
		t.Skip("NORCA_SEED_MOUNT_TESTS=1 is not set")
	}
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		must.NoError(t, err, must.Sprint(name, args, string(out)))
		return strings.TrimSpace(string(out))
	}

	c := content()
	c.Env["TEXT"] = "it's\ntwo"
	for _, name := range []string{"local/-rf", "local/line\nbreak", `local/"q"`, "local/k\xe9", "local/" + strings.Repeat("d/", 150) + "end"} {
		c.Files = append(c.Files, File{Path: name, Mode: 0o666, Data: []byte(name)})
	}
	dir := t.TempDir()
	image := filepath.Join(dir, "seed.iso")
	must.NoError(t, os.WriteFile(image, write(t, c), 0o600))
	device := run("losetup", "--find", "--show", "--read-only", image)
	t.Cleanup(func() { _ = exec.Command("losetup", "--detach", device).Run() })
	must.Eq(t, "cidata", run("blkid", "-p", "-o", "value", "-s", "LABEL", device))
	must.Eq(t, "iso9660", run("blkid", "-p", "-o", "value", "-s", "TYPE", device))

	mnt := filepath.Join(dir, "mnt")
	must.NoError(t, os.Mkdir(mnt, 0o700))
	run("mount", "-t", "iso9660", "-o", "ro", device, mnt)
	t.Cleanup(func() { _ = exec.Command("umount", mnt).Run() })
	entries, err := os.ReadDir(mnt)
	must.NoError(t, err)
	want := readISO(t, write(t, c))
	must.Len(t, len(want.files), entries)
	for name, file := range want.files {
		data, err := os.ReadFile(filepath.Join(mnt, name))
		must.NoError(t, err)
		must.Eq(t, string(file.content), string(data))
		fi, err := os.Stat(filepath.Join(mnt, name))
		must.NoError(t, err)
		must.Eq(t, 0o400, fi.Mode())
		must.True(t, fi.ModTime().Equal(diskTime))
		must.Eq(t, 0, fi.Sys().(*syscall.Stat_t).Uid)
	}

	must.NoError(t, os.MkdirAll(filepath.Join(GuestDir, "local"), 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(GuestDir, "local", "old"), nil, 0o600))
	script := filepath.Join(dir, "script")
	must.NoError(t, os.WriteFile(script, []byte(strings.TrimPrefix(string(bootScript(GuestDir, "/run")), "#cloud-boothook\n")), 0o700))
	for range 2 {
		must.Eq(t, "", run(script))
	}
	must.FileNotExists(t, filepath.Join(GuestDir, "local", "old"))
	for _, f := range c.Files {
		path := filepath.Join(GuestDir, f.Path)
		fi, err := os.Lstat(path)
		must.NoError(t, err)
		must.Eq(t, f.Mode.Perm()&^0o022, fi.Mode().Perm())
		must.Eq(t, 0, fi.Sys().(*syscall.Stat_t).Uid)
		if fi.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			must.NoError(t, err)
			must.Eq(t, string(f.Data), string(data))
		}
	}
	must.Eq(t, "it's\ntwo", run("sh", "-c", ". "+GuestDir+"/env; printf %s \"$TEXT\""))
	left, err := filepath.Glob("/run/norca-seed.*")
	must.NoError(t, err)
	must.SliceEmpty(t, left)
	must.ErrorIs(t, unix.Access(GuestDir+".new", unix.F_OK), unix.ENOENT)
}
