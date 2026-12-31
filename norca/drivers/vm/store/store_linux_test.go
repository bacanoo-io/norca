// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

const (
	guests = 54321 // a group that the image belongs to
	nobody = 65534
)

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
}

// mountTmpfs returns a file system of its own with this size, and the path below.
func mountTmpfs(t *testing.T, size string) string {
	t.Helper()
	needRoot(t)
	dir := realDir(t, t.TempDir())
	if err := unix.Mount("tmpfs", dir, "tmpfs", 0, "size="+size); err != nil {
		t.Skip("needs the right to mount:", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) })
	return dir
}

type rights struct {
	mode     fs.FileMode
	uid, gid uint32
}

func rightsOf(t *testing.T, path string) rights {
	t.Helper()
	info, err := os.Stat(path)
	must.NoError(t, err)
	at := info.Sys().(*syscall.Stat_t)
	return rights{info.Mode().Perm(), at.Uid, at.Gid}
}

// Not parallel: the umask belongs to the whole program.
func TestStore_Rights(t *testing.T) {
	needRoot(t)
	for _, mask := range []int{0, 0o077} {
		setup := newSetup(t)
		setup.group = guests
		src := setup.web.file("/debian", []byte("image"))
		func() {
			defer syscall.Umask(syscall.Umask(mask))
			s, err := setup.tryOpen()
			must.NoError(t, err)
			defer s.Close()
			must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
			root, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
			must.NoError(t, err)

			for _, dir := range []string{"images", "vms", "tmp", "vms/vm"} {
				must.Eq(t, rights{0o711, 0, 0}, rightsOf(t, filepath.Join(setup.dir, dir)), must.Sprint(dir))
			}
			must.Eq(t, rights{0o640, 0, guests}, rightsOf(t, imagePath(setup.dir, src)))
			// The disk is that of one VM. Who starts the VM gives it away.
			must.Eq(t, rights{0o600, 0, 0}, rightsOf(t, root.Path))
			must.Eq(t, rights{0o600, 0, 0}, rightsOf(t, filepath.Join(setup.dir, "vms/vm/disk.json")))
			must.Eq(t, rights{0o600, 0, 0}, rightsOf(t, filepath.Join(setup.dir, markerName)))

			// The user of the VMs reads the image and cannot change it. It cannot see
			// which images there are, and others cannot read one.
			must.NoError(t, os.Chmod(setup.dir, 0o755))
			must.NoError(t, os.Chmod(filepath.Dir(setup.dir), 0o755))
			image := imagePath(setup.dir, src)
			must.NoError(t, runAs(guests, "cat", image))
			must.Error(t, runAs(guests, "sh", "-c", `echo x >> "$0"`, image))
			must.Error(t, runAs(guests, "rm", "-f", image))
			must.Error(t, runAs(guests, "ls", filepath.Dir(image)))
			must.Error(t, runAs(nobody, "cat", image))
			must.NoError(t, s.Close())
		}()

		// The next agent has another group, and somebody gave the image away. The disk
		// needs it, so it stays, and nobody else can change it any more.
		setup.group = guests + 1
		setup.sys.owner = ownerOf
		image := imagePath(setup.dir, src)
		giveAway := func() {
			t.Helper()
			must.NoError(t, os.WriteFile(image, []byte("fake disk of 4 bytes\nevil"), 0o600))
			must.NoError(t, os.Chown(image, nobody, nobody))
			must.NoError(t, os.Chmod(image, 0o666))
		}
		giveAway()
		s := setup.open(t)
		mark := markOf(setup, src)
		must.SliceContainsAll(t, []string{filepath.Base(image), filepath.Base(mark)}, names(t, filepath.Dir(image)))
		must.Eq(t, rights{0o640, 0, guests + 1}, rightsOf(t, image))
		must.Eq(t, rights{0o600, 0, 0}, rightsOf(t, mark))
		_, err := s.NewRootDisk(t.Context(), "new", src.Digest, "", GiB)
		must.ErrorContains(t, err, "not in the image cache")

		loadsAgain := func(s *Store) {
			t.Helper()
			must.NoError(t, s.Image(t.Context(), request("new", src, GiB)))
			must.Eq(t, []string{filepath.Base(image)}, names(t, filepath.Dir(image)))
			must.Eq(t, rights{0o640, 0, guests + 1}, rightsOf(t, image))
			text, err := os.ReadFile(image)
			must.NoError(t, err)
			must.StrNotContains(t, string(text), "evil")
		}
		loadsAgain(s)
		must.NoError(t, s.Close())

		// The mark cannot be written. The rights say it then.
		giveAway()
		setup.sys.owner = func(info os.FileInfo) int {
			if info.Name() == filepath.Base(image) {
				_ = os.Mkdir(mark, 0o700) // in its way
			}
			return ownerOf(info)
		}
		s = setup.open(t)
		must.Eq(t, rights{0o650, 0, guests + 1}, rightsOf(t, image))
		must.NoError(t, s.Close())
		must.NoError(t, os.Remove(mark))
		setup.sys.owner = ownerOf
		s = setup.open(t)
		must.Eq(t, rights{0o640, 0, guests + 1}, rightsOf(t, image))
		must.FileExists(t, mark)
		loadsAgain(s)

		// No disk needs it, so it goes at once.
		must.NoError(t, s.RemoveRootDisk("vm"))
		must.NoError(t, s.Close())
		giveAway()
		s = setup.open(t)
		must.Eq(t, []string{}, names(t, filepath.Dir(image)))
		loadsAgain(s)
		must.NoError(t, s.Close())
	}
}

