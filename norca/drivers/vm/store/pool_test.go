// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

func TestOpen_Refuses(t *testing.T) {
	parallel(t)
	second := func(s *setup, path string) {
		s.pools = append(s.pools, PoolConfig{Name: "second", Path: path, Reserved: "0%", Overcommit: 1})
	}
	for _, tc := range []struct {
		name string
		with func(t *testing.T, s *setup)
		text string
	}{
		{"no pool", func(_ *testing.T, s *setup) { s.pools = nil }, "no pool"},
		{"a pool without a name", func(_ *testing.T, s *setup) { s.pools[0].Name = "" }, "name"},
		{"two with one name", func(t *testing.T, s *setup) {
			second(s, t.TempDir())
			s.pools[1].Name = "local"
		}, `two pools have the name "local"`},
		// A mount that is missing must not fill the disk of the system.
		{"a path that is not there", func(_ *testing.T, s *setup) {
			s.pools[0].Path = filepath.Join(s.dir, "missing")
		}, "does not exist"},
		{"no path", func(_ *testing.T, s *setup) { s.pools[0].Path = "" }, "full path"},
		{"a path that is not full", func(_ *testing.T, s *setup) { s.pools[0].Path = "vms" }, "full path"},
		{"a file", func(t *testing.T, s *setup) {
			s.pools[0].Path = filepath.Join(s.dir, "file")
			must.NoError(t, os.WriteFile(s.pools[0].Path, nil, 0o600))
		}, "not a directory"},
		{"no reserve", func(_ *testing.T, s *setup) { s.pools[0].Reserved = "" }, "reserved"},
		{"a reserve below zero", func(_ *testing.T, s *setup) { s.pools[0].Reserved = "-1%" }, "reserved"},
		{"all is reserved", func(_ *testing.T, s *setup) { s.pools[0].Reserved = "100%" }, "reserved"},
		{"a reserve that is no number", func(_ *testing.T, s *setup) { s.pools[0].Reserved = "NaN%" }, "reserved"},
		{"a reserve in words", func(_ *testing.T, s *setup) { s.pools[0].Reserved = "much" }, "reserved"},
		{"a reserve larger than the pool", func(_ *testing.T, s *setup) { s.pools[0].Reserved = "2TiB" }, "reserved"},
		{"a reserve as large as the pool", func(_ *testing.T, s *setup) { s.pools[0].Reserved = "1TiB" }, "reserved"},
		{"overcommit 0", func(_ *testing.T, s *setup) { s.pools[0].Overcommit = 0 }, "overcommit"},
		{"overcommit without an end", func(_ *testing.T, s *setup) { s.pools[0].Overcommit = math.Inf(1) }, "overcommit"},
		{"overcommit that is no number", func(_ *testing.T, s *setup) { s.pools[0].Overcommit = math.NaN() }, "overcommit"},
		{"a cache without a size", func(_ *testing.T, s *setup) { s.cache.MaxSize = "" }, "max_size"},
		{"a cache of 0", func(_ *testing.T, s *setup) { s.cache.MaxSize = "0" }, "max_size"},
		{"a cache in no pool", func(_ *testing.T, s *setup) { s.cache.Pool = "fast" }, `no pool "fast"`},
		{"the same path twice", func(_ *testing.T, s *setup) { second(s, s.dir) }, "same directory"},
		{"the same path in another way", func(_ *testing.T, s *setup) {
			second(s, s.dir+string(filepath.Separator)+"."+string(filepath.Separator))
		}, "same directory"},
		{"a pool in a pool", func(t *testing.T, s *setup) {
			in := filepath.Join(s.dir, "a", "b")
			must.NoError(t, os.MkdirAll(in, 0o700))
			second(s, in)
		}, `the pool "second" is inside of the pool "local"`},
		{"a pool around a pool", func(t *testing.T, s *setup) {
			in := filepath.Join(s.dir, "a")
			must.NoError(t, os.MkdirAll(in, 0o700))
			second(s, s.dir)
			s.pools[0].Path = in
		}, `the pool "local" is inside of the pool "second"`},
		{"space that nobody can say", func(_ *testing.T, s *setup) {
			s.sys.space = func(string) (fileSystem, error) { return fileSystem{}, errors.New("no answer") }
		}, "no answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newSetup(t)
			tc.with(t, setup)
			_, err := setup.tryOpen()
			must.ErrorContains(t, err, tc.text)

			// The pools are free again after an error.
			good := newSetup(t)
			good.dir, good.pools[0].Path = setup.dir, setup.dir
			good.open(t)
		})
	}
}

