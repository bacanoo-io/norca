// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// told is a request, and the texts that its user sees.
func told(r *ImageRequest) (*ImageRequest, func() []string) {
	var mu sync.Mutex
	var texts []string
	r.Progress = func(text string) {
		mu.Lock()
		defer mu.Unlock()
		texts = append(texts, text)
	}
	return r, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), texts...)
	}
}

// Three VMs with three images start on an empty pool. Each image could fill half of
// the cache, and is small.
func TestConversion_OneAfterTheOther(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		setup.format.virtual = 25 * GiB
		s := setup.open(t)
		release := setup.format.Hang("Convert")
		var calls []<-chan error
		var texts func() []string
		for i := range 3 {
			src := setup.web.file(fmt.Sprint("/", i), content(fmt.Sprint(i), MiB))
			var r *ImageRequest
			r, texts = told(request(fmt.Sprint("vm", i), src, 25*GiB))
			calls = append(calls, inBackground(func() error { return s.Image(t.Context(), r) }))
			synctest.Wait()
		}
		must.Eq(t, 1, setup.format.Calls("Convert"))
		must.Eq(t, []string{
			"loading the image company/2",
			"the image company/2 waits, because the image company/0 is being converted",
		}, texts())
		release()
		for _, call := range calls {
			must.NoError(t, result(t, call))
		}
		must.Eq(t, "converting the image company/2", texts()[2])
		must.Len(t, 3, names(t, filepath.Join(setup.dir, "images")))
		nothingLeft(t, s)
	})
}

func TestConversion_WaitsWithItsContext(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		s := setup.open(t)
		defer setup.format.Hang("Convert")()
		one, two := setup.web.file("/1", content("1", MiB)), setup.web.file("/2", content("2", MiB))
		first := inBackground(func() error { return s.Image(t.Context(), request("1", one, GiB)) })
		synctest.Wait()
		ctx, giveUp := context.WithCancel(t.Context())
		second := inBackground(func() error { return s.Image(ctx, request("2", two, GiB)) })
		synctest.Wait()
		giveUp()
		must.ErrorIs(t, result(t, second), context.Canceled)
		synctest.Wait()
		must.Len(t, 1, names(t, filepath.Join(setup.dir, "tmp"))) // the file of the first one
		must.Eq(t, 1, setup.format.Calls("Convert"))
		setup.format.Fail("Convert", fmt.Errorf("broken"))
		must.NoError(t, s.Close())
		must.ErrorIs(t, result(t, first), errClosed)
	})
}

// The space of a conversion is only taken until its end. A VM that fits without it
// waits, whatever it needs the space for.
func TestConversion_OthersWaitForItsSpace(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		setup.space.other.total = 100 * GiB
		s := setup.open(t)
		small := setup.web.file("/small", content("small", MiB))
		cacheImage(t, s, small)
		must.NoError(t, s.Image(t.Context(), request("cached", small, 20*GiB)))

		setup.format.virtual = 40 * GiB
		release := setup.format.Hang("Convert")
		big := setup.web.file("/big", content("big", MiB))
		first := inBackground(func() error { return s.Image(t.Context(), request("big", big, 40*GiB)) })
		synctest.Wait()
		setup.format.virtual = 0

		// 20 GiB are left for the first one now, and 60 without the conversion.
		disk := inBackground(func() error {
			_, err := s.NewRootDisk(t.Context(), "cached", small.Digest, "", 30*GiB)
			return err
		})
		synctest.Wait()
		r, texts := told(request("new", setup.web.file("/new", content("new", MiB)), 25*GiB))
		image := inBackground(func() error { return s.Image(t.Context(), r) })
		synctest.Wait()
		must.Eq(t, 1, len(texts()))
		must.Eq(t, `waiting for space in the pool "local", because the image company/big is being converted`, texts()[0])
		must.Zero(t, setup.format.Calls("Clone"))

		// Who gives up is gone, and what would not fit without the conversion either
		// learns it at once.
		ctx, giveUp := context.WithCancel(t.Context())
		third := inBackground(func() error { return s.Image(ctx, request("third", small, 25*GiB)) })
		synctest.Wait()
		giveUp()
		must.ErrorIs(t, result(t, third), context.Canceled)
		must.ErrorIs(t, s.Image(t.Context(), request("huge", small, 70*GiB)), ErrNoSpace)

		release()
		must.NoError(t, result(t, first))
		must.NoError(t, result(t, disk))
		must.NoError(t, result(t, image))
		nothingLeft(t, s)
	})
}

