// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// lose takes the file system of a pool away: its directory is empty then. The
// function brings it back.
func (s *setup) lose(t *testing.T, dir string) (back func()) {
	t.Helper()
	away := filepath.Join(t.TempDir(), "file-system")
	must.NoError(t, os.Rename(dir, away))
	must.NoError(t, os.Mkdir(dir, 0o755))
	s.files.mount(dir, false)
	return func() {
		must.NoError(t, os.Remove(dir))
		must.NoError(t, os.Rename(away, dir))
		s.files.mount(dir, true)
	}
}

// mountedPool has the pool "far" on a mount, with a disk of "vm", and is closed.
func mountedPool(t *testing.T) (setup *setup, far string, src *structs.VMImageSource) {
	t.Helper()
	setup = newSetup(t)
	far = setup.second(t, "far")
	setup.files.mount(far, true)
	s := setup.open(t)
	src = setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "far", GiB)
	must.NoError(t, err)
	must.NoError(t, s.Close())
	setup.log.reset()
	return setup, far, src
}

func (b *lockedBuffer) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// The host starts without the mount. The directory below it is on the disk of the
// system, and must stay empty.
func TestOpen_LostMount(t *testing.T) {
	parallel(t)
	setup, far, src := mountedPool(t)
	back := setup.lose(t, far)

	s := setup.open(t)
	text := "the file system of " + far + " is not mounted"
	must.StrContains(t, setup.log.String(), text)
	problem := s.Space()[1].Problem
	must.StrContains(t, problem, `the pool "far" is gone`)
	must.StrContains(t, problem, text)
	must.StrContains(t, problem, filepath.Join(far, markerName)) // the way out
	must.ErrorContains(t, s.RemoveRootDisk("vm"), text)
	_, err := s.NewRootDisk(t.Context(), "vm2", src.Digest, "far", GiB)
	must.ErrorContains(t, err, text)
	must.SliceEmpty(t, names(t, far))

	// The other pool works.
	_, err = s.NewRootDisk(t.Context(), "vm3", src.Digest, "local", GiB)
	must.NoError(t, err)

	// The mount comes while the agent runs, and later it goes again.
	back()
	must.Eq(t, "", s.Space()[1].Problem)
	must.StrContains(t, setup.log.String(), `the pool can be used again: pool=far`)
	_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "far", GiB)
	must.ErrorContains(t, err, "has a disk already")
	if onWindows() {
		return // it does not move a directory with an open file
	}
	back = setup.lose(t, far)
	must.ErrorContains(t, s.RemoveRootDisk("vm"), text)
	must.SliceEmpty(t, names(t, far))
	back()
	must.NoError(t, s.RemoveRootDisk("vm"))
}

// The directory below the mount was a pool itself some time, perhaps with the same
// files.
func TestOpen_LostMountAboveAnOldPool(t *testing.T) {
	parallel(t)
	setup, far, _ := mountedPool(t)
	marker, err := os.ReadFile(filepath.Join(far, markerName))
	must.NoError(t, err)
	setup.lose(t, far)
	must.NoError(t, os.WriteFile(filepath.Join(far, markerName), marker, 0o600))
	s := setup.open(t)
	must.StrContains(t, s.Space()[1].Problem, "is not mounted")
	must.Eq(t, []string{markerName}, names(t, far))
}

// The mount is really given up, and the operator does what the error says.
func TestOpen_MountIsGivenUp(t *testing.T) {
	parallel(t)
	setup, far, src := mountedPool(t)
	setup.lose(t, far)
	s := setup.open(t)
	// The agent has to stop for it: it writes into the marker at once, and then nobody
	// sees any more that an operator made it.
	must.StrContains(t, s.Space()[1].Problem, "stop the agent, make an empty file "+filepath.Join(far, markerName))
	must.StrContains(t, s.Space()[1].Problem, "and start the agent")
	must.NoError(t, os.WriteFile(filepath.Join(far, markerName), nil, 0o600))
	must.Eq(t, "", s.Space()[1].Problem) // also without a new start
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "far", GiB)
	must.NoError(t, err)
	must.NoError(t, s.Close())

	setup.log.reset()
	s = setup.open(t)
	must.Eq(t, "", s.Space()[1].Problem)
	must.StrNotContains(t, setup.log.String(), "[WARN]")
}

func TestOpen_AnotherFileSystem(t *testing.T) {
	parallel(t)
	setup, far, src := mountedPool(t)
	setup.lose(t, far)
	setup.files.mount(far, true)
	s := setup.open(t)
	must.StrContains(t, setup.log.String(), "[WARN]")
	must.StrContains(t, setup.log.String(), "another file system is mounted at the pool, and it is a new pool now: pool=far")
	must.Eq(t, "", s.Space()[1].Problem)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "far", GiB)
	must.NoError(t, err)
}