// Two spellings of one directory are one directory.
func TestOpen_SamePathByALink(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(setup.dir, link); err != nil {
		t.Skip("this user cannot make links:", err)
	}
	setup.pools = append(setup.pools, PoolConfig{Name: "second", Path: link, Reserved: "0%", Overcommit: 1})
	_, err := setup.tryOpen()
	must.ErrorContains(t, err, "same directory")

	// Alone it is a pool as every other one.
	setup.pools, setup.cache.Pool = setup.pools[1:], "second"
	s := setup.open(t)
	cacheImage(t, s, setup.web.file("/debian", []byte("image")))
	must.Len(t, 1, names(t, filepath.Join(setup.dir, "images")))
}

// With the pool "/" or "/var" the directory for temporary files would be that of the
// system, and it is emptied.
func TestOpen_LeavesForeignDirectoriesAlone(t *testing.T) {
	parallel(t)
	for _, name := range []string{"tmp", "images", "vms"} {
		setup := newSetup(t)
		foreign := filepath.Join(setup.dir, name, "file")
		must.NoError(t, os.Mkdir(filepath.Dir(foreign), 0o700))
		must.NoError(t, os.WriteFile(foreign, nil, 0o600))
		_, err := setup.tryOpen()
		must.ErrorContains(t, err, "is no pool of Norca")
		must.ErrorContains(t, err, markerName)
		must.Eq(t, []string{name}, names(t, setup.dir))
		must.FileExists(t, foreign)

		// The way that the error names.
		must.NoError(t, os.WriteFile(filepath.Join(setup.dir, markerName), nil, 0o600))
		setup.open(t)
	}
}

func TestOpen_RefusesALinkInThePool(t *testing.T) {
	parallel(t)
	for _, name := range []string{"tmp", "images", "vms"} {
		setup := newSetup(t)
		must.NoError(t, setup.open(t).Close())
		must.NoError(t, os.Remove(filepath.Join(setup.dir, name)))
		foreign := t.TempDir()
		file := filepath.Join(foreign, "file")
		must.NoError(t, os.WriteFile(file, nil, 0o600))
		if err := os.Symlink(foreign, filepath.Join(setup.dir, name)); err != nil {
			t.Skip("this user cannot make links:", err)
		}
		_, err := setup.tryOpen()
		must.ErrorContains(t, err, "not a directory")
		must.FileExists(t, file)
	}
}

func TestOpen_EmptiesTmp(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.NoError(t, err)
	must.NoError(t, s.Close())
	must.NoError(t, os.WriteFile(filepath.Join(setup.dir, "tmp", "half"), nil, 0o600))
	must.NoError(t, os.MkdirAll(filepath.Join(setup.dir, "tmp", "load", "deep"), 0o700))
	must.NoError(t, os.WriteFile(filepath.Join(setup.dir, "of-the-operator"), nil, 0o600))

	s = setup.open(t)
	nothingLeft(t, s)
	must.Eq(t, []string{"images", markerName, "of-the-operator", "tmp", "vms"}, names(t, setup.dir))
	must.Len(t, 1, names(t, filepath.Join(setup.dir, "images")))
	must.Len(t, 1, names(t, filepath.Join(setup.dir, "vms")))
}

