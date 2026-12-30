// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const silentFar = `the pool "far" does not answer`

// answers is an error if the call does not return before this time.
func answers(t *testing.T, limit time.Duration, call func() error) error {
	t.Helper()
	result := inBackground(call)
	select {
	case err := <-result:
		return err
	case <-time.After(limit):
		t.Fatalf("the call still waits after %s", limit)
		return nil
	}
}

func TestPool_SilentStopsNoOther(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		far := setup.second(t, "far")
		s, err := setup.tryOpen()
		must.NoError(t, err)
		src, unused := setup.web.file("/a", content("a", MiB)), setup.web.file("/unused", content("u", MiB))
		cacheImage(t, s, unused)
		for owner, pool := range map[string]string{"near": "local", "far": "far"} {
			must.NoError(t, s.Image(t.Context(), request(owner, src, GiB)))
			_, err := s.NewRootDisk(t.Context(), owner, src.Digest, pool, GiB)
			must.NoError(t, err)
		}
		goOn := setup.files.stop(far)
		defer goOn()

		// Who comes first learns it. The context of a caller ends its call before.
		short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		fingerprint := inBackground(func() error {
			must.StrContains(t, s.Space()[1].Problem, silentFar)
			return nil
		})
		synctest.Wait()
		begin := time.Now()
		must.ErrorIs(t, answers(t, time.Minute, func() error {
			_, err := s.NewRootDisk(short, "x", src.Digest, "local", GiB)
			return err
		}), context.DeadlineExceeded)
		must.Eq(t, 100*time.Millisecond, time.Since(begin))
		must.NoError(t, result(t, fingerprint))
		must.LessEq(t, 10*time.Second, time.Since(begin))

		// That holds also for the one who looks.
		goOn()
		synctest.Wait()
		goOn = setup.files.stop(far)
		defer goOn()
		short, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		begin = time.Now()
		must.ErrorIs(t, s.decide(short, func() error {
			_, err := s.look(short)
			return err
		}), context.DeadlineExceeded)
		must.Eq(t, 100*time.Millisecond, time.Since(begin))
		must.StrContains(t, s.Space()[1].Problem, silentFar)

		// From now on nobody waits.
		begin = time.Now()
		next := setup.web.file("/b", content("b", MiB))
		r := request("vm", src, GiB)
		r.Pool = "far"
		for name, call := range map[string]func() error{
			"image in the cache": func() error { return s.Image(t.Context(), request("1", src, GiB)) },
			"new image":          func() error { return s.Image(t.Context(), request("2", next, GiB)) },
			"release":            func() error { s.Release("far"); return nil },
			"space": func() error {
				space := s.Space()
				must.Eq(t, "", space[0].Problem)
				must.StrContains(t, space[1].Problem, silentFar)
				must.Zero(t, space[1].TotalBytes)
				return nil
			},
			"strays": func() error {
				must.Eq(t, []string{filepath.Join(setup.dir, "vms", "near")}, s.Strays(func(owner string) bool { return owner == "3" }))
				return nil
			},
			"disk": func() error {
				_, err := s.NewRootDisk(t.Context(), "3", src.Digest, "local", GiB)
				return err
			},
		} {
			must.NoError(t, answers(t, time.Minute, call), must.Sprint(name))
		}
		must.NoError(t, answers(t, time.Minute, func() error { return s.RemoveRootDisk("near") }))
		for name, call := range map[string]func() error{
			"image for a disk there": func() error { return s.Image(t.Context(), r) },
			"disk there": func() error {
				_, err := s.NewRootDisk(t.Context(), "4", src.Digest, "far", GiB)
				return err
			},
			"remove a disk there": func() error { return s.RemoveRootDisk("far") },
			// It can be there, and nobody can say it.
			"remove a disk that nobody knows": func() error { return s.RemoveRootDisk("unknown") },
		} {
			must.ErrorContains(t, answers(t, time.Minute, call), silentFar, must.Sprint(name))
		}
		must.Eq(t, 0, time.Since(begin))
		must.FileExists(t, imagePath(setup.dir, unused)) // nobody knows what the disks there need

		// The pool is there again, with all that it had.
		goOn()
		synctest.Wait()
		must.Eq(t, "", s.Space()[1].Problem)
		must.Eq(t, []string{"far"}, names(t, filepath.Join(far, "vms")))
		must.NoError(t, s.RemoveRootDisk("far"))
		must.SliceEmpty(t, names(t, filepath.Join(far, "vms")))
		must.NoError(t, s.RemoveRootDisk("unknown"))
		nothingLeft(t, s)
		must.NoError(t, s.Close())
	})
}