// A directory that never was a mount is a pool too. But nobody can know if it should
// be one.
func TestOpen_NoMount(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	const text = "a new pool begins in a directory that is no mount of its own. If a file system belongs there, it is not mounted: pool=local"
	must.NoError(t, setup.open(t).Close())
	must.StrContains(t, setup.log.String(), "[WARN]")
	must.StrContains(t, setup.log.String(), text)
	must.StrContains(t, setup.log.String(), filepath.Base(setup.dir))

	// It is said once.
	setup.log.reset()
	must.NoError(t, setup.open(t).Close())
	must.StrNotContains(t, setup.log.String(), "[WARN]")

	// The pool is empty at the next start.
	setup.lose(t, setup.dir)
	setup.log.reset()
	s := setup.open(t)
	must.StrContains(t, setup.log.String(), "[WARN]")
	must.StrContains(t, setup.log.String(), "the pool was here before, and its files are gone")
	must.Eq(t, "", s.Space()[0].Problem)
	must.NoError(t, s.Close())

	// The first start with a mount is the usual one.
	setup = newSetup(t)
	setup.files.mount(setup.dir, true)
	must.NoError(t, setup.open(t).Close())
	must.StrNotContains(t, setup.log.String(), "[WARN]")

	// A directory becomes a mount.
	setup = newSetup(t)
	must.NoError(t, setup.open(t).Close())
	setup.lose(t, setup.dir)
	setup.files.mount(setup.dir, true)
	must.NoError(t, setup.open(t).Close())
	setup.files.mount(setup.dir, false)
	s = setup.open(t)
	must.StrContains(t, s.Space()[0].Problem, "is not mounted")
}

// Also the directory of the mount can be missing.
func TestOpen_KnownPathIsMissing(t *testing.T) {
	parallel(t)
	setup, far, _ := mountedPool(t)
	must.NoError(t, os.Rename(far, far+"-away"))
	s := setup.open(t)
	must.StrContains(t, s.Space()[1].Problem, far+" does not exist")
	must.Eq(t, "", s.Space()[0].Problem)
	must.NoError(t, os.Rename(far+"-away", far))
	must.Eq(t, "", s.Space()[1].Problem)
	must.NoError(t, s.RemoveRootDisk("vm"))
}

// Without what the store remembers a lost mount cannot be seen.
func TestOpen_Memory(t *testing.T) {
	parallel(t)
	setup, _, _ := mountedPool(t)
	file := filepath.Join(setup.state, memoryName)
	for _, text := range []string{"{", "null", ""} {
		must.NoError(t, os.WriteFile(file, []byte(text), 0o600))
		_, err := setup.tryOpen()
		must.ErrorContains(t, err, file)
		must.ErrorContains(t, err, "remove it")
	}
	must.NoError(t, os.Remove(file))
	must.NoError(t, setup.open(t).Close())

	// The directory of the agent is made if it is missing.
	setup.state = filepath.Join(t.TempDir(), "a", "b")
	must.NoError(t, setup.open(t).Close())
	must.FileExists(t, filepath.Join(setup.state, memoryName))
	setup.state = "relative"
	_, err := setup.tryOpen()
	must.ErrorContains(t, err, "full path")
}

// An image that belonged to another user can be another one now.
func TestOpen_ForeignImage(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	used, unused, good := setup.web.file("/used", []byte("used")), setup.web.file("/unused", []byte("unused")), setup.web.file("/good", []byte("good"))
	for _, src := range []*structs.VMImageSource{used, unused, good} {
		cacheImage(t, s, src)
	}
	_, err := s.NewRootDisk(context.Background(), "vm", used.Digest, "", GiB)
	must.NoError(t, err)
	must.NoError(t, s.Close())

	setup.sys.owner = func(info os.FileInfo) int {
		if info.Name() == fileOf(good.Digest) {
			return os.Geteuid()
		}
		return 107
	}
	setup.log.reset()
	setup.open(t)
	must.FileExists(t, imagePath(setup.dir, used)) // the disk needs it
	must.FileExists(t, imagePath(setup.dir, good))
	must.FileNotExists(t, imagePath(setup.dir, unused))
	must.Len(t, 3, names(t, filepath.Join(setup.dir, "images"))) // and the mark of the first one
	must.StrContains(t, setup.log.String(), "belonged to another user")
}

