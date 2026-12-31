// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-metrics"
	"github.com/shoenig/test/must"
)

func TestCache_OneLoadForManyVMs(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	image := content("debian", 3*MiB)
	src, open, _ := setup.web.gate("/debian", image, 100)

	calls := make([]<-chan error, 10)
	for i := range calls {
		calls[i] = inBackground(func() error {
			return s.Image(t.Context(), request(fmt.Sprint("vm", i), src, GiB))
		})
	}
	eventually(t, "all callers wait", func() bool { return s.waiting(src.Digest) == len(calls) })
	close(open)
	for _, call := range calls {
		must.NoError(t, result(t, call))
	}
	must.Eq(t, 1, setup.web.asked("/debian"))
	must.Eq(t, 1, setup.format.Calls("Convert"))
	must.Eq(t, []string{fileOf(src.Digest)}, names(t, filepath.Join(setup.dir, "images")))

	// Each of them holds it.
	s.mu.Lock()
	must.MapLen(t, len(calls), s.holds)
	s.mu.Unlock()
	nothingLeft(t, s)

	// The file is the converted image, and not the one that came.
	size, err := setup.format.Inspect(t.Context(), imagePath(setup.dir, src), "qcow2")
	must.NoError(t, err)
	must.Eq(t, 3*MiB, size)
	info, err := os.Stat(imagePath(setup.dir, src))
	must.NoError(t, err)
	must.Greater(t, 3*MiB, info.Size())
}

func TestCache_WrongDigestIsNeverUsed(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("another image"))
	got := src.Digest
	src.Digest = digestOf([]byte("the image"))

	err := s.Image(t.Context(), request("vm", src, GiB))
	must.ErrorContains(t, err, src.Digest)
	must.ErrorContains(t, err, got)
	must.ErrorContains(t, err, "company/debian")
	must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "images")))
	nothingLeft(t, s)
	must.Zero(t, setup.format.Calls("Inspect")) // no program has read it
	must.Zero(t, setup.format.Calls("Convert"))
	must.MapEmpty(t, s.holds)
}

func TestCache_HitNeedsNoSource(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	cacheImage(t, s, src)
	must.NoError(t, s.Close())

	// Also after a new start of the agent.
	s = setup.open(t)
	r := request("vm", src, GiB)
	r.Source = func(context.Context) (*structs.VMImageSource, error) {
		t.Error("the source was asked")
		return nil, errors.New("the source has another image now")
	}
	must.NoError(t, s.Image(t.Context(), r))
	must.Eq(t, 1, setup.web.asked("/debian"))

	// The size of the disk counts here too.
	r.Owner, r.RootSize = "small", 3
	must.ErrorContains(t, s.Image(t.Context(), r), "needs a disk of at least 5 B")
	must.MapNotContainsKey(t, s.holds, "small")
}

func TestCache_SmallDiskRefusedBeforeLoading(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	image := append(qcow2Image(3*GiB, ""), content("debian", 10*MiB)...)

	// The server sends 64 KiB, and more only when the test wants it.
	src, _, gone := setup.web.gate("/alone", image, 64<<10)
	src.Format = "" // qcow2, as in the source
	err := s.Image(t.Context(), request("vm", src, 2*GiB))
	must.ErrorContains(t, err, "company/alone needs a disk of at least 3.0 GiB, and root_size is 2.0 GiB")
	<-gone
	nothingLeft(t, s)

	// Another VM that waits for the same image can have a larger disk.
	src, open, _ := setup.web.gate("/both", image, 64<<10)
	src.Format = "qcow2"
	large := inBackground(func() error { return s.Image(t.Context(), request("large", src, 4*GiB)) })
	eventually(t, "the first one waits", func() bool { return s.waiting(src.Digest) == 1 })
	small := inBackground(func() error { return s.Image(t.Context(), request("small", src, 2*GiB)) })
	must.ErrorContains(t, result(t, small), "at least 3.0 GiB")
	close(open)
	must.NoError(t, result(t, large))
	must.Eq(t, 1, setup.web.asked("/both"))
	must.MapContainsKey(t, s.holds, "large")
	must.MapNotContainsKey(t, s.holds, "small")
}

