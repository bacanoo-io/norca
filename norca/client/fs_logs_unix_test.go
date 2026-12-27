// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package client

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	sframer "github.com/bacanoo-io/norca/norca/client/lib/streamframer"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
)

// listCounter counts the listings of the log directory.
type listCounter struct {
	*allocdir.AllocDir
	count atomic.Int64
}

func (c *listCounter) List(path string) ([]*cstructs.AllocFileInfo, error) {
	c.count.Add(1)
	return c.AllocDir.List(path)
}

// logStream is a stream of the logs web.stdout.* of an allocation.
type logStream struct {
	t      *testing.T
	dir    string // of the logs
	fs     *listCounter
	frames chan *sframer.StreamFrame
	done   chan error
	stop   context.CancelFunc
	got    strings.Builder
}

func newLogStream(t *testing.T) *logStream {
	ad := tempAllocDir(t)
	must.NoError(t, ad.Build())
	t.Cleanup(func() { _ = ad.Destroy() })
	return &logStream{t: t, dir: filepath.Join(ad.SharedDir, allocdir.LogDirName), fs: &listCounter{AllocDir: ad}}
}

func (s *logStream) path(index int) string {
	return filepath.Join(s.dir, fmt.Sprintf("web.stdout.%d", index))
}

func (s *logStream) write(index int, data string) {
	f, err := os.OpenFile(s.path(index), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	must.NoError(s.t, err)
	_, err = f.WriteString(data)
	must.NoError(s.t, err)
	must.NoError(s.t, f.Close())
}

func (s *logStream) start(follow bool) {
	ctx, cancel := context.WithCancel(context.Background())
	s.t.Cleanup(cancel)
	s.stop = cancel
	s.frames, s.done = make(chan *sframer.StreamFrame, 4), make(chan error, 1)
	go func() {
		s.done <- (&FileSystem{}).logsImpl(ctx, follow, true, 0, OriginStart, "web", "stdout", s.fs, s.frames)
	}()
}

// read takes frames for d, or until want came.
func (s *logStream) read(d time.Duration, want string) {
	timeout := time.After(d)
	for want == "" || s.got.String() != want {
		select {
		case frame, ok := <-s.frames:
			if !ok {
				return
			}
			s.got.Write(frame.Data)
		case <-timeout:
			return
		}
	}
}

// ends stops the stream and checks that nothing of it is left.
func (s *logStream) ends() {
	s.t.Helper()
	s.stop()
	select {
	case err := <-s.done:
		must.NoError(s.t, err)
	case <-time.After(10 * time.Second):
		s.t.Fatal("the stream did not end")
	}
	requireNoStreamGoroutines(s.t)
}

// The tasks write in the directory of the logs too, so the entry with the next index may be
// one that can't be read. The follow waits for a later file then: it takes neither the
// processor nor a growing number of goroutines, and repeats nothing.
//
// It counts the goroutines of the whole process, so it is not parallel.
func TestFS_logsImpl_NextLogUnreadable(t *testing.T) {
	long := time.Duration(testutil.TestMultiplier()) * 10 * time.Second
	for _, tc := range []struct {
		name string
		make func(path string) error
	}{
		{name: "link to nowhere", make: func(path string) error { return os.Symlink("nowhere", path) }},
		{name: "directory", make: func(path string) error { return os.Mkdir(path, 0o700) }},
		{name: "link that is removed", make: func(path string) error {
			time.AfterFunc(700*time.Millisecond, func() { _ = os.Remove(path) })
			return os.Symlink("nowhere", path)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLogStream(t)
			s.write(0, "abc")
			must.NoError(t, tc.make(s.path(1)))
			before := runtime.NumGoroutine()
			s.start(true)
			const watched = 2 * time.Second
			s.read(watched, "")
			must.Eq(t, "abc", s.got.String())
			// a listing of the stream and one of the wait for the next file in each interval
			must.LessEq(t, 2*int64(watched/nextLogCheckRate)+10, s.fs.count.Load())
			must.LessEq(t, before+20, runtime.NumGoroutine())

			s.write(2, "def")
			s.read(long, "abcdef")
			must.Eq(t, "abcdef", s.got.String())
			s.ends()
		})
	}

	t.Run("without follow", func(t *testing.T) {
		s := newLogStream(t)
		s.write(0, "abc")
		must.NoError(t, os.Symlink("nowhere", s.path(1)))
		s.start(false)
		s.read(long, "abc")
		select {
		case err := <-s.done:
			must.NoError(t, err)
		case <-time.After(long):
			t.Fatal("the logs have no end")
		}
		must.Eq(t, "abc", s.got.String())
		requireNoStreamGoroutines(t)
	})
}

// The follow of logs that are rotated gets each byte once.
func TestFS_logsImpl_FollowRotation(t *testing.T) {
	s := newLogStream(t)
	s.write(0, "")
	s.start(true)
	var want strings.Builder
	written := make(chan struct{})
	go func() {
		defer close(written)
		for i := range 120 {
			line := fmt.Sprintf("line %d\n", i)
			want.WriteString(line)
			s.write(i/10, line)
			time.Sleep(10 * time.Millisecond)
		}
	}()
	s.read(3*time.Second, "")
	<-written
	s.read(time.Duration(testutil.TestMultiplier())*10*time.Second, want.String())
	must.Eq(t, want.String(), s.got.String())
	s.ends()
}
