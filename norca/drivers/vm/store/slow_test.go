// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// slow lets each look at the space of a pool take 4 seconds from now on. That is not
// silent.
func (s *setup) slow(store *Store, dir string) {
	space := store.sys.space
	store.sys.space = func(of string) (fileSystem, error) {
		if of == dir {
			time.Sleep(4 * time.Second)
		}
		return space(of)
	}
}

func TestPool_SlowDoesNotSlowOthers(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		setup.space.other.total = 100 * GiB
		setup.cache.MaxSize = "3.5MiB"
		far := setup.second(t, "far")
		s := setup.open(t)
		src, unused := setup.web.file("/a", content("a", MiB)), setup.web.file("/unused", content("u", MiB))
		usedThere := setup.web.file("/there", content("there", MiB))
		cacheImage(t, s, src)
		cacheImage(t, s, usedThere)
		_, err := s.NewRootDisk(t.Context(), "there", usedThere.Digest, "far", GiB)
		must.NoError(t, err)
		cacheImage(t, s, unused)
		setup.slow(s, far)

		// One call after the other keeps the slow pool busy.
		ctx, stop := context.WithCancel(t.Context())
		var busy sync.WaitGroup
		for i := range 3 {
			busy.Go(func() {
				for ctx.Err() == nil {
					_, _ = s.NewRootDisk(ctx, fmt.Sprint("far", i), src.Digest, "far", GiB)
					_ = s.RemoveRootDisk(fmt.Sprint("far", i))
				}
			})
		}
		time.Sleep(time.Minute)

		begin := time.Now()
		var calls []<-chan error
		for i := range 10 {
			calls = append(calls, inBackground(func() error {
				owner := fmt.Sprint("vm", i)
				if err := s.Image(t.Context(), request(owner, src, GiB)); err != nil {
					return err
				}
				if _, err := s.NewRootDisk(t.Context(), owner, src.Digest, "local", GiB); err != nil {
					return err
				}
				s.Release(owner)
				return s.RemoveRootDisk(owner)
			}))
		}
		for _, call := range calls {
			must.NoError(t, result(t, call))
		}
		// A new image, and an old one goes for it. The one that a disk in the slow pool
		// needs stays.
		must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
		must.NoError(t, s.Image(t.Context(), request("new", setup.web.file("/new", content("new", MiB)), GiB)))
		must.Eq(t, 0, time.Since(begin))
		must.FileNotExists(t, imagePath(setup.dir, unused))
		must.FileExists(t, imagePath(setup.dir, usedThere))

		stop()
		busy.Wait()
	})
}

func TestTurn_WithoutAChange(t *testing.T) {
	parallel(t)
	s := newSetup(t).open(t)
	p := s.pools[0]
	unexpected := func() { t.Error("it was called") }

	// Nobody wants the result any more.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	must.ErrorIs(t, s.turn(ctx, p, func() error { unexpected(); return nil }, unexpected), context.Canceled)

	must.ErrorIs(t, s.turn(t.Context(), p, func() error { return os.ErrInvalid }, unexpected), os.ErrInvalid)

	s.sys.space = func(string) (fileSystem, error) { return fileSystem{}, os.ErrPermission }
	must.ErrorIs(t, s.refresh(t.Context(), p), os.ErrPermission)
}

// endsLater is a context that ends when somebody asks for the nth time if it ended. So
// it can end between a look that was good and the question after it.
type endsLater struct {
	context.Context
	left int
}

func (c *endsLater) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestPool_CallEndsAfterALook(t *testing.T) {
	parallel(t)
	take := map[string]func(s *Store, ctx context.Context) error{
		"disk": func(s *Store, ctx context.Context) error {
			return s.admitDisk(ctx, s.cache, "vm", 1<<60, func() {}) // never enough, so all pools are asked
		},
		"image": func(s *Store, ctx context.Context) error {
			return s.book(ctx, &booking{pool: s.cache, path: "x"}, 1, math.MaxInt64, 1)
		},
	}
	for what, call := range take {
		for _, isAway := range []bool{false, true} {
			t.Run(fmt.Sprint(what, ", a pool was away: ", isAway), func(t *testing.T) {
				ended := 0
				for left := range 20 {
					setup := newSetup(t)
					far := setup.second(t, "far")
					setup.space.fs[far] = setup.space.other
					back := func() {}
					if isAway {
						must.NoError(t, setup.open(t).Close())
						must.NoError(t, os.Rename(far, far+"-away"))
						back = func() { must.NoError(t, os.Rename(far+"-away", far)) }
					}
					s := setup.open(t)
					back()
					ctx := &endsLater{t.Context(), left}
					err := call(s, ctx)
					if ctx.left < 0 {
						ended++
						must.ErrorIs(t, err, context.Canceled)
					} else {
						must.False(t, errors.Is(err, context.Canceled))
					}
				}
				must.Between(t, 3, ended, 19)
			})
		}
	}
}