func TestCache_LimitsTheLoad(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.cache.MaxSize = "4MiB"
	s := setup.open(t)

	// The server says a length that is too much, and is not asked for one more byte.
	src, _, gone := setup.web.gate("/long", content("long", 5*MiB), 1)
	err := s.Image(t.Context(), request("vm", src, GiB))
	must.ErrorContains(t, err, "the file has 5.0 MiB, and max_size of the image cache is 4.0 MiB")
	<-gone
	nothingLeft(t, s)

	// It says no length and does not end.
	ended := make(chan struct{})
	setup.web.handle("/endless", endless(ended))
	src = setup.web.source("/endless", nil)
	err = s.Image(t.Context(), request("vm", src, GiB))
	must.ErrorContains(t, err, "the file has more than 4.0 MiB, and that is max_size of the image cache")
	<-ended
	nothingLeft(t, s)
	must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "images")))
}

// One digest is loaded for the last caller that waits.
func TestCache_CancelEndsTheLoad(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	image := content("debian", 3*MiB)
	src, open, _ := setup.web.gate("/debian", image, 100)

	first, giveUp := context.WithCancel(t.Context())
	a := inBackground(func() error { return s.Image(first, request("a", src, GiB)) })
	eventually(t, "a waits", func() bool { return s.waiting(src.Digest) == 1 })
	b := inBackground(func() error { return s.Image(t.Context(), request("b", src, GiB)) })
	eventually(t, "b waits", func() bool { return s.waiting(src.Digest) == 2 })
	giveUp()
	must.ErrorIs(t, result(t, a), context.Canceled)
	close(open)
	must.NoError(t, result(t, b))
	must.Eq(t, 1, setup.web.asked("/debian"))
	must.MapNotContainsKey(t, s.holds, "a")

	// The last one goes, and the server sees it.
	src, _, gone := setup.web.gate("/other", content("other", 3*MiB), 100)
	last, giveUp := context.WithCancel(t.Context())
	c := inBackground(func() error { return s.Image(last, request("c", src, GiB)) })
	eventually(t, "the server has the request", func() bool { return setup.web.asked("/other") == 1 })
	giveUp()
	must.ErrorIs(t, result(t, c), context.Canceled)
	<-gone
	nothingLeft(t, s)

	// It ends a conversion too, and who comes then gets a load of its own.
	src = setup.web.file("/third", []byte("third"))
	release := setup.format.Hang("Convert")
	last, giveUp = context.WithCancel(t.Context())
	d := inBackground(func() error { return s.Image(last, request("d", src, GiB)) })
	before := setup.format.Calls("Convert")
	eventually(t, "the conversion runs", func() bool { return setup.format.Calls("Convert") == before+1 })
	giveUp()
	must.ErrorIs(t, result(t, d), context.Canceled)
	nothingLeft(t, s)
	release()
	must.NoError(t, s.Image(t.Context(), request("e", src, GiB)))
	must.Eq(t, 2, setup.web.asked("/third"))
}

// A disk that is a layer cannot be read without its image. So the image stays as long as
// the disk, also when another agent begins and needs the space.
func TestCache_BaseOfALayerStays(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.cache.MaxSize = "2.5MiB"
	setup.format.Disks.Shared = true
	s := setup.open(t)
	image := func(name string) *structs.VMImageSource { return setup.web.file("/"+name, content(name, MiB)) }
	src, unused, next, last := image("src"), image("unused"), image("next"), image("last")
	cacheImage(t, s, src)
	made, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.NoError(t, err)
	must.Eq(t, imagePath(setup.dir, src), made.Base)
	s.Release("vm")
	cacheImage(t, s, unused)
	used(t, setup.dir, src, 9*time.Hour) // the first one to go if nobody needed it
	must.NoError(t, s.Close())

	s = setup.open(t)
	must.NoError(t, s.Image(t.Context(), request("next", next, GiB)))
	must.FileNotExists(t, imagePath(setup.dir, unused))
	must.FileExists(t, made.Base)
	must.ErrorIs(t, s.Image(t.Context(), request("last", last, GiB)), ErrNoSpace)
	must.FileExists(t, made.Base)

	must.NoError(t, s.RemoveRootDisk("vm"))
	must.NoError(t, s.Image(t.Context(), request("last", last, GiB)))
	must.FileNotExists(t, made.Base)
}