// The temporary files of one agent are nothing that another one may delete.
func TestOpen_TwoAgents(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	half := filepath.Join(setup.dir, "tmp", "half")
	must.NoError(t, os.WriteFile(half, nil, 0o600))

	_, err := setup.tryOpen()
	must.ErrorContains(t, err, `another agent uses the pool "local"`)
	// The other one is another program as a rule.
	src := setup.web.file("/debian", []byte("image"))
	must.Eq(t, 1, runOrder(t, setup, childOrder{Dir: setup.dir, State: setup.state, OnlySee: true, Source: src}))
	must.FileExists(t, half)

	must.NoError(t, s.Close())
	must.Eq(t, 0, runOrder(t, setup, childOrder{Dir: setup.dir, State: setup.state, OnlySee: true, Source: src}))
}

func TestRootDisk_Made(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))

	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB)
	must.ErrorContains(t, err, "is not in the image cache")

	cacheImage(t, s, src)
	made, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB)
	must.NoError(t, err)
	must.Eq(t, RootDisk{Path: filepath.Join(setup.dir, "vms", "vm", "root.qcow2")}, made)
	size, err := setup.format.Inspect(t.Context(), made.Path, "qcow2")
	must.NoError(t, err)
	must.Eq(t, GiB, size)

	text, err := os.ReadFile(filepath.Join(setup.dir, "vms", "vm", "disk.json"))
	must.NoError(t, err)
	var record map[string]any
	must.NoError(t, json.Unmarshal(text, &record))
	must.Eq(t, map[string]any{"vm": "vm", "digest": src.Digest, "size": float64(GiB), "shared": false}, record)

	// A disk is never written over, and it is the disk of one VM.
	_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB)
	must.ErrorContains(t, err, "has a disk already")
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "local", 3)
	must.ErrorContains(t, err, "smaller than its image")
	for _, owner := range []string{"", ".", "..", "a/b", `a\b`, "-x", ".hidden", strings.Repeat("x", 129)} {
		_, err = s.NewRootDisk(t.Context(), owner, src.Digest, "local", GiB)
		must.ErrorContains(t, err, "not a name of a VM", must.Sprint(owner))
		must.ErrorContains(t, s.RemoveRootDisk(owner), "not a name of a VM", must.Sprint(owner))
	}
	_, err = s.NewRootDisk(t.Context(), "vm3", src.Digest, "fast", GiB)
	must.ErrorContains(t, err, `no pool "fast"`)
	_, err = s.NewRootDisk(t.Context(), "vm3", src.Digest, "local", 0)
	must.ErrorContains(t, err, "root_size")
	must.Eq(t, []string{"vm"}, names(t, filepath.Join(setup.dir, "vms")))
	nothingLeft(t, s)
}

// A layer needs its image, wherever the pools say that the cache is later.
func TestRootDisk_NamesTheBaseOfALayer(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.format.Disks.Shared = true
	other := realDir(t, t.TempDir())
	setup.pools = append(setup.pools, PoolConfig{Name: "disks", Path: other, Reserved: "0%", Overcommit: 1})
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	unused := setup.web.file("/unused", []byte("unused"))
	cacheImage(t, s, src)
	cacheImage(t, s, unused)
	made, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "disks", GiB)
	must.NoError(t, err)
	must.Eq(t, RootDisk{Path: filepath.Join(other, "vms", "vm", "root.qcow2"), Base: imagePath(setup.dir, src)}, made)
	var record struct {
		Shared bool
		Base   string
	}
	text, err := os.ReadFile(filepath.Join(other, "vms", "vm", "disk.json"))
	must.NoError(t, err)
	must.NoError(t, json.Unmarshal(text, &record))
	must.True(t, record.Shared)
	must.Eq(t, imagePath(setup.dir, src), record.Base)
	must.NoError(t, s.Close())

	// The cache moves: what nobody needs goes, and the base stays.
	setup.cache.Pool = "disks"
	s = setup.open(t)
	must.FileExists(t, imagePath(setup.dir, src))
	must.FileNotExists(t, imagePath(setup.dir, unused))
	must.NoError(t, s.RemoveRootDisk("vm"))
	must.NoError(t, s.Close())
	setup.open(t)
	must.FileNotExists(t, imagePath(setup.dir, src))
}

