// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestChangedBefore(t *testing.T) {
	ci.Parallel(t)
	at := func(nsec int64) time.Time { return time.Unix(1_800_000_000, nsec) }
	for _, c := range []struct {
		name           string
		changed, start time.Time
		want           bool
	}{
		{"before", at(123_456_788), at(123_456_789), true},
		{"the same step", at(123_456_789), at(123_456_789), false},
		{"after", at(123_456_790), at(123_456_789), false},
		// The file system cuts to 100 ns: the change can be from 789.
		{"cut to 100 ns", at(123_456_700), at(123_456_789), false},
		{"cut to 100 ns, before", at(123_456_600), at(123_456_789), true},
		{"cut to a second", at(0), at(999_999_999), false},
		{"cut to a second, before", at(0), at(1_000_000_000), true},
		{"in the future", at(1_000_000_000), at(5), false},
	} {
		must.Eq(t, c.want, changedBefore(c.changed, c.start), must.Sprint(c.name))
	}
}

// The link is there when the file is opened, and gone when its names are counted.
func TestCheckUnchanged_LinkIsGone(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	hard := filepath.Join(l.secrets, "hard")
	must.NoError(t, os.Link(l.hostFile, hard))
	start := time.Now().Add(-time.Hour) // a clock that was read long ago
	f, err := os.Open(hard)
	must.NoError(t, err)
	defer f.Close()
	must.ErrorIs(t, checkUnchanged(f, hard, start), ErrWrongType)
	must.NoError(t, os.Remove(hard))
	must.ErrorIs(t, checkUnchanged(f, hard, start), errChanging)
}

func TestDir_ReadSingle_ChangesWhileItReads(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := OpenDir(l.base, l.secrets)
	must.NoError(t, err)
	defer d.Close()
	path, other := filepath.Join(l.secrets, "file"), filepath.Join(l.secrets, "other")

	for name, change := range map[string]func() error{
		"a link that comes and goes": func() error {
			if err := os.Link(path, other); err != nil {
				return err
			}
			return os.Remove(other)
		},
		"another file": func() error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.WriteFile(path, []byte("task"), 0o600)
		},
	} {
		must.NoError(t, os.WriteFile(path, []byte("task"), 0o600))
		calls, got := 0, ""
		must.NoError(t, d.ReadSingle("file", func(f *os.File) error {
			b, err := io.ReadAll(f)
			got = string(b)
			if calls++; calls == 1 && err == nil {
				err = change()
			}
			return err
		}), must.Sprint(name))
		must.Eq(t, 2, calls, must.Sprint(name)) // the first one did not count
		must.Eq(t, "task", got)
	}

	must.ErrorIs(t, d.ReadSingle("file", func(*os.File) error { return os.Link(path, other) }), ErrWrongType)
}

// A task brings a file of the host with a hard link and takes the link away, all the
// time. No round may take the file of the host for one of the task. There is no wait
// here for a file that changes, so there are many rounds.
func TestDir_ReadSingle_LinksComeAndGo(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := OpenDir(l.base, l.secrets)
	must.NoError(t, err)
	defer d.Close()
	path, away := filepath.Join(l.secrets, "file"), filepath.Join(l.logs, "file")

	var stop atomic.Bool
	var all sync.WaitGroup
	defer all.Wait()
	defer stop.Store(true)
	all.Go(func() {
		for round := 0; !stop.Load(); round++ {
			_ = os.Link(l.hostFile, path)
			if round%4 == 0 {
				// The time of the link is old now, and only that of its end is new.
				time.Sleep(12 * time.Millisecond)
			}
			if round%3 == 0 {
				_ = os.Rename(path, away)
				_ = os.Remove(away)
			} else {
				_ = os.Remove(path)
			}
			if round%16 == 0 {
				_ = os.WriteFile(path, []byte("task"), 0o600)
				time.Sleep(30 * time.Millisecond)
				_ = os.Remove(path)
			}
		}
	})
	var rounds, own, host atomic.Int64
	for range 3 {
		all.Go(func() {
			for !stop.Load() {
				var got []byte
				err := d.readSingle("file", func(f *os.File) (err error) {
					got, err = io.ReadAll(f)
					return err
				})
				rounds.Add(1)
				switch {
				case err != nil:
				case string(got) == "host":
					host.Add(1)
				case string(got) == "task":
					own.Add(1)
				}
			}
		})
	}
	time.Sleep(1500 * time.Millisecond)
	for wait := 0; own.Load() == 0 && wait < 2000; wait++ { // a slow machine
		time.Sleep(time.Millisecond)
	}
	stop.Store(true)
	all.Wait()
	t.Logf("%d rounds, %d times the file of the task", rounds.Load(), own.Load())
	must.Eq(t, 0, host.Load())
	must.Positive(t, own.Load())
}