// max_size is full: the image goes that nobody used for the longest time, and
// none that a disk or a VM needs.
func TestCache_InUseStays(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.cache.MaxSize = "14MiB"
	s := setup.open(t)

	image := func(name string) *structs.VMImageSource { return setup.web.file("/"+name, content(name, 3*MiB)) }
	disk, held, old, older, next, last := image("disk"), image("held"), image("old"), image("older"), image("next"), image("last")

	cacheImage(t, s, disk)
	_, err := s.NewRootDisk(t.Context(), "vm", disk.Digest, "local", GiB)
	must.NoError(t, err)
	must.NoError(t, s.Image(t.Context(), request("holder", held, GiB)))
	cacheImage(t, s, old)
	cacheImage(t, s, older)
	used(t, setup.dir, disk, 9*time.Hour)
	used(t, setup.dir, held, 8*time.Hour)
	used(t, setup.dir, older, 7*time.Hour)
	used(t, setup.dir, old, 6*time.Hour)

	// 12 of 14 MiB are in use, and a conversion can need a bit more than 4.
	cacheImage(t, s, next)
	must.FileExists(t, imagePath(setup.dir, disk))
	must.FileExists(t, imagePath(setup.dir, held))
	must.FileExists(t, imagePath(setup.dir, old))
	must.FileNotExists(t, imagePath(setup.dir, older))

	// A hit counts as a use.
	used(t, setup.dir, next, time.Hour)
	cacheImage(t, s, old)
	cacheImage(t, s, last)
	must.FileExists(t, imagePath(setup.dir, old))
	must.FileNotExists(t, imagePath(setup.dir, next))

	// All are in use now: no space, and nothing goes.
	must.NoError(t, s.Image(t.Context(), request("o", old, GiB)))
	must.NoError(t, s.Image(t.Context(), request("l", last, GiB)))
	err = s.Image(t.Context(), request("n", next, GiB))
	must.ErrorIs(t, err, ErrNoSpace)
	must.Len(t, 4, names(t, filepath.Join(setup.dir, "images")))

	// Without its disk and its holder an image can go.
	must.NoError(t, s.RemoveRootDisk("vm"))
	s.Release("holder")
	cacheImage(t, s, next)
	must.FileNotExists(t, imagePath(setup.dir, disk))
}

func damage(t *testing.T, setup *setup, src *structs.VMImageSource) {
	t.Helper()
	must.NoError(t, os.WriteFile(imagePath(setup.dir, src), []byte(damaged), 0o600))
}

// The file of an image got damaged after it was loaded.
func TestCache_DamagedImageIsLoadedAgain(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	good, err := os.ReadFile(imagePath(setup.dir, src))
	must.NoError(t, err)

	damage(t, setup, src)
	var vms []<-chan error
	for i := range 5 {
		owner := fmt.Sprint("vm", i)
		vms = append(vms, inBackground(func() error { return s.Image(t.Context(), request(owner, src, GiB)) }))
	}
	for _, vm := range vms {
		must.NoError(t, result(t, vm))
	}
	now, err := os.ReadFile(imagePath(setup.dir, src))
	must.NoError(t, err)
	must.Eq(t, good, now)
	must.Eq(t, 2, setup.web.asked("/a"))
	must.StrContains(t, setup.log.String(), "damaged")
	must.MapLen(t, 5, s.holds)
	must.MapEmpty(t, s.leaving)

	// The source cannot give it any more.
	damage(t, setup, src)
	r := request("vm0", src, GiB)
	r.Source = func(context.Context) (*structs.VMImageSource, error) { return nil, errors.New("no such image") }
	must.ErrorContains(t, s.Image(t.Context(), r), "no such image")
}

// A disk can be a layer above the file, so it stays.
func TestCache_DamagedImageInUseStays(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.NoError(t, err)
	s.Release("vm")
	damage(t, setup, src)

	for range 2 {
		err = s.Image(t.Context(), request("other", src, GiB))
		must.ErrorIs(t, err, virt.ErrBadImage)
		must.ErrorContains(t, err, imagePath(setup.dir, src))
		must.ErrorContains(t, err, "is damaged")
		must.FileExists(t, imagePath(setup.dir, src))
		must.MapNotContainsKey(t, s.holds, "other")
		must.MapEmpty(t, s.leaving)
	}
	must.Eq(t, 1, setup.web.asked("/a"))

	must.NoError(t, s.RemoveRootDisk("vm"))
	must.NoError(t, s.Image(t.Context(), request("other", src, GiB)))
	must.Eq(t, 2, setup.web.asked("/a"))
}