func TestRootDisk_HalfWrittenIsNeverStarted(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	vms := filepath.Join(setup.dir, "vms")

	setup.format.Fail("Clone", errors.New("broken"))
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.ErrorContains(t, err, "broken")
	must.SliceEmpty(t, names(t, vms))
	nothingLeft(t, s)
	setup.format.Fail("Clone", nil)

	// The caller gives up while it runs.
	release := setup.format.HangThenDo("Clone")
	calls := setup.format.Calls("Clone")
	ctx, giveUp := context.WithCancel(t.Context())
	call := inBackground(func() error {
		_, err := s.NewRootDisk(ctx, "vm", src.Digest, "", GiB)
		return err
	})
	eventually(t, "the clone runs", func() bool { return setup.format.Calls("Clone") == calls+1 })
	must.SliceEmpty(t, names(t, vms))

	// Meanwhile the VM has no second disk, and nobody takes the first one away.
	_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.ErrorContains(t, err, "is being made")
	must.ErrorContains(t, s.RemoveRootDisk("vm"), "is being made")
	giveUp()
	must.ErrorIs(t, result(t, call), context.Canceled)
	release()
	must.SliceEmpty(t, names(t, vms))
	nothingLeft(t, s)

	// The end of the store is an end too.
	release = setup.format.Hang("Clone")
	defer release()
	call = inBackground(func() error {
		_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
		return err
	})
	eventually(t, "the clone runs", func() bool { return setup.format.Calls("Clone") == calls+2 })
	must.NoError(t, s.Close())
	must.ErrorIs(t, result(t, call), errClosed)
	must.SliceEmpty(t, names(t, vms))
}

func TestRootDisk_Remove(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	other := realDir(t, t.TempDir())
	setup.pools = append(setup.pools, PoolConfig{Name: "disks", Path: other, Reserved: "0%", Overcommit: 1})
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	for owner, pool := range map[string]string{"vm": "disks", "vm1": "disks", "vm2": "local"} {
		_, err := s.NewRootDisk(t.Context(), owner, src.Digest, pool, GiB)
		must.NoError(t, err)
	}
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB)
	must.ErrorContains(t, err, "has a disk already")

	// Only its own, wherever it is, and twice is no error.
	must.NoError(t, s.RemoveRootDisk("vm"))
	must.NoError(t, s.RemoveRootDisk("vm"))
	must.Eq(t, []string{"vm1"}, names(t, filepath.Join(other, "vms")))
	must.Eq(t, []string{"vm2"}, names(t, filepath.Join(setup.dir, "vms")))
	must.Len(t, 1, names(t, filepath.Join(setup.dir, "images")))
	nothingLeft(t, s)
}