// Images that wait for their conversion do not take the space again before a VM
// that waited longer.
func TestConversion_WhoWaitsIsNext(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		setup.space.other.total = 100 * GiB
		s := setup.open(t)
		small := setup.web.file("/small", content("small", MiB))
		cacheImage(t, s, small)
		setup.format.virtual = 30 * GiB
		release := setup.format.Hang("Convert")
		var calls []<-chan error
		for i := range 2 {
			src := setup.web.file(fmt.Sprint("/", i), content(fmt.Sprint(i), MiB))
			calls = append(calls, inBackground(func() error { return s.Image(t.Context(), request(src.Name[8:], src, 30*GiB)) }))
			synctest.Wait()
		}
		vm := inBackground(func() error { return s.Image(t.Context(), request("small", small, 35*GiB)) })
		synctest.Wait()
		again := setup.format.Hang("Convert") // the second conversion does not end
		release()
		must.NoError(t, answers(t, time.Second, func() error { return <-vm }))
		again()
		must.NoError(t, result(t, calls[0]))
		must.NoError(t, result(t, calls[1]))
		// It got what the VM left: 100, less two disks, and the files.
		must.Less(t, 6*GiB, setup.format.given()[2])
	})
}

// The next conversion does not begin before all have asked again that waited.
func TestConversion_NextOneLetsOthersAsk(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		s := setup.open(t)
		release := setup.format.Hang("Convert")
		var calls []<-chan error
		for i := range 2 {
			src := setup.web.file(fmt.Sprint("/", i), content(fmt.Sprint(i), MiB))
			calls = append(calls, inBackground(func() error { return s.Image(t.Context(), request(fmt.Sprint(i), src, GiB)) }))
			synctest.Wait()
		}
		s.mu.Lock()
		c := s.conversion
		c.asked.Add(1) // somebody waits
		s.mu.Unlock()
		release()
		must.NoError(t, result(t, calls[0]))
		synctest.Wait()
		must.Eq(t, 1, setup.format.Calls("Convert"))
		c.asked.Done()
		must.NoError(t, result(t, calls[1]))
	})
}

// The file of an image needs space too while it comes.
func TestConversion_DownloadsWait(t *testing.T) {
	for _, length := range []bool{true, false} {
		t.Run(fmt.Sprint("with a length ", length), func(t *testing.T) {
			bubble(t, func(t *testing.T, setup *setup) {
				setup.space.other.total = 30 * MiB
				setup.pools[0].Overcommit = 1000
				setup.format.virtual = GiB
				var s *Store
				var texts []string // when a file has come
				s = setup.steps(t, func(name string) error {
					if name == "loaded" {
						s.mu.Lock()
						defer s.mu.Unlock()
						for _, l := range s.loads {
							if l.src.Name == "company/2" {
								texts = append(texts, l.status.text)
							}
						}
					}
					return nil
				})
				release := setup.format.Hang("Convert")
				first := inBackground(func() error {
					return s.Image(t.Context(), request("1", setup.web.file("/1", content("1", MiB)), GiB))
				})
				synctest.Wait()
				must.Eq(t, []int64{30 * MiB}, setup.format.given())

				src := setup.web.file("/2", content("2", 3*MiB))
				if !length {
					setup.web.handle("/2", withoutLength(content("2", 3*MiB)))
				}
				second := inBackground(func() error { return s.Image(t.Context(), request("2", src, GiB)) })
				time.Sleep(time.Hour) // the server is not slow
				release()
				must.NoError(t, result(t, first))
				must.NoError(t, result(t, second))
				must.Len(t, 1, texts)
				must.StrHasPrefix(t, "loading the image company/2", texts[0]) // it waits no more
				nothingLeft(t, s)
			})
		})
	}
}