// A disk is being made from the image at this moment.
func TestCache_DamagedImageStaysForANewDisk(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	damage(t, setup, src)
	s.mu.Lock()
	s.making["vm"] = &newDisk{digest: strings.TrimPrefix(src.Digest, digestPrefix)}
	s.mu.Unlock()
	must.ErrorIs(t, s.Image(t.Context(), request("other", src, GiB)), virt.ErrBadImage)
	must.FileExists(t, imagePath(setup.dir, src))
}

// Nobody knows which images are in use when a pool is away.
func TestCache_DamagedImageStaysWithoutAPool(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	far := setup.second(t, "far")
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	damage(t, setup, src)
	infos := infoOf(t, far)
	p := s.pools[1]
	replace(t, p, t.TempDir())
	err := s.Image(t.Context(), request("vm", src, GiB))
	must.ErrorIs(t, err, virt.ErrBadImage)
	must.ErrorContains(t, err, "far")
	must.FileExists(t, imagePath(setup.dir, src))
	must.Eq(t, 1, setup.web.asked("/a"))
	must.MapEmpty(t, s.leaving)

	setInfo(p, infos)
	must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
}

// All files of the pool of the cache give errors, or one gave a wrong answer once.
func TestCache_GoodImageStays(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	unread := errors.New("input/output error")
	setup.format.Fail("Inspect", unread)
	must.ErrorIs(t, s.Image(t.Context(), request("vm", src, GiB)), unread)
	setup.format.Fail("Inspect", nil)

	small := request("small", src, 3)
	setup.format.once.Store(true)
	must.ErrorContains(t, s.Image(t.Context(), small), "needs a disk of at least")
	setup.format.once.Store(true)
	must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
	must.Eq(t, 1, setup.web.asked("/a"))
	must.MapEmpty(t, s.leaving)
}

// An image that could fill the cache gets all that is not in use, although it could
// need more.
func TestCache_LargeImageTakesWhatThereIs(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.cache.MaxSize = "6MiB"
	s := setup.open(t)
	old := setup.web.file("/old", content("old", 3*MiB))
	cacheImage(t, s, old)
	setup.format.virtual = 100 * MiB
	src := setup.web.file("/large", content("large", 4*MiB))
	must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
	must.Eq(t, 6*MiB, setup.format.given()[1])
	must.FileNotExists(t, imagePath(setup.dir, old))
}

// A small file can need a lot of space. It gets what the pool can spare and no
// more, and the disk of the VM that waits has to fit too.
func TestCache_SmallFileLargeImage(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.space.other.total = 10 * GiB
	setup.pools[0].Reserved = "1GiB"
	setup.format.virtual, setup.format.needs = 4*GiB, 7*GiB
	s := setup.open(t)
	src := setup.web.file("/bomb", content("bomb", MiB))

	err := s.Image(t.Context(), request("vm", src, 5*GiB))
	must.ErrorContains(t, err, "needs more than the pool can give")
	must.ErrorIs(t, err, ErrNoSpace)
	// 10 GiB, less the reserve, the disk of the VM and the file that came.
	must.Eq(t, []int64{4*GiB - MiB}, setup.format.given())
	must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "images")))
	nothingLeft(t, s)

	// An image never gets more than a disk of its size can need.
	setup.format.needs = 0
	must.NoError(t, s.Image(t.Context(), request("vm", src, 4*GiB)))
	limit := setup.format.given()[1]
	must.Greater(t, 4*GiB, limit)
	must.Less(t, 4*GiB+8*MiB, limit)

	// If no space is left for the image, it is not loaded at all.
	other := setup.web.file("/other", content("other", MiB))
	err = s.Image(t.Context(), request("other", other, 9*GiB))
	must.ErrorIs(t, err, ErrNoSpace)
	must.ErrorContains(t, err, `the pool "local"`)
	nothingLeft(t, s)
}