func TestPool_NoSpace(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.space.other.total = 100 * GiB
	setup.pools[0].Reserved, setup.pools[0].Overcommit = "10%", 1.5 // 135 GiB
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	must.NoError(t, s.Image(t.Context(), request("vm1", src, GiB)))

	_, err := s.NewRootDisk(t.Context(), "vm1", src.Digest, "", 100*GiB)
	must.NoError(t, err)
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "", 40*GiB)
	must.ErrorIs(t, err, ErrNoSpace)
	must.ErrorContains(t, err, `the pool "local" has no space for a disk of 40 GiB: 35 GiB of 135 GiB are left`)
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "", 34*GiB)
	must.NoError(t, err)

	// The guests wrote, and the reserve is touched.
	setup.space.take(92 * GiB)
	_, err = s.NewRootDisk(t.Context(), "vm3", src.Digest, "", 1)
	must.ErrorIs(t, err, ErrNoSpace)
	must.ErrorContains(t, err, `the pool "local" has 8.0 GiB free, and 10 GiB are reserved`)
	setup.space.take(0)

	// A VM that waits for its image learns it before the image is loaded.
	other := setup.web.file("/other", []byte("other"))
	must.ErrorIs(t, s.Image(t.Context(), request("vm3", other, 2*GiB)), ErrNoSpace)
	must.Zero(t, setup.web.asked("/other"))

	// Its old disk makes room for its new one.
	must.NoError(t, s.Image(t.Context(), request("vm1", other, 100*GiB)))
	must.ErrorIs(t, s.Image(t.Context(), request("vm2", setup.web.file("/third", []byte("third")), 100*GiB)), ErrNoSpace)
}

// The cache never keeps a VM from its disk, but it is not emptied for nothing.
func TestPool_DiskGoesBeforeTheCache(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.space.other.total = 100 * MiB
	s := setup.open(t)
	a, b := setup.web.file("/a", content("a", 20*MiB)), setup.web.file("/b", content("b", 10*MiB))
	r := request("loader", a, 30*MiB)
	must.NoError(t, s.Image(t.Context(), r))
	must.NoError(t, s.Image(t.Context(), request("loader", b, 30*MiB)))
	s.Release("loader")

	_, err := s.NewRootDisk(t.Context(), "vm", b.Digest, "", 95*MiB)
	must.ErrorIs(t, err, ErrNoSpace)
	must.Len(t, 2, names(t, filepath.Join(setup.dir, "images")))

	// The own image stays, although it is the oldest and nobody holds it.
	used(t, setup.dir, b, 1000*time.Hour)
	_, err = s.NewRootDisk(t.Context(), "vm", b.Digest, "", 80*MiB)
	must.NoError(t, err)
	must.FileNotExists(t, imagePath(setup.dir, a))
	must.FileExists(t, imagePath(setup.dir, b))
}

// Two disks that are made at the same time do not get the same space.
func TestPool_TwoDisksAtOnce(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.space.other.total = 100 * GiB
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	release := setup.format.Hang("Clone")
	defer release()
	first := inBackground(func() error {
		_, err := s.NewRootDisk(t.Context(), "vm1", src.Digest, "", 60*GiB)
		return err
	})
	eventually(t, "the clone runs", func() bool { return setup.format.Calls("Clone") == 1 })
	_, err := s.NewRootDisk(t.Context(), "vm2", src.Digest, "", 60*GiB)
	must.ErrorIs(t, err, ErrNoSpace)
	release()
	must.NoError(t, result(t, first))
}

// What a file has on the disk already is not taken from the free space twice.
func TestPool_BookingAndItsFile(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.pools[0].Overcommit = 1000
	setup.space.other.total, setup.space.count = 10*MiB, true
	s := setup.open(t)
	book := func(b *booking, bytes int64) error { return s.book(t.Context(), b, bytes, bytes, bytes) }
	tmp := filepath.Join(setup.dir, "tmp")
	b := &booking{pool: s.cache, path: filepath.Join(tmp, "b")}
	must.NoError(t, book(b, 7*MiB))
	must.NoError(t, os.WriteFile(b.path, content("b", 6*MiB), 0o600))

	other := &booking{pool: s.cache, path: filepath.Join(tmp, "other")}
	must.ErrorIs(t, book(other, 4*MiB), ErrNoSpace) // 4 are free, and b needs one more
	must.NoError(t, book(other, 2*MiB))
	must.ErrorIs(t, book(b, 9*MiB), ErrNoSpace)
	s.unbook(other)
	must.NoError(t, book(b, 9*MiB))
	s.unbook(b)
}