// The images are in the pool that hangs.
func TestPool_SilentCache(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		far := setup.second(t, "far")
		setup.cache.Pool = "far"
		s := setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		_, err := s.NewRootDisk(t.Context(), "near", src.Digest, "local", GiB)
		must.NoError(t, err)

		// One image is on its way.
		late, open, _ := setup.web.gate("/late", content("late", 3*MiB), 1<<20)
		call := inBackground(func() error { return s.Image(t.Context(), request("late", late, GiB)) })
		synctest.Wait()
		goOn := setup.files.stop(far)
		defer goOn()
		must.ErrorContains(t, answers(t, time.Minute, func() error { return <-call }), silentFar)
		for name, call := range map[string]func() error{
			"image": func() error { return s.Image(t.Context(), request("1", src, GiB)) },
			"disk": func() error {
				_, err := s.NewRootDisk(t.Context(), "2", src.Digest, "local", GiB)
				return err
			},
		} {
			must.ErrorContains(t, answers(t, time.Minute, call), silentFar, must.Sprint(name))
		}
		// A disk goes without the images.
		must.NoError(t, answers(t, time.Minute, func() error { return s.RemoveRootDisk("near") }))
		must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "vms")))

		goOn()
		close(open)
		synctest.Wait()
		must.NoError(t, s.Image(t.Context(), request("1", src, GiB)))
		must.NoError(t, s.Image(t.Context(), request("late", late, GiB)))
		nothingLeft(t, s)
	})
}

// A pool stops in the middle of a call. What the call did not finish stays counted
// as long as it can be there, and is gone when the pool is there again.
func TestPool_SilentInTheMiddle(t *testing.T) {
	const size = 600 * GiB // two of them do not fit
	newDisk := func(s *Store, src *structs.VMImageSource, owner string) func() error {
		return func() error {
			_, err := s.NewRootDisk(context.Background(), owner, src.Digest, "far", size)
			return err
		}
	}
	for _, step := range []string{"disk-made", "disk-cloned", "disk-recorded", "disk-named", "disk-gone"} {
		t.Run(step, func(t *testing.T) {
			bubble(t, func(t *testing.T, setup *setup) {
				far := setup.second(t, "far")
				hang, stopped := make(chan struct{}), make(chan func(), 1)
				var once atomic.Bool
				s := setup.steps(t, func(name string) error {
					if name == step && !once.Swap(true) {
						stopped <- setup.files.stop(far)
						<-hang
					}
					return nil
				})
				src := setup.web.file("/a", content("a", MiB))
				cacheImage(t, s, src)
				call := newDisk(s, src, "vm")
				if step == "disk-gone" {
					must.NoError(t, call())
					call = func() error { return s.RemoveRootDisk("vm") }
				}
				must.ErrorContains(t, answers(t, time.Minute, call), silentFar)
				must.ErrorContains(t, answers(t, time.Minute, func() error { return s.RemoveRootDisk("vm") }), silentFar)

				// The pool answers again, but that call is still not back.
				(<-stopped)()
				synctest.Wait()
				must.ErrorIs(t, answers(t, time.Minute, newDisk(s, src, "other")), ErrNoSpace)
				close(hang)
				synctest.Wait()
				must.SliceEmpty(t, names(t, filepath.Join(far, "vms")))
				nothingLeft(t, s)
				must.NoError(t, s.RemoveRootDisk("vm"))
				must.NoError(t, newDisk(s, src, "other")())
				must.NoError(t, s.RemoveRootDisk("other"))
				must.NoError(t, newDisk(s, src, "vm")())
			})
		})
	}
}

// A disk gets its name after its caller has left.
func TestRootDisk_NamedTooLate(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		far := setup.second(t, "far")
		stopped := make(chan func(), 1)
		s := setup.steps(t, func(name string) error {
			if name == "disk-recorded" {
				stopped <- setup.files.stop(far) // the next look is the one that names it
			}
			return nil
		})
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		must.ErrorContains(t, answers(t, time.Minute, func() error {
			_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "far", GiB)
			return err
		}), silentFar)
		(<-stopped)()
		synctest.Wait()
		must.SliceEmpty(t, names(t, filepath.Join(far, "vms")))
		nothingLeft(t, s)
	})
}