// Two conversions at once do not get the same space: the second one waits, and gets
// what is left then.
func TestCache_TwoImagesAtOnce(t *testing.T) {
	most := fullDisk(3 * MiB) // what one conversion books
	for _, tc := range []struct {
		name       string
		total      int64
		overcommit float64
		maxSize    string
		text       string // of the error of the second one
	}{
		// Both files that come fit, and one conversion.
		{"free space", 2*3*MiB + most, 1000, "50GiB", ""},
		// Two VMs fit with one image, and not the second one.
		{"promised space", 2*3*MiB + most, 1, "50GiB", `the pool "local" has no space for an image: it needs 3.0 MiB, and 1.0 MiB are left`},
		{"size of the cache", GiB, 1, fmt.Sprint(most), "the disk of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, setup *setup) {
				setup.space.other.total, setup.space.count = tc.total, true
				setup.pools[0].Overcommit = tc.overcommit
				setup.cache.MaxSize = tc.maxSize
				s := setup.open(t)
				one := setup.web.file("/one", content("one", 3*MiB))
				two := setup.web.file("/two", content("two", 3*MiB))

				release := setup.format.Hang("Convert")
				defer release()
				first := inBackground(func() error { return s.Image(t.Context(), request("1", one, 3*MiB)) })
				synctest.Wait()
				second := inBackground(func() error { return s.Image(t.Context(), request("2", two, 3*MiB)) })
				synctest.Wait()
				must.Eq(t, 1, setup.format.Calls("Convert"))
				must.Eq(t, 0, len(second))
				release()
				must.NoError(t, result(t, first))
				err := result(t, second)
				if tc.text == "" {
					must.NoError(t, err)
				} else {
					must.ErrorIs(t, err, ErrNoSpace)
					must.ErrorContains(t, err, tc.text)
				}
				synctest.Wait()
				nothingLeft(t, s)
			})
		})
	}
}

func TestCache_DigestInCapitals(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/debian", []byte("image"))
	capitals := "sha256:" + strings.ToUpper(strings.TrimPrefix(src.Digest, "sha256:"))

	r := request("a", src, GiB)
	r.Digest = capitals
	must.NoError(t, s.Image(t.Context(), r))
	must.Eq(t, []string{fileOf(src.Digest)}, names(t, filepath.Join(setup.dir, "images")))
	must.NoError(t, s.Image(t.Context(), request("b", src, GiB)))
	must.Eq(t, 1, setup.web.asked("/debian"))
	_, err := s.NewRootDisk(t.Context(), "a", capitals, "local", GiB)
	must.NoError(t, err)

	// The disk and its image are known as one.
	s.Release("a")
	s.Release("b")
	must.SliceEmpty(t, evictable(t, s))
}