// Two pools on one file system have its space once.
func TestPool_TwoOnOneFileSystem(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	third := realDir(t, t.TempDir())
	setup.pools = append(setup.pools,
		PoolConfig{Name: "beside", Path: realDir(t, t.TempDir()), Reserved: "0%", Overcommit: 1},
		PoolConfig{Name: "own", Path: third, Reserved: "0%", Overcommit: 1})
	setup.space.other.total = 100 * GiB
	setup.space.fs[third] = &fakeFS{id: 2, total: 100 * GiB}
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)

	_, err := s.NewRootDisk(t.Context(), "vm1", src.Digest, "local", 60*GiB)
	must.NoError(t, err)
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "beside", 60*GiB)
	must.ErrorIs(t, err, ErrNoSpace)
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "own", 60*GiB)
	must.NoError(t, err)
}

// Nobody can say which image a disk without a record needs. So all stay.
func TestPool_DiskWithoutARecord(t *testing.T) {
	parallel(t)
	for name, text := range map[string]string{
		"none": "", "half": `{"vm": "x"`, "without a digest": `{"vm":"x","size":5}`,
		"without a size": `{"vm":"x","digest":"` + digestOf(nil) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			setup := newSetup(t)
			setup.cache.MaxSize = "6MiB"
			s := setup.open(t)
			a, b := setup.web.file("/a", content("a", 3*MiB)), setup.web.file("/b", content("b", 3*MiB))
			cacheImage(t, s, a)
			dir := filepath.Join(setup.dir, "vms", "x")
			must.NoError(t, os.Mkdir(dir, 0o700))
			must.NoError(t, os.WriteFile(filepath.Join(dir, "root.qcow2"), []byte("layer"), 0o600))
			if text != "" {
				must.NoError(t, os.WriteFile(filepath.Join(dir, "disk.json"), []byte(text), 0o600))
			}

			err := s.Image(t.Context(), request("vm", b, GiB))
			must.ErrorIs(t, err, ErrNoSpace)
			must.ErrorContains(t, err, dir)
			must.FileExists(t, imagePath(setup.dir, a))
			must.Eq(t, []string{dir}, s.Strays(func(string) bool { return false }))

			must.NoError(t, s.RemoveRootDisk("x"))
			must.NoError(t, s.Image(t.Context(), request("vm", b, GiB)))
		})
	}
}

func TestPool_Strays(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	for _, owner := range []string{"known", "gone"} {
		_, err := s.NewRootDisk(t.Context(), owner, src.Digest, "", GiB)
		must.NoError(t, err)
	}
	vms := filepath.Join(setup.dir, "vms")
	must.NoError(t, os.WriteFile(filepath.Join(vms, "file of somebody"), nil, 0o600))

	strays := s.Strays(func(owner string) bool {
		s.Release("nobody") // it may use the store
		return owner == "known"
	})
	must.Eq(t, []string{filepath.Join(vms, "file of somebody"), filepath.Join(vms, "gone")}, strays)
	must.Len(t, 3, names(t, vms))

	// A new start and a cache without space delete none of it either.
	must.NoError(t, s.Close())
	setup.open(t)
	must.Len(t, 3, names(t, vms))
}

func TestPool_Space(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.space.other.total = 100 * GiB
	setup.space.take(40 * GiB)
	setup.space.count = true
	s := setup.open(t)
	got := s.Space()
	must.Len(t, 1, got)
	must.Eq(t, "local", got[0].Name)
	must.Eq(t, 100*GiB, got[0].TotalBytes)
	must.Between(t, 60*GiB-MiB, got[0].FreeBytes, 60*GiB)
	must.Eq(t, "", got[0].Problem)
}

func infoOf(t *testing.T, dir string) os.FileInfo {
	t.Helper()
	file, err := os.Open(dir)
	must.NoError(t, err)
	defer file.Close()
	info, err := file.Stat()
	must.NoError(t, err)
	return info
}

// setInfo lets a pool think that it was opened as another directory.
func setInfo(p *pool, info os.FileInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened.info = info
}