// The caller of a disk leaves, and the VM is destroyed at once.
func TestRootDisk_RemovedAfterItWasGivenUp(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		s := setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		defer setup.format.Hang("Clone")()
		ctx, giveUp := context.WithTimeout(t.Context(), time.Second)
		defer giveUp()
		_, err := s.NewRootDisk(ctx, "vm", src.Digest, "", GiB)
		must.ErrorIs(t, err, context.DeadlineExceeded)
		must.NoError(t, s.RemoveRootDisk("vm"))
		must.SliceEmpty(t, names(t, filepath.Join(setup.dir, "vms")))
		nothingLeft(t, s)
	})
}

// The next call for the VM waits until the disk that was given up is gone.
func TestRootDisk_MadeAgainAfterItWasGivenUp(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		var once atomic.Bool
		s := setup.steps(t, func(name string) error {
			if name == "disk-cloned" && !once.Swap(true) {
				time.Sleep(30 * time.Second)
			}
			return nil
		})
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		newDisk := func(limit time.Duration) error {
			ctx, giveUp := context.WithTimeout(t.Context(), limit)
			defer giveUp()
			_, err := s.NewRootDisk(ctx, "vm", src.Digest, "", GiB)
			return err
		}
		begin := time.Now()
		must.ErrorIs(t, newDisk(time.Second), context.DeadlineExceeded)
		must.ErrorIs(t, newDisk(time.Second), context.DeadlineExceeded)
		must.Eq(t, 2*time.Second, time.Since(begin))
		must.NoError(t, newDisk(time.Minute))
		nothingLeft(t, s)
	})
}

// The pool stops when a disk is moved, and nobody knows if it was.
func TestRootDisk_RemovedTooLate(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		far := setup.second(t, "far")
		var s *Store
		goOn := setup.hangOnce(far, func() bool {
			if s == nil {
				return false
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return len(s.removals) > 0
		})
		defer goOn()
		s = setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "far", GiB)
		must.NoError(t, err)

		begin := time.Now()
		must.ErrorContains(t, answers(t, time.Minute, func() error { return s.RemoveRootDisk("vm") }), silentFar)
		must.Eq(t, 5*time.Second, time.Since(begin))
		must.Eq(t, []string{"vm"}, names(t, filepath.Join(far, "vms")))
		goOn()
		synctest.Wait()
		must.SliceEmpty(t, names(t, filepath.Join(far, "vms")))
		nothingLeft(t, s)
		must.NoError(t, s.RemoveRootDisk("vm"))
	})
}

// The pool stops when a load makes its directory.
func TestCache_DirectoryTooLate(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		var s *Store
		goOn := setup.hangOnce(setup.dir, func() bool {
			if s == nil {
				return false
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return len(s.loads) > 0
		})
		defer goOn()
		s = setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		must.ErrorContains(t, answers(t, time.Minute, func() error { return s.Image(t.Context(), request("vm", src, GiB)) }),
			`the pool "local" does not answer`)
		goOn()
		synctest.Wait()
		nothingLeft(t, s)
		must.NoError(t, s.Image(t.Context(), request("vm", src, GiB)))
	})
}

// A pool stops while Open takes useless images away.
func TestOpen_SilentWhileItTidies(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		far := setup.second(t, "far")
		s := setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		must.NoError(t, s.Close())
		useless := imagePath(far, src)
		must.NoError(t, os.Rename(imagePath(setup.dir, src), useless))

		// First the space is read, and then the image goes.
		var isOpen atomic.Bool
		var looks atomic.Int32
		setup.sys.owner = func(os.FileInfo) int { isOpen.Store(true); return os.Geteuid() }
		goOn := setup.hangOnce(far, func() bool { return isOpen.Load() && looks.Add(1) == 2 })
		defer goOn()
		s = setup.open(t)
		must.StrContains(t, s.Space()[1].Problem, silentFar)
		must.FileExists(t, useless)
		goOn()
		synctest.Wait()
		must.Eq(t, "", s.Space()[1].Problem)
	})
}

func TestStore_CloseHasALimit(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		far := setup.second(t, "far")
		s, err := setup.tryOpen()
		must.NoError(t, err)
		goOn := setup.files.stop(far)
		s.Space()

		begin := time.Now()
		err = answers(t, 5*time.Minute, s.Close)
		must.ErrorContains(t, err, `the pool "far" has calls that do not return`)
		must.StrNotContains(t, err.Error(), "local")
		must.Between(t, time.Second, time.Since(begin), 30*time.Second)

		// What still waits can change the files there. So no other store gets them, and
		// the healthy pool is free.
		goOn()
		synctest.Wait()
		must.NoError(t, setup.open(t).Close())
	})
}