// runAs starts a program as a user who has only this group.
func runAs(group uint32, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nobody, Gid: group}}
	return cmd.Run()
}

func TestStore_WithoutAGroup(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	must.Eq(t, 0o600, rightsOf(t, imagePath(setup.dir, src)).mode)
}

func TestSpaceOf(t *testing.T) {
	parallel(t)
	one, two := mountTmpfs(t, "64m"), mountTmpfs(t, "32m")
	before, err := spaceOf(one)
	must.NoError(t, err)
	must.Eq(t, 64*MiB, before.total)
	must.Eq(t, 64*MiB, before.free)

	dir := filepath.Join(one, "dir")
	must.NoError(t, os.Mkdir(dir, 0o700))
	must.NoError(t, os.WriteFile(filepath.Join(dir, "file"), content("x", 16*MiB), 0o600))
	after, err := spaceOf(dir)
	must.NoError(t, err)
	must.Eq(t, fileSystem{id: before.id, total: 64 * MiB, free: 48 * MiB}, after)

	other, err := spaceOf(two)
	must.NoError(t, err)
	must.NotEq(t, before.id, other.id)
	_, err = spaceOf(filepath.Join(one, "missing"))
	must.ErrorIs(t, err, fs.ErrNotExist)
}

// The store of an agent, with nothing replaced but the format. It needs no server,
// because the image is there already.
func TestOpen_WithTheRealSystem(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	src := setup.web.file("/debian", []byte("image"))
	setup.dir = mountTmpfs(t, "64m")
	setup.pools[0].Path = setup.dir
	first := setup.open(t)
	cacheImage(t, first, src)
	must.NoError(t, first.Close())

	setup.pools[0].Reserved = "25%"
	s, err := Open(setup.pools, setup.cache, setup.state, -1, setup.format, first.log)
	must.NoError(t, err)
	defer s.Close()
	must.Eq(t, 64*MiB, s.Space()[0].TotalBytes)
	_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "", 49*MiB)
	must.ErrorIs(t, err, ErrNoSpace)
	_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "", 47*MiB)
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(filepath.Join(setup.dir, "written-by-guests"), content("x", 50*MiB), 0o600))
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "", 1)
	must.ErrorIs(t, err, ErrNoSpace)
	must.ErrorContains(t, err, "are reserved")
}