// An image that says it is large takes no more of the cache than it needs.
func TestCache_LargeSizeSmallImage(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.cache.MaxSize = "40MiB"
	s := setup.open(t)
	for i := range 10 {
		cacheImage(t, s, setup.web.file(fmt.Sprint("/", i), content(fmt.Sprint(i), MiB)))
	}
	setup.format.virtual = 60 * GiB
	image := setup.web.file("/w", content("w", MiB))
	must.NoError(t, s.Image(t.Context(), request("vm", image, 60*GiB)))
	must.Len(t, 11, names(t, filepath.Join(setup.dir, "images")))

	// Only what turns out to need it gets more. It is tried a second time then.
	setup.format.needs = 38 * MiB
	before := len(setup.format.given())
	must.NoError(t, s.Image(t.Context(), request("vm", setup.web.file("/x", content("x", MiB)), 60*GiB)))
	given := setup.format.given()[before:]
	must.Len(t, 2, given)
	must.Less(t, 38*MiB, given[0])
	must.GreaterEq(t, 38*MiB, given[1])
	must.Len(t, 2, names(t, filepath.Join(setup.dir, "images"))) // the VM held the first one

	// Another error is no reason to empty the cache.
	setup.format.needs = 0
	setup.format.Fail("Convert", fmt.Errorf("broken"))
	before = len(setup.format.given())
	must.ErrorContains(t, s.Image(t.Context(), request("2", setup.web.file("/y", content("y", MiB)), 60*GiB)), "broken")
	must.Len(t, before+1, setup.format.given())
}

// Others fill the pool while an image is converted. Another host can have space.
func TestCache_FilledByOthers(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	setup.format.Fail("Convert", fmt.Errorf("qemu-img convert: %w", syscall.ENOSPC))
	err := s.Image(t.Context(), request("vm", setup.web.file("/a", content("a", MiB)), GiB))
	must.ErrorIs(t, err, ErrNoSpace)
	must.ErrorContains(t, err, `the pool "local" is full`)
}

// Whose image is there has its space too, until the disk is made.
func TestPool_SpaceIsKeptForTheDisk(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.space.other.total = 10 * GiB
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	must.NoError(t, s.Image(t.Context(), request("a", src, 8*GiB)))
	must.ErrorIs(t, s.Image(t.Context(), request("b", src, 8*GiB)), ErrNoSpace)
	must.NoError(t, s.Image(t.Context(), request("a", src, 8*GiB))) // it is asked twice
	_, err := s.NewRootDisk(t.Context(), "b", src.Digest, "", 8*GiB)
	must.ErrorIs(t, err, ErrNoSpace)
	_, err = s.NewRootDisk(t.Context(), "a", src.Digest, "", 8*GiB)
	must.NoError(t, err)

	// Its disk goes, and nothing is kept any more.
	must.NoError(t, s.RemoveRootDisk("a"))
	must.NoError(t, s.Image(t.Context(), request("b", src, 8*GiB)))
	must.ErrorIs(t, s.Image(t.Context(), request("a", src, 8*GiB)), ErrNoSpace)
	s.Release("b")
	must.NoError(t, s.Image(t.Context(), request("a", src, 8*GiB)))

	// After an error it is as before.
	gone := setup.web.source("/gone", []byte("gone"))
	must.ErrorContains(t, s.Image(t.Context(), request("a", gone, GiB)), "404")
	must.ErrorIs(t, s.Image(t.Context(), request("b", src, 8*GiB)), ErrNoSpace)
	s.Release("a")
	must.ErrorContains(t, s.Image(t.Context(), request("a", gone, 8*GiB)), "404")
	must.MapNotContainsKey(t, s.timers, "a")
	must.NoError(t, s.Image(t.Context(), request("b", src, 8*GiB)))
}

// A disk that has its place counts once, also before its caller knows it.
func TestPool_DiskCountsOnce(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	setup.space.other.total = 10 * GiB
	var s *Store
	var src *structs.VMImageSource
	s = setup.steps(t, func(name string) error {
		if name != "disk-named" {
			return nil
		}
		return s.Image(t.Context(), request("other", src, 5*GiB))
	})
	src = setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", 4*GiB)
	must.NoError(t, err)
}

// A disk that failed at the last moment was at its place already. It leaves it as a
// whole: half of it would be a disk that nobody knows.
func TestRootDisk_FailsAtItsPlace(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	var s *Store
	var place, atTheEnd []string
	s = setup.steps(t, func(name string) error {
		if name == "disk-gone" {
			place, atTheEnd = names(t, filepath.Join(setup.dir, "vms")), names(t, filepath.Join(setup.dir, "tmp"))
		}
		if name == "disk-named" {
			return os.ErrInvalid
		}
		return nil
	})
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.ErrorIs(t, err, os.ErrInvalid)
	must.SliceEmpty(t, place)
	must.Len(t, 1, atTheEnd)
	must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "vms")))
	nothingLeft(t, s)
}