// A new image is in the place of a foreign one, and the look after it still goes on.
// Another call needs space then, and knows only the old one, which no VM holds.
func TestCache_NewImageStays(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	old := evictable(t, s)[0]
	s.cache.opened.foreign[old.digest] = true
	before, err := os.Stat(old.path)
	must.NoError(t, err)

	space, chosen := s.sys.space, []*image{}
	s.sys.space = func(dir string) (fileSystem, error) {
		if now, err := os.Stat(old.path); err == nil && !os.SameFile(before, now) && len(chosen) == 0 {
			_, _, i, err := s.answer(&question{pool: s.cache, least: 1, enough: math.MaxInt64, room: func(*view) int64 { return 1 }})
			test.NoError(t, err)
			chosen = append(chosen, i)
		}
		return space(dir)
	}
	must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
	must.Len(t, 1, chosen)
	must.NotNil(t, chosen[0])
	must.NoError(t, s.evict(t.Context(), chosen[0]))
	must.FileExists(t, old.path)
	_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
	must.NoError(t, err)
}

// A disk is on its way out, and its pool is busy. Until it is moved, it counts as a disk,
// and after that as a removal, but never as both.
func TestPool_RemovedDiskCountsOnce(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		s := setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		left := func() int64 {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.view().unpromised(s.cache)
		}
		before := left()
		_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
		must.NoError(t, err)
		must.Eq(t, before-GiB, left())

		space := s.sys.space
		s.sys.space = func(dir string) (fileSystem, error) {
			time.Sleep(time.Second)
			return space(dir)
		}
		var isMoved, goOn = make(chan struct{}), make(chan struct{})
		s.sys.step = func(name string) error {
			if name == "disk-gone" {
				close(isMoved)
				<-goOn
			}
			return nil
		}
		removed := inBackground(func() error { return s.RemoveRootDisk("vm") })
		synctest.Wait()
		must.Eq(t, before-GiB, left()) // the pool is still busy
		<-isMoved
		must.Eq(t, before-GiB, left()) // its files are still there
		close(goOn)
		must.NoError(t, result(t, removed))
		must.Eq(t, before, left())
	})
}

// A pool was away at the start, and is there again. Nobody looked at it since then, and
// without it no image can go.
func TestPool_BackWhenAnImageHasToGo(t *testing.T) {
	parallel(t)
	setup, far, src := mountedPool(t)
	setup.cache.MaxSize = "2.5MiB"
	back := setup.lose(t, far)
	s := setup.open(t)
	unused := setup.web.file("/unused", content("u", MiB))
	cacheImage(t, s, unused)
	next := setup.web.file("/next", content("n", MiB))
	must.ErrorIs(t, s.Image(t.Context(), request("next", next, GiB)), ErrNoSpace)
	back()
	must.NoError(t, s.Image(t.Context(), request("next", next, GiB)))
	must.FileNotExists(t, imagePath(setup.dir, unused))
	must.FileExists(t, imagePath(setup.dir, src)) // a disk there needs it
}

// The store closes while a call asks for space.
func TestPool_NoSpaceAfterClose(t *testing.T) {
	parallel(t)
	s := newSetup(t).open(t)
	setClosed := func(is bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closed = is
	}
	setClosed(true)
	defer setClosed(false)
	err := s.admitDisk(t.Context(), s.pools[0], "vm", GiB, func() { t.Error("it got the space") })
	must.ErrorIs(t, err, errClosed)
}

// A file grows in one pool, and somebody asks for space in another one on the same file
// system.
func TestPool_NumbersOfTheOtherPool(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	far := setup.second(t, "far")
	setup.space.other.total = 10 * MiB
	setup.space.fs[far] = setup.space.other
	setup.pools[0].Overcommit, setup.pools[1].Overcommit = 1000, 1000
	s := setup.open(t)
	book := func(b *booking, bytes int64) error { return s.book(t.Context(), b, bytes, bytes, bytes) }
	first := &booking{pool: s.pools[0], path: filepath.Join(setup.dir, "tmp", "first")}
	other := &booking{pool: s.pools[1], path: filepath.Join(far, "tmp", "other")}
	must.NoError(t, book(first, 7*MiB))
	must.NoError(t, os.WriteFile(first.path, make([]byte, 6*MiB), 0o600))
	setup.space.take(6 * MiB)
	must.ErrorIs(t, book(other, 4*MiB), ErrNoSpace)
	must.NoError(t, book(other, 3*MiB))
	s.unbook(other)

	// The numbers of the first pool are newer than those of the other one.
	must.NoError(t, s.refresh(t.Context(), s.pools[1]))
	setup.space.take(9 * MiB)
	must.NoError(t, s.refresh(t.Context(), s.pools[0]))
	s.unbook(first)
	s.mu.Lock()
	defer s.mu.Unlock()
	must.Eq(t, MiB, s.view().unreserved(s.pools[1]))
}