// The space was there when the store looked, and the guests took it then.
func TestStore_FileSystemFull(t *testing.T) {
	parallel(t)
	for _, tc := range []struct{ name, size string }{
		{"while the file comes", "2m"},
		{"in the conversion", "5m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newSetup(t)
			setup.dir = mountTmpfs(t, tc.size)
			setup.pools[0].Path = setup.dir
			s := setup.open(t)
			src := setup.web.file("/debian", content("debian", 3*MiB))
			err := s.Image(t.Context(), request("vm", src, GiB))
			must.ErrorIs(t, err, unix.ENOSPC)
			must.ErrorIs(t, err, ErrNoSpace)
			must.ErrorContains(t, err, `the pool "local" is full`)
			must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "images")))
			nothingLeft(t, s)
		})
	}

	// A disk of a full pool can go.
	setup := newSetup(t)
	setup.dir = mountTmpfs(t, "2m")
	setup.pools[0].Path = setup.dir
	s := setup.open(t)
	src := setup.web.file("/debian", content("debian", 200<<10))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.NoError(t, err)
	full, err := os.Create(filepath.Join(setup.dir, "written-by-guests"))
	must.NoError(t, err)
	defer full.Close()
	for err == nil {
		_, err = full.Write(make([]byte, 4096))
	}
	must.ErrorIs(t, err, unix.ENOSPC)
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "", GiB)
	must.ErrorIs(t, err, ErrNoSpace)
	must.Eq(t, []string{"vm"}, names(t, filepath.Join(setup.dir, "vms")))
	must.NoError(t, s.RemoveRootDisk("vm"))
	nothingLeft(t, s)
}

// A pool that is in use cannot be unmounted, only taken out of the tree. Nothing
// comes into the directory below then.
func TestPool_Unmounted(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.dir = mountTmpfs(t, "64m")
	setup.pools[0].Path = setup.dir
	s := setup.open(t)
	src := setup.web.file("/debian", content("debian", 3*MiB))
	cacheImage(t, s, src)

	late, open, _ := setup.web.gate("/late", content("late", 3*MiB), 2<<20)
	call := inBackground(func() error { return s.Image(t.Context(), request("vm", late, GiB)) })
	eventually(t, "a part came", func() bool { return len(names(t, filepath.Join(setup.dir, "tmp"))) == 1 })
	must.ErrorIs(t, unix.Unmount(setup.dir, 0), unix.EBUSY)
	must.NoError(t, unix.Unmount(setup.dir, unix.MNT_DETACH))

	const text = `the pool "local" is gone`
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.ErrorContains(t, err, text)
	must.ErrorContains(t, s.RemoveRootDisk("vm"), text)
	must.StrContains(t, s.Space()[0].Problem, text)
	close(open)
	must.Error(t, result(t, call))
	must.SliceEmpty(t, names(t, setup.dir))
}

// Two mounts of one directory are one pool.
func TestOpen_BindMount(t *testing.T) {
	parallel(t)
	needRoot(t)
	setup := newSetup(t)
	other := realDir(t, t.TempDir())
	if err := unix.Mount(setup.dir, other, "", unix.MS_BIND, ""); err != nil {
		t.Skip("needs the right to mount:", err)
	}
	defer func() { must.NoError(t, unix.Unmount(other, 0)) }()
	setup.pools = append(setup.pools, PoolConfig{Name: "second", Path: other, Reserved: "0%", Overcommit: 1})
	_, err := setup.tryOpen()
	must.ErrorContains(t, err, "same directory")
}

// bind mounts a directory at another one, and returns the way back.
func bind(t *testing.T, from, to string) (unmount func()) {
	t.Helper()
	if err := unix.Mount(from, to, "", unix.MS_BIND, ""); err != nil {
		t.Skip("needs the right to mount:", err)
	}
	unmount = sync.OnceFunc(func() { must.NoError(t, unix.Unmount(to, unix.MNT_DETACH)) })
	t.Cleanup(unmount)
	return unmount
}

func TestIsMount(t *testing.T) {
	parallel(t)
	needRoot(t)
	is := func(dir string) bool {
		file, err := os.Open(dir)
		must.NoError(t, err)
		defer file.Close()
		mount, err := isMount(file)
		must.NoError(t, err)
		return mount
	}
	plain, bound, own := realDir(t, t.TempDir()), realDir(t, t.TempDir()), mountTmpfs(t, "8m")
	below := filepath.Join(own, "below")
	must.NoError(t, os.Mkdir(below, 0o700))
	must.False(t, is(plain))
	must.False(t, is(bound))
	must.True(t, is(own))
	must.False(t, is(below))
	must.True(t, is("/"))
	unmount := bind(t, plain, bound) // the same file system
	must.True(t, is(bound))
	must.False(t, is(plain))
	unmount()
	must.False(t, is(bound))
}