func TestCache_RefusesARequest(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	good := setup.web.file("/debian", []byte("image"))

	for _, tc := range []struct {
		name string
		with func(r *ImageRequest, src *structs.VMImageSource)
		text string
	}{
		{"no digest", func(r *ImageRequest, _ *structs.VMImageSource) { r.Digest = "" }, "digest"},
		{"a path as digest", func(r *ImageRequest, _ *structs.VMImageSource) { r.Digest = "sha256:../../x" }, "digest"},
		{"another sum", func(r *ImageRequest, _ *structs.VMImageSource) { r.Digest = "md5:" + strings.Repeat("a", 64) }, "digest"},
		{"no owner", func(r *ImageRequest, _ *structs.VMImageSource) { r.Owner = "" }, "not a name of a VM"},
		{"a path as owner", func(r *ImageRequest, _ *structs.VMImageSource) { r.Owner = "../x" }, "not a name of a VM"},
		{"no size", func(r *ImageRequest, _ *structs.VMImageSource) { r.RootSize = 0 }, "root_size"},
		{"no source", func(r *ImageRequest, _ *structs.VMImageSource) { r.Source = nil }, "source"},
		{"a pool that is not there", func(r *ImageRequest, _ *structs.VMImageSource) { r.Pool = "fast" }, `no pool "fast"`},
		{"another digest", func(_ *ImageRequest, src *structs.VMImageSource) { src.Digest = digestOf(nil) }, "another image"},
		{"another format", func(_ *ImageRequest, src *structs.VMImageSource) { src.Format = "vmdk" }, `format "vmdk"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := *good
			r := request("vm", good, GiB)
			r.Source = func(context.Context) (*structs.VMImageSource, error) { return &src, nil }
			tc.with(r, &src)
			must.ErrorContains(t, s.Image(t.Context(), r), tc.text)
			must.MapEmpty(t, s.holds)
		})
	}
	must.Zero(t, setup.web.asked("/debian"))
	nothingLeft(t, s)
}

// What one VM may not have or cannot reach is no error of another one.
func TestCache_OneSourceFails(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	image := []byte("image")

	denied := errors.New("permission denied")
	r := request("denied", setup.web.file("/debian", image), GiB)
	r.Source = func(context.Context) (*structs.VMImageSource, error) { return nil, denied }
	must.ErrorIs(t, s.Image(t.Context(), r), denied)

	// Two sources have the same image, and the server of the first one breaks off
	// while a VM with the second one waits.
	broken, open, _ := setup.web.gate("/broken", image, 1)
	broken.Digest = digestOf(image)
	setup.web.handle("/broken", halfAnswer(open))
	first := inBackground(func() error { return s.Image(t.Context(), request("1", broken, GiB)) })
	eventually(t, "the first one waits", func() bool { return s.waiting(broken.Digest) == 1 })
	second := inBackground(func() error {
		return s.Image(t.Context(), request("2", setup.web.file("/debian", image), GiB))
	})
	eventually(t, "both wait", func() bool { return s.waiting(broken.Digest) == 2 })
	close(open)
	must.ErrorContains(t, result(t, first), "company/broken")
	must.NoError(t, result(t, second))
	must.Eq(t, 1, setup.web.asked("/broken"))
	must.Eq(t, 1, setup.web.asked("/debian"))
}

func TestCache_Progress(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src, open, _ := setup.web.gate("/debian", content("debian", 3*MiB), 2<<20)

	var mu sync.Mutex
	var texts []string
	r := request("vm", src, GiB)
	r.Progress = func(text string) {
		mu.Lock()
		defer mu.Unlock()
		texts = append(texts, text)
	}
	// Who does not take its texts holds up nobody.
	stuck, free := request("stuck", src, GiB), make(chan struct{})
	stuck.Progress = func(string) { <-free }

	call := inBackground(func() error { return s.Image(t.Context(), r) })
	slow := inBackground(func() error { return s.Image(t.Context(), stuck) })
	eventually(t, "both wait", func() bool { return s.waiting(src.Digest) == 2 })
	eventually(t, "the first text", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(texts) > 0
	})
	close(open)
	must.NoError(t, result(t, call))
	close(free)
	must.NoError(t, result(t, slow))

	must.StrHasPrefix(t, "loading the image company/debian", texts[0])
	must.Eq(t, "converting the image company/debian", texts[len(texts)-1])
}

// A load that nobody waits for can need a moment until it ends. A caller that comes
// then has nothing to do with it.
func TestCache_NewCallerAfterTheLastOne(t *testing.T) {
	parallel(t)
	for _, step := range []string{"loaded", "image-ready"} {
		t.Run(step, func(t *testing.T) {
			setup := newSetup(t)
			reached, goOn := make(chan struct{}), make(chan struct{})
			var stopped atomic.Bool
			var named atomic.Int32
			s := setup.steps(t, func(name string) error {
				if name == "image-named" {
					named.Add(1)
				}
				if name == step && !stopped.Swap(true) {
					close(reached)
					<-goOn
				}
				return nil
			})
			src := setup.web.file("/debian", []byte("image"))
			ctx, giveUp := context.WithCancel(t.Context())
			old := inBackground(func() error { return s.Image(ctx, request("old", src, GiB)) })
			<-reached
			giveUp()
			must.ErrorIs(t, result(t, old), context.Canceled)

			// An old conversion has its space until it ends.
			next := inBackground(func() error { return s.Image(t.Context(), request("next", src, GiB)) })
			if step == "loaded" {
				must.NoError(t, result(t, next))
			}
			eventually(t, "the next one is loaded", func() bool { return setup.web.asked("/debian") == 2 })
			close(goOn)
			if step != "loaded" {
				must.NoError(t, result(t, next))
			}

			// The old one does not bring its image any more.
			nothingLeft(t, s)
			must.Eq(t, 1, named.Load())
		})
	}
}

func TestCache_CloseEndsTheLoads(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src, _, gone := setup.web.gate("/debian", content("debian", 3*MiB), 100)
	call := inBackground(func() error { return s.Image(t.Context(), request("vm", src, GiB)) })
	eventually(t, "the server has the request", func() bool { return setup.web.asked("/debian") == 1 })
	must.NoError(t, s.Close())
	must.ErrorIs(t, result(t, call), errClosed)
	<-gone
	must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "tmp")))

	must.ErrorIs(t, s.Image(t.Context(), request("vm", src, GiB)), errClosed)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB)
	must.ErrorIs(t, err, errClosed)
	must.NoError(t, s.Close())

	// Also in a conversion.
	s = setup.open(t)
	defer setup.format.Hang("Convert")()
	src = setup.web.file("/other", []byte("other"))
	call = inBackground(func() error { return s.Image(t.Context(), request("vm", src, GiB)) })
	eventually(t, "the conversion runs", func() bool { return setup.format.Calls("Convert") == 1 })
	must.NoError(t, s.Close())
	must.ErrorIs(t, result(t, call), errClosed)
}

// Not parallel: the metrics belong to the whole program.
func TestCache_Metrics(t *testing.T) {
	sink := metrics.NewInmemSink(time.Hour, time.Hour)
	config := metrics.DefaultConfig("norca")
	config.EnableHostname, config.EnableRuntimeMetrics = false, false
	_, err := metrics.NewGlobal(config, sink)
	must.NoError(t, err)
	defer func() { _, _ = metrics.NewGlobal(config, &metrics.BlackholeSink{}) }()

	setup := newSetup(t)
	s := setup.open(t)
	cacheImage(t, s, setup.web.file("/debian", content("debian", 3*MiB)))
	must.Error(t, s.Image(t.Context(), request("vm", setup.web.source("/gone", nil), GiB)))

	data := sink.Data()[0]
	must.Eq(t, 3*float64(MiB), data.Counters["norca.client.vm.image_bytes"].Sum)
	must.Eq(t, 1, data.Samples["norca.client.vm.image_load"].Count)
}

// steps opens the store with a function that is called at each step.
func (s *setup) steps(t *testing.T, step func(name string) error) *Store {
	t.Helper()
	s.sys.step = step
	return s.open(t)
}

// allSteps returns the names of the steps of a whole life of a disk.
func allSteps(t *testing.T) []string {
	t.Helper()
	setup := newSetup(t)
	var steps []string
	s := setup.steps(t, func(name string) error {
		steps = append(steps, name)
		return nil
	})
	src := setup.web.file("/debian", []byte("image"))
	must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB)
	must.NoError(t, err)
	must.NoError(t, s.RemoveRootDisk("vm"))
	must.Eq(t, []string{
		"load-made", "load-write", "loaded", "converted", "image-ready", "image-named",
		"disk-made", "disk-cloned", "disk-recorded", "disk-named",
		"disk-gone",
	}, steps)
	return steps
}

// The disk of the host is full at each step: an error, nothing half is left, and
// the next try works.
func TestStore_FullAtEachStep(t *testing.T) {
	parallel(t)
	for _, step := range allSteps(t) {
		t.Run(step, func(t *testing.T) {
			setup := newSetup(t)
			full := true
			s := setup.steps(t, func(name string) error {
				if full && name == step {
					return &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}
				}
				return nil
			})
			src := setup.web.file("/debian", []byte("image"))
			life := func() error {
				if err := s.Image(t.Context(), request("vm", src, GiB)); err != nil {
					must.MapEmpty(t, s.holds)
					return err
				}
				if _, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB); err != nil {
					must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "vms")))
					return err
				}
				return s.RemoveRootDisk("vm")
			}
			err := life()
			must.ErrorIs(t, err, syscall.ENOSPC)
			must.ErrorIs(t, err, ErrNoSpace)
			must.ErrorContains(t, err, `the pool "local" is full`)
			full = false
			nothingLeft(t, s)
			must.NoError(t, life())
			nothingLeft(t, s)
		})
	}
}

// The agent is killed at each step. The next one finds whole files or none, and
// goes on.
func TestStore_KilledAtEachStep(t *testing.T) {
	parallel(t)
	orders := []childOrder{{HalfOf: "Convert"}, {HalfOf: "Clone"}}
	for _, step := range allSteps(t) {
		orders = append(orders, childOrder{StopAt: step})
	}
	for _, order := range orders {
		t.Run(order.StopAt+order.HalfOf, func(t *testing.T) {
			setup := newSetup(t)
			src := setup.web.file("/debian", []byte("image"))
			order.Dir, order.State, order.Source, order.Owner = setup.dir, setup.state, src, "vm"
			must.Eq(t, childStopped, runOrder(t, setup, order))

			s := setup.open(t)
			must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "tmp")))
			for _, name := range names(t, filepath.Join(setup.dir, "images")) {
				must.Eq(t, fileOf(src.Digest), name)
				text, err := os.ReadFile(imagePath(setup.dir, src))
				must.NoError(t, err)
				must.Eq(t, "fake disk of 5 bytes\nimage", string(text))
			}
			for _, name := range names(t, filepath.Join(setup.dir, "vms")) {
				must.Eq(t, "vm", name)
				must.Eq(t, []string{"disk.json", "root.qcow2"}, names(t, filepath.Join(setup.dir, "vms", "vm")))
				text, err := os.ReadFile(filepath.Join(setup.dir, "vms", "vm", "root.qcow2"))
				must.NoError(t, err)
				must.Eq(t, fmt.Sprintf("fake disk of %d bytes\nimage", GiB), string(text))
			}

			must.NoError(t, s.RemoveRootDisk("vm"))
			must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
			_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB)
			must.NoError(t, err)
		})
	}
}

// runOrder starts this program as another agent, and returns how it ended.
func runOrder(t *testing.T, setup *setup, order childOrder) int {
	t.Helper()
	order.Cert = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: setup.web.Certificate().Raw})
	text, err := json.Marshal(order)
	must.NoError(t, err)
	program, err := os.Executable()
	must.NoError(t, err)
	child := exec.CommandContext(t.Context(), program)
	child.Env = append(os.Environ(), childEnv+"="+string(text))
	out, err := child.CombinedOutput()
	if _, ended := errors.AsType[*exec.ExitError](err); !ended {
		must.NoError(t, err)
	}
	t.Logf("%s", out)
	return child.ProcessState.ExitCode()
}

// Many VMs come and go at once, with little space. No number is lost, and no disk
// ever stands on an image that is gone.
func TestStore_ManyAtOnce(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.cache.MaxSize = "8MiB"
	setup.space.other.total = 40 * MiB
	setup.format.Disks.Shared = true
	s := setup.open(t)
	var images []*structs.VMImageSource
	for i := range 5 {
		images = append(images, setup.web.file(fmt.Sprint("/", i), content(fmt.Sprint(i), MiB)))
	}

	var wg sync.WaitGroup
	var started, refused int
	var mu sync.Mutex
	for vm := range 8 {
		wg.Go(func() {
			owner := fmt.Sprint("vm", vm)
			for round := range 10 {
				src := images[(vm*3+round)%len(images)]
				ctx, cancel := context.WithCancel(context.Background())
				if (vm+round)%7 == 0 {
					cancel() // it gives up at once
				}
				err := s.Image(ctx, request(owner, src, 4*MiB))
				if err == nil {
					_, err = s.NewRootDisk(ctx, owner, src.Digest, "", 4*MiB)
				}
				if err == nil {
					if _, statErr := os.Stat(imagePath(setup.dir, src)); statErr != nil {
						t.Error("the image of a disk is gone:", statErr)
					}
				} else if !errors.Is(err, ErrNoSpace) && !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
				mu.Lock()
				if err == nil {
					started++
				} else {
					refused++
				}
				mu.Unlock()
				cancel()
				s.Release(owner)
				if err := s.RemoveRootDisk(owner); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	t.Logf("%d started, %d refused", started, refused)
	must.Positive(t, started)
	nothingLeft(t, s)
	must.MapEmpty(t, s.holds)
	must.MapEmpty(t, s.promises)
	must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "vms")))
}