// An image is chosen to go, and a VM asks for it before it is gone.
func TestCache_NeededWhileItLeaves(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	old := evictable(t, s)[0]
	s.mu.Lock()
	s.leaving[old.path] = true
	s.mu.Unlock()
	must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
	must.Eq(t, 2, setup.web.asked("/a"))

	// The new one stays.
	must.NoError(t, s.evict(t.Context(), &old))
	must.FileExists(t, old.path)
	nothingLeft(t, s)

	// The image came between the look and the load.
	l, _, err := s.joinNow("vm2", old.digest, src)
	must.NoError(t, err)
	must.Nil(t, l)
}

// The call that needed the space ends before the image is gone.
func TestCache_StaysIfItCannotLeave(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	old := evictable(t, s)[0]
	s.mu.Lock()
	s.leaving[old.path] = false
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	must.ErrorIs(t, s.evict(ctx, &old), context.Canceled)
	must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
	must.Eq(t, 1, setup.web.asked("/a"))

	// Another call is removing it.
	s.Release("vm")
	s.mu.Lock()
	s.letGo(old.path)
	s.mu.Unlock()
	space, looks := s.sys.space, 0
	s.sys.space = func(dir string) (fileSystem, error) {
		s.mu.Lock()
		if looks++; looks == 1 {
			s.letGo(old.path)
		}
		s.mu.Unlock()
		if looks == 1 {
			test.ErrorIs(t, s.evict(ctx, &old), context.Canceled)
			s.mu.Lock()
			test.False(t, s.has(old.digest))
			s.mu.Unlock()
		}
		return space(dir)
	}
	must.NoError(t, s.evict(t.Context(), &old))
	must.NoError(t, s.Image(t.Context(), request("vm2", src, GiB)))
	must.Eq(t, 2, setup.web.asked("/a"))
	nothingLeft(t, s)
}

// Somebody deleted the disk by hand.
func TestRootDisk_RemovedByOthers(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", MiB))
	cacheImage(t, s, src)
	for range 2 {
		_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", GiB)
		must.NoError(t, err)
		must.NoError(t, os.RemoveAll(filepath.Join(setup.dir, "vms", "vm")))
	}
	must.NoError(t, s.RemoveRootDisk("vm"))
	nothingLeft(t, s)
}

// Pools hang and come back while VMs come and go. What a caller has stays, and
// nothing else.
func TestStore_AnyOrder(t *testing.T) {
	for seed := range int64(25) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			bubble(t, func(t *testing.T, setup *setup) { anyOrder(t, setup, seed) })
		})
	}
}

func anyOrder(t *testing.T, setup *setup, seed int64) {
	setup.cache.MaxSize = "5MiB"
	far := setup.second(t, "far")
	s, err := setup.tryOpen()
	must.NoError(t, err)
	var images []*structs.VMImageSource
	for i := range 4 {
		images = append(images, setup.web.file(fmt.Sprint("/", i), content(fmt.Sprint("i", i), 2*MiB)))
	}
	var mu sync.Mutex
	has := map[string]string{}
	stop := make(chan struct{})
	var hangs, vms sync.WaitGroup
	hangs.Go(func() {
		r := rand.New(rand.NewSource(seed))
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Duration(r.Intn(4000)) * time.Millisecond):
			}
			goOn := setup.files.stop([]string{setup.dir, far}[r.Intn(2)])
			time.Sleep(time.Duration(r.Intn(12000)) * time.Millisecond)
			goOn()
		}
	})
	for vm := range 5 {
		vms.Go(func() {
			r := rand.New(rand.NewSource(seed*100 + int64(vm)))
			owner := fmt.Sprint("vm", vm)
			call := func(do func(ctx context.Context) error) error {
				ctx, cancel := context.WithTimeout(t.Context(), time.Duration(1+r.Intn(60000))*time.Millisecond)
				defer cancel()
				return do(ctx)
			}
			for range 6 {
				time.Sleep(time.Duration(r.Intn(5000)) * time.Millisecond)
				src, pool := images[r.Intn(4)], []string{"local", "far"}[r.Intn(2)]
				ask := request(owner, src, GiB)
				ask.Pool = pool
				if call(func(ctx context.Context) error { return s.Image(ctx, ask) }) != nil ||
					call(func(context.Context) error { return s.RemoveRootDisk(owner) }) != nil {
					continue
				}
				mu.Lock()
				delete(has, owner)
				mu.Unlock()
				_ = call(func(ctx context.Context) error {
					made, err := s.NewRootDisk(ctx, owner, src.Digest, pool, GiB)
					if err == nil {
						mu.Lock()
						has[owner] = made.Path
						mu.Unlock()
					}
					return err
				})
			}
		})
	}
	vms.Wait()
	close(stop)
	hangs.Wait()
	time.Sleep(time.Minute)
	synctest.Wait()
	for owner, path := range has {
		must.FileExists(t, path, must.Sprint(owner))
		record, err := readRecord(filepath.Dir(path))
		must.NoError(t, err)
		if record.Shared {
			_, err = os.Lstat(record.Base)
			must.NoError(t, err)
		}
	}
	must.SliceEmpty(t, s.Strays(func(owner string) bool { return has[owner] != "" }))
	nothingLeft(t, s)
	must.NoError(t, s.Close())
}