// The mount of a pool is missing at the start, comes, goes while the agent runs, and
// comes again. Nothing of the system is replaced but the format and the server.
func TestOpen_RealMount(t *testing.T) {
	parallel(t)
	needRoot(t)
	setup := newSetup(t)
	files, far := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	setup.pools = append(setup.pools, PoolConfig{Name: "far", Path: far, Reserved: "0%", Overcommit: 1000})
	setup.pools[0].Overcommit = 1000
	setup.sys.space, setup.sys.mounted, setup.sys.owner = spaceOf, isMount, ownerOf
	unmount := bind(t, files, far)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "far", MiB)
	must.NoError(t, err)
	must.NoError(t, s.Close())
	unmount()

	text := "the file system of " + far + " is not mounted"
	s = setup.open(t)
	must.StrContains(t, s.Space()[1].Problem, text)
	must.ErrorContains(t, s.RemoveRootDisk("vm"), text)
	must.SliceEmpty(t, names(t, far))

	unmount = bind(t, files, far)
	must.Eq(t, "", s.Space()[1].Problem)
	must.Eq(t, []string{filepath.Join(far, "vms", "vm")}, s.Strays(func(string) bool { return false }))
	unmount()
	must.ErrorContains(t, s.RemoveRootDisk("vm"), text)
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "far", MiB)
	must.ErrorContains(t, err, text)
	must.SliceEmpty(t, names(t, far))

	unmount = bind(t, files, far)
	must.NoError(t, s.RemoveRootDisk("vm"))
	must.SliceEmpty(t, names(t, filepath.Join(files, "vms")))
	must.NoError(t, s.Close())
	unmount()

	// The mount is given up.
	must.NoError(t, os.WriteFile(filepath.Join(far, markerName), nil, 0o600))
	s = setup.open(t)
	must.Eq(t, "", s.Space()[1].Problem)
	must.NoError(t, s.Close())
}

// A new file system is at the path of a pool while the agent runs.
func TestPool_NewFileSystemWhileItRuns(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.dir = mountTmpfs(t, "64m")
	setup.pools[0].Path = setup.dir
	setup.sys.space, setup.sys.mounted = spaceOf, isMount
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	must.NoError(t, s.Image(t.Context(), request("vm", src, MiB)))
	must.NoError(t, unix.Unmount(setup.dir, unix.MNT_DETACH))
	must.StrContains(t, s.Space()[0].Problem, "is not mounted")
	must.NoError(t, unix.Mount("tmpfs", setup.dir, "tmpfs", 0, "size=32m"))
	must.Eq(t, 32*MiB, s.Space()[0].TotalBytes)
	must.StrContains(t, setup.log.String(), "another file system is mounted at the pool")
	must.NoError(t, s.Image(t.Context(), request("vm", src, MiB)))
	must.Eq(t, 2, setup.web.asked("/debian"))
}

// The files of a disk cannot be deleted. It has left its place, and its space is
// taken until a later call deletes them.
func TestRootDisk_RemovedLater(t *testing.T) {
	parallel(t)
	needRoot(t)
	setup := newSetup(t)
	busy := ""
	s := setup.steps(t, func(name string) error {
		if name != "disk-gone" || busy != "" {
			return nil
		}
		tmp := filepath.Join(setup.dir, "tmp")
		busy = filepath.Join(tmp, names(t, tmp)[0], "busy")
		must.NoError(t, os.Mkdir(busy, 0o700))
		return unix.Mount("tmpfs", busy, "tmpfs", 0, "size=1m")
	})
	unmount := sync.OnceFunc(func() { must.NoError(t, unix.Unmount(busy, unix.MNT_DETACH)) })
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", 600*GiB)
	must.NoError(t, err)
	must.ErrorIs(t, s.RemoveRootDisk("vm"), unix.EBUSY)
	defer unmount()
	must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "vms")))
	must.ErrorIs(t, s.Image(t.Context(), request("other", src, 600*GiB)), ErrNoSpace)
	unmount()
	must.NoError(t, s.RemoveRootDisk("vm"))
	nothingLeft(t, s)
	must.NoError(t, s.Image(t.Context(), request("other", src, 600*GiB)))
}
