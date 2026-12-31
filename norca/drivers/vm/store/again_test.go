// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A task whose image can never work does not load it again and again. All that can
// pass has no mark, and the task tries it again.
func TestImage_ErrorsThatLast(t *testing.T) {
	parallel(t)
	image, other := content("debian", 3*MiB), content("other", 3*MiB)
	refused := structs.NewRecoverableError(errors.New("refused"), false)
	for _, tc := range []struct {
		name  string
		serve http.HandlerFunc // nil: the image
		setup func(*setup)
		ask   func(*ImageRequest)
		src   func(*structs.VMImageSource)
		text  string
		lasts bool
	}{
		{name: "another file", serve: func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Length", fmt.Sprint(len(other)))
			_, _ = rw.Write(other)
		}, text: "the server has another file", lasts: true},
		{name: "another file without a length", serve: withoutLength(other), text: "the server has another file", lasts: true},
		{name: "root_size", ask: func(r *ImageRequest) { r.RootSize = MiB }, text: "root_size", lasts: true},
		{name: "no image", serve: func(rw http.ResponseWriter, _ *http.Request) {
			_, _ = rw.Write([]byte("<html>"))
		}, text: "not a qcow2 image", lasts: true, src: func(s *structs.VMImageSource) { s.Format = structs.VMImageFormatQCOW2 }},
		{name: "an image that cannot be used", setup: func(s *setup) {
			s.format.Fail("Inspect", fmt.Errorf("looking at it: %w", virt.ErrBadImage))
		}, text: "looking at it", lasts: true},
		{name: "larger than the cache", setup: func(s *setup) { s.cache.MaxSize = "2MiB" }, text: "max_size", lasts: true},
		{name: "larger than the cache, without a length", serve: withoutLength(image),
			setup: func(s *setup) { s.cache.MaxSize = "2MiB" }, text: "max_size", lasts: true},
		{name: "another image with this name", src: func(s *structs.VMImageSource) {
			s.Digest = digestOf(other)
		}, text: "another image with the name", lasts: true},
		{name: "a format that nobody knows", src: func(s *structs.VMImageSource) { s.Format = "vmdk" }, text: "not supported", lasts: true},
		{name: "not https", src: func(s *structs.VMImageSource) { s.URL = "http://images.example.com/a" }, text: "not https", lasts: true},
		{name: "no such pool", ask: func(r *ImageRequest) { r.Pool = "none" }, text: "no pool", lasts: true},
		{name: "refused by the servers", ask: func(r *ImageRequest) {
			r.Source = func(context.Context) (*structs.VMImageSource, error) { return nil, refused }
		}, text: "refused", lasts: true},

		{name: "cut off", serve: func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Length", fmt.Sprint(len(image)))
			_, _ = rw.Write(image[:2*MiB])
		}, text: "the server closed the connection"},
		{name: "cut off, and nobody can see it", serve: untilItCloses(image[:2*MiB]), text: "the server has another file"},
		{name: "cut off in the header", serve: untilItCloses(image[:10]), text: "not a qcow2 image", src: func(s *structs.VMImageSource) { s.Format = structs.VMImageFormatQCOW2 }},
		{name: "not there", serve: func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusNotFound) }, text: "404"},
		{name: "a server with a problem", serve: func(rw http.ResponseWriter, _ *http.Request) {
			rw.WriteHeader(http.StatusServiceUnavailable)
		}, text: "503"},
		{name: "no space", ask: func(r *ImageRequest) { r.RootSize = 2000 * GiB }, text: "no space"},
		{name: "qemu-img has a problem", setup: func(s *setup) {
			s.format.Fail("Inspect", errors.New("no memory"))
		}, text: "no memory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newSetup(t)
			if tc.setup != nil {
				tc.setup(setup)
			}
			s := setup.open(t)
			src := setup.web.file("/a", image)
			if tc.serve != nil {
				setup.web.handle("/a", tc.serve)
			}
			if tc.src != nil {
				tc.src(src)
			}
			r := request("vm", src, GiB)
			r.Digest = digestOf(image)
			if tc.ask != nil {
				tc.ask(r)
			}
			err := s.Image(t.Context(), r)
			must.ErrorContains(t, err, tc.text)
			mark, isMarked := errors.AsType[structs.Recoverable](err)
			must.Eq(t, tc.lasts, isMarked, must.Sprint(err))
			must.True(t, !isMarked || !mark.IsRecoverable())
		})
	}
}

// The image is in the cache, and too large for this VM.
func TestImage_CachedAndTooLarge(t *testing.T) {
	parallel(t)
	setup := newSetup(t)
	s := setup.open(t)
	src := setup.web.file("/a", content("a", 3*MiB))
	cacheImage(t, s, src)
	mark, isMarked := errors.AsType[structs.Recoverable](s.Image(t.Context(), request("vm", src, MiB)))
	must.True(t, isMarked)
	must.False(t, mark.IsRecoverable())
}