func TestStore_CloseKeepsTheLockOfWhatStillRuns(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		hang := make(chan struct{})
		setup.sys.step = func(name string) error {
			if name == "load-write" {
				<-hang
			}
			return nil
		}
		s, err := setup.tryOpen()
		must.NoError(t, err)
		src := setup.web.file("/a", content("a", MiB))
		call := inBackground(func() error { return s.Image(t.Context(), request("vm", src, GiB)) })
		synctest.Wait()
		must.ErrorContains(t, answers(t, 5*time.Minute, s.Close), "local")
		must.ErrorIs(t, result(t, call), errClosed)
		_, err = setup.tryOpen()
		must.ErrorContains(t, err, "another agent uses the pool")
		close(hang)
		synctest.Wait()
		must.NoError(t, s.Close())
		setup.open(t)
	})
}

// The agent starts, and one pool does not answer.
func TestOpen_SilentPool(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		far := setup.second(t, "far")
		goOn := setup.files.stop(far)
		defer goOn()
		var s *Store
		must.NoError(t, answers(t, time.Minute, func() (err error) {
			s, err = setup.tryOpen()
			return err
		}))
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "local", GiB)
		must.NoError(t, err)
		must.StrContains(t, s.Space()[1].Problem, silentFar)

		goOn()
		synctest.Wait()
		_, err = s.NewRootDisk(t.Context(), "vm2", src.Digest, "far", GiB)
		must.NoError(t, err)
		must.StrContains(t, setup.log.String(), "does not answer")
		must.StrContains(t, setup.log.String(), "answers again")
		must.NoError(t, s.Close())
	})
}

func TestAsk_AfterClose(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	must.NoError(t, s.Close())
	_, err := ask(t.Context(), s.pools[0], func() (int, error) { return 1, nil })
	must.ErrorIs(t, err, errClosed)
	must.ErrorIs(t, s.RemoveRootDisk("vm"), errClosed)
}

// An error of the files is not silence.
func TestAsk_Error(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		broken := errors.New("broken")
		s := setup.open(t)
		s.sys.space = func(string) (fileSystem, error) { return fileSystem{}, broken }
		must.StrContains(t, s.Space()[0].Problem, "broken")
	})
}

// A look at many files is not silent as long as one after the other comes.
func TestAsk_SlowIsNotSilent(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		s := setup.open(t)
		p := s.pools[0]
		look := func(step time.Duration, alive bool) error {
			_, err := ask(t.Context(), p, func() (int, error) {
				for range 20 {
					time.Sleep(step)
					if alive {
						p.alive()
					}
				}
				return 0, nil
			})
			return err
		}
		must.NoError(t, look(3*time.Second, true))
		begin := time.Now()
		must.True(t, isSilent(look(3*time.Second, false)))
		must.Eq(t, 5*time.Second, time.Since(begin))
		must.True(t, isSilent(look(0, true))) // it does not wait again
		must.Eq(t, 5*time.Second, time.Since(begin))
		p.settle()
		must.True(t, isSilent(look(6*time.Second, true)))
		p.settle()

		// Who has the next turn waits for it, and not for longer than the one before.
		first := inBackground(func() error { return look(100*time.Millisecond, false) })
		synctest.Wait()
		must.NoError(t, look(100*time.Millisecond, false))
		must.NoError(t, result(t, first))
	})
}

// A conversion hangs, and others wait for its space.
func TestStore_CloseEndsWhoWaits(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		setup.space.other.total = 100 * GiB
		hang := make(chan struct{})
		setup.sys.step = func(name string) error {
			if name == "converted" {
				<-hang
			}
			return nil
		}
		s, err := setup.tryOpen()
		must.NoError(t, err)
		setup.format.virtual = 40 * GiB
		var calls []<-chan error
		for i, size := range []int64{40 * GiB, 40 * GiB, 20 * GiB} {
			src := setup.web.file(fmt.Sprint("/", i), content(fmt.Sprint(i), MiB))
			calls = append(calls, inBackground(func() error { return s.Image(t.Context(), request(fmt.Sprint("vm", i), src, size)) }))
			synctest.Wait()
		}
		must.ErrorContains(t, answers(t, time.Minute, s.Close), "do not return")
		for _, call := range calls {
			must.ErrorIs(t, answers(t, time.Minute, func() error { return <-call }), errClosed)
		}
		close(hang)
		synctest.Wait()
		must.NoError(t, s.Close())
	})
}