func replace(t *testing.T, p *pool, dir string) {
	t.Helper()
	setInfo(p, infoOf(t, dir))
}

// The directory below a mount is another one than the mount.
func TestPool_MountIsGone(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	other := realDir(t, t.TempDir())
	setup.pools = append(setup.pools, PoolConfig{Name: "disks", Path: other, Reserved: "0%", Overcommit: 1})
	s := setup.open(t)
	src := setup.web.file("/debian", content("debian", 3*MiB))
	unused := setup.web.file("/unused", content("unused", 3*MiB))
	cacheImage(t, s, src)
	cacheImage(t, s, unused)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "disks", GiB)
	must.NoError(t, err)

	below, mounted := t.TempDir(), infoOf(t, other)
	replace(t, s.pools[1], below)

	const text = `the pool "disks" is gone`
	_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "disks", GiB)
	must.ErrorContains(t, err, text)
	must.ErrorContains(t, s.RemoveRootDisk("vm"), text)
	must.ErrorContains(t, s.RemoveRootDisk("unknown"), text)
	r := request("vm2", setup.web.file("/other", []byte("other")), GiB)
	r.Pool = "disks"
	must.ErrorContains(t, s.Image(t.Context(), r), text)
	space := s.Space()
	must.StrContains(t, space[1].Problem, text)
	must.Zero(t, space[1].TotalBytes)
	must.Eq(t, "", space[0].Problem)
	must.SliceEmpty(t, s.Strays(func(string) bool { return false }))

	// The other pool works. But nobody knows any more which images are in use.
	_, err = s.NewRootDisk(t.Context(), "vm3", src.Digest, "local", GiB)
	must.NoError(t, err)
	must.SliceEmpty(t, evictable(t, s))
	setInfo(s.pools[1], mounted)
	must.Len(t, 1, evictable(t, s))

	// The pool of the cache goes while an image comes.
	late, open, _ := setup.web.gate("/late", content("late", 3*MiB), 1)
	call := inBackground(func() error { return s.Image(t.Context(), request("vm4", late, GiB)) })
	eventually(t, "it waits", func() bool { return s.waiting(late.Digest) == 1 })
	replace(t, s.pools[0], below)
	close(open)
	must.ErrorContains(t, result(t, call), `the pool "local" is gone`)
	must.ErrorContains(t, s.Image(t.Context(), request("vm5", src, GiB)), `the pool "local" is gone`)
	must.Zero(t, setup.format.Calls("Convert")-2)
}

// The last look is directly before a file gets its name.
func TestPool_MountIsGoneAtTheEnd(t *testing.T) {
	parallel(t)
	for step, dir := range map[string]string{"image-ready": "images", "disk-recorded": "vms"} {
		t.Run(step, func(t *testing.T) {
			setup := newSetup(t)
			below := infoOf(t, t.TempDir())
			var s *Store
			s = setup.steps(t, func(name string) error {
				if name == step {
					setInfo(s.pools[0], below)
				}
				return nil
			})
			src := setup.web.file("/debian", []byte("image"))
			err := s.Image(t.Context(), request("vm", src, GiB))
			if dir == "vms" {
				must.NoError(t, err)
				_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
			}
			must.ErrorContains(t, err, `the pool "local" is gone`)
			must.SliceEmpty(t, names(t, filepath.Join(setup.dir, dir)))
		})
	}
}

// A VM that is given up at the last moment has no disk.
func TestRootDisk_GivenUpAtTheEnd(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	ctx, giveUp := context.WithCancel(t.Context())
	s := setup.steps(t, func(name string) error {
		if name == "disk-recorded" {
			giveUp()
		}
		return nil
	})
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(ctx, "vm", src.Digest, "", GiB)
	must.ErrorIs(t, err, context.Canceled)
	must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "vms")))
	nothingLeft(t, s)
}