// untilItCloses answers as an old server: the end of the connection is that of the file.
func untilItCloses(part []byte) http.HandlerFunc {
	return func(rw http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(rw).Hijack()
		if err != nil {
			panic(err)
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.0 200 OK\r\n\r\n")
		_, _ = buf.Write(part)
		_ = buf.Flush()
	}
}

// A task ends after the load of its image and before its VM has a disk. Nobody calls
// Release for it.
func TestImage_HoldEndsWithoutADisk(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		setup.space.other.total = 10 * GiB
		s := setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		begin := time.Now()
		must.NoError(t, s.Image(t.Context(), request("killed", src, 8*GiB)))
		must.ErrorIs(t, s.Image(t.Context(), request("next", src, 8*GiB)), ErrNoSpace)

		// Each try begins the time anew, also one that fails.
		time.Sleep(9 * time.Minute)
		must.NoError(t, s.Image(t.Context(), request("killed", src, 8*GiB)))
		time.Sleep(9 * time.Minute)
		_, err := s.NewRootDisk(t.Context(), "killed", src.Digest, "", 11*GiB)
		must.ErrorIs(t, err, ErrNoSpace)
		time.Sleep(10*time.Minute - time.Second)
		synctest.Wait()
		must.ErrorIs(t, s.Image(t.Context(), request("next", src, 8*GiB)), ErrNoSpace)
		must.SliceEmpty(t, evictable(t, s))
		time.Sleep(time.Second)
		synctest.Wait()
		must.Eq(t, 28*time.Minute, time.Since(begin))
		must.MapEmpty(t, s.holds)
		must.MapEmpty(t, s.promises)
		must.Len(t, 1, evictable(t, s))
		must.NoError(t, s.Image(t.Context(), request("next", src, 8*GiB)))

		// The same without another call.
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		must.MapEmpty(t, s.holds)

		// It is only a hold: a VM that comes late gets its disk if there is space.
		_, err = s.NewRootDisk(t.Context(), "killed", src.Digest, "", 8*GiB)
		must.NoError(t, err)
	})
}

// The time does not run during a call, and not for a VM that has its disk.
func TestImage_HoldStaysForAVM(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		setup.space.other.total = 10 * GiB
		s := setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		release := setup.format.Hang("Convert")
		call := inBackground(func() error { return s.Image(t.Context(), request("vm", src, 8*GiB)) })
		time.Sleep(time.Hour)
		s.mu.Lock()
		must.MapLen(t, 1, s.promises)
		s.mu.Unlock()
		release()
		must.NoError(t, result(t, call))
		must.MapLen(t, 1, s.holds)

		release = setup.format.Hang("Clone")
		call = inBackground(func() error {
			_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "", 8*GiB)
			return err
		})
		time.Sleep(time.Hour)
		s.mu.Lock()
		must.MapLen(t, 1, s.holds)
		s.mu.Unlock()
		release()
		must.NoError(t, result(t, call))
		time.Sleep(time.Hour)
		synctest.Wait()
		must.MapLen(t, 1, s.holds)
		s.Release("vm")

		// Release ends the time too, and a new hold has its own.
		must.NoError(t, s.RemoveRootDisk("vm"))
		must.NoError(t, s.Image(t.Context(), request("vm", src, 8*GiB)))
		time.Sleep(9 * time.Minute)
		s.Release("vm")
		must.MapEmpty(t, s.timers)
		must.NoError(t, s.Image(t.Context(), request("vm", src, 8*GiB)))
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		must.MapLen(t, 1, s.holds)
	})
}

// endsWith is a file that seems to end when its load does.
type endsWith struct {
	text string
	end  func()
}

func (e *endsWith) Read(p []byte) (int, error) {
	e.end()
	return copy(p, e.text), io.EOF
}

// The server is too slow, and that is no fault of the image.
func TestDownload_EndsInTheHeader(t *testing.T) {
	parallel(t)
	s := newSetup(t).open(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	l := &load{src: structs.VMImageSource{Format: structs.VMImageFormatQCOW2}, whole: true, changed: make(chan struct{})}
	from := &endsWith{"QFI", func() { cancel(errSlow) }}
	err := s.receive(ctx, l, &booking{pool: s.cache}, from, -1, io.Discard, time.NewTimer(time.Hour))
	must.ErrorIs(t, err, errSlow)
}

// The image left the cache before the VM got its disk. Another load repairs it.
func TestRootDisk_WithoutAnImageIsTriedAgain(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		setup.cache.MaxSize = "1.5MiB"
		s := setup.open(t)
		a, b := setup.web.file("/a", content("a", MiB)), setup.web.file("/b", content("b", MiB))
		must.NoError(t, s.Image(t.Context(), request("vm", a, GiB)))
		time.Sleep(11 * time.Minute)
		must.NoError(t, s.Image(t.Context(), request("other", b, GiB)))
		_, err := s.NewRootDisk(t.Context(), "vm", a.Digest, "", GiB)
		must.ErrorContains(t, err, "not in the image cache")
		must.True(t, structs.IsRecoverable(err))
	})
}

// Who calls the store can ask if a pool is away. Then a later call can work.
func TestPool_AwayIsAnError(t *testing.T) {
	bubble(t, func(t *testing.T, setup *setup) {
		far := setup.second(t, "far")
		s := setup.open(t)
		src := setup.web.file("/a", content("a", MiB))
		cacheImage(t, s, src)
		_, err := s.NewRootDisk(t.Context(), "vm", src.Digest, "far", GiB)
		must.NoError(t, err)
		_, err = s.NewRootDisk(t.Context(), "vm", src.Digest, "far", GiB)
		must.False(t, errors.Is(err, ErrPoolAway))

		all := func() {
			t.Helper()
			_, err := s.NewRootDisk(t.Context(), "new", src.Digest, "far", GiB)
			must.ErrorIs(t, err, ErrPoolAway)
			r := request("new", src, GiB)
			r.Pool = "far"
			must.ErrorIs(t, s.Image(t.Context(), r), ErrPoolAway)
			must.ErrorIs(t, s.RemoveRootDisk("vm"), ErrPoolAway)
		}
		goOn := setup.files.stop(far) // silent
		defer goOn()
		all()
		goOn()
		synctest.Wait()
		replace(t, s.pools[1], t.TempDir()) // another directory
		all()
	})
}