// It has its mark already, and somebody gave it away once more.
func TestOpen_ForeignImageAgain(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", []byte("good"))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "old", src.Digest, "", GiB)
	must.NoError(t, err)
	setup.sys.owner = func(os.FileInfo) int { return 107 }
	setup.log.reset()
	for range 2 {
		must.NoError(t, s.Close())
		s = setup.open(t)
		must.FileExists(t, markOf(setup, src))
	}
	must.StrContains(t, setup.log.String(), "belonged to another user")
	must.StrNotContains(t, setup.log.String(), "cannot write the mark")
}

// The mark of such an image cannot be written, for example in a full pool. The pool is
// opened all the same.
func TestOpen_ForeignImageWithoutMark(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", []byte("good"))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "old", src.Digest, "", GiB)
	must.NoError(t, err)
	must.NoError(t, s.Close())

	path := imagePath(setup.dir, src)
	mark := markOf(setup, src)
	setup.sys.owner = func(info os.FileInfo) int {
		if info.Name() == filepath.Base(path) {
			_ = os.Mkdir(mark, 0o700) // in its way
			return 107
		}
		return os.Geteuid()
	}
	setup.log.reset()
	s = setup.open(t)
	must.StrContains(t, setup.log.String(), "cannot write the mark")
	_, err = s.NewRootDisk(t.Context(), "new", src.Digest, "", GiB)
	must.ErrorContains(t, err, "not in the image cache")
	must.NoError(t, s.Image(t.Context(), request("new", src, GiB)))
	must.Eq(t, 2, setup.web.asked("/a"))
	must.FileNotExists(t, mark)
	must.NoError(t, s.Close())

	// The mark of an image that is gone goes too.
	setup.sys.owner = func(os.FileInfo) int { return os.Geteuid() }
	must.NoError(t, os.WriteFile(mark, nil, 0o600))
	must.NoError(t, os.Remove(path))
	setup.open(t)
	must.FileNotExists(t, mark)
}

// A new VM never gets an image that another user could change, whatever kept it from
// being removed at the start.
func TestCache_ForeignImageIsLoadedAgain(t *testing.T) {
	parallel(t)
	const evil = "fake disk of 4 bytes\nevil"
	for _, tc := range []struct {
		name   string
		away   string // the pool that comes back after the start
		isUsed bool   // by the disk of an old VM
	}{
		{"nothing is away", "", false},
		{"the pool of the cache is away", "local", false},
		{"another pool is away", "far", false},
		{"an old disk needs it", "", true},
	} {
		for _, starts := range []int{1, 2} {
			t.Run(fmt.Sprint(tc.name, ", start ", starts), func(t *testing.T) {
				setup := newSetup(t)
				far := setup.second(t, "far")
				s := setup.open(t)
				src := setup.web.file("/a", []byte("good"))
				cacheImage(t, s, src)
				if tc.isUsed {
					_, err := s.NewRootDisk(t.Context(), "old", src.Digest, "", GiB)
					must.NoError(t, err)
				}
				must.NoError(t, s.Close())
				path := imagePath(setup.dir, src)
				must.NoError(t, os.WriteFile(path, []byte(evil), 0o600))

				var isForeign atomic.Bool
				isForeign.Store(true)
				setup.sys.owner = func(info os.FileInfo) int {
					if isForeign.Load() && info.Name() == filepath.Base(path) {
						return 107
					}
					return os.Geteuid()
				}
				gone := map[string]string{"local": setup.dir, "far": far}[tc.away]
				for range starts {
					if gone != "" {
						must.NoError(t, os.Rename(gone, gone+"-away"))
					}
					s = setup.open(t)
					if gone != "" {
						must.NoError(t, os.Rename(gone+"-away", gone))
					}
					must.Eq(t, "", s.Space()[0].Problem+s.Space()[1].Problem)
					isForeign.Store(false) // it got its owner back
					if starts == 2 {
						must.NoError(t, s.Close())
						gone = ""
					}
				}
				if starts == 2 {
					s = setup.open(t)
				}

				_, err := s.NewRootDisk(t.Context(), "early", src.Digest, "", GiB)
				must.ErrorContains(t, err, "not in the image cache")
				must.NoError(t, s.Image(t.Context(), request("new", src, GiB)))
				must.Eq(t, 2, setup.web.asked("/a"))
				text, err := os.ReadFile(path)
				must.NoError(t, err)
				must.StrNotContains(t, string(text), "evil")

				// It is good from now on, also after the next start.
				must.NoError(t, s.Image(t.Context(), request("next", src, GiB)))
				must.NoError(t, s.Close())
				s = setup.open(t)
				must.NoError(t, s.Image(t.Context(), request("next", src, GiB)))
				must.Eq(t, 2, setup.web.asked("/a"))
				must.Eq(t, []string{filepath.Base(path)}, names(t, filepath.Dir(path)))
			})
		}
	}
}
