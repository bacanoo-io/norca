// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package fifo

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

func testFifo(t *testing.T) string {
	logs := filepath.Join(t.TempDir(), "id", "alloc", "logs")
	must.NoError(t, os.MkdirAll(logs, 0o755))
	path := filepath.Join(logs, "web")
	must.NoError(t, unix.Mkfifo(path, 0o600))
	return path
}

// openBoth opens a fifo for its reader and its writer.
func openBoth(t *testing.T, path string) (io.ReadCloser, io.WriteCloser) {
	type opened struct {
		r   io.ReadCloser
		err error
	}
	ch := make(chan opened, 1)
	go func() {
		r, err := OpenReader(path)
		ch <- opened{r, err}
	}()
	w, err := OpenWriter(path)
	must.NoError(t, err)
	got := <-ch
	must.NoError(t, got.err)
	t.Cleanup(func() { got.r.Close(); w.Close() })
	return got.r, w
}

// A writer does not notice that its reader is exchanged, and the next one gets
// what was written meanwhile.
func TestHoldReader(t *testing.T) {
	ci.Parallel(t)
	path := testFifo(t)
	r, w := openBoth(t, path)
	held, err := HoldReader(path)
	must.NoError(t, err)

	must.NoError(t, r.Close())
	_, err = w.Write([]byte("meanwhile"))
	must.NoError(t, err)

	r, err = OpenReader(path)
	must.NoError(t, err)
	defer r.Close()
	buf := make([]byte, 20)
	n, err := r.Read(buf)
	must.NoError(t, err)
	must.Eq(t, "meanwhile", string(buf[:n]))

	must.NoError(t, r.Close())
	must.NoError(t, held.Close())
	must.NoError(t, held.Close())
	_, err = w.Write([]byte("nobody"))
	must.ErrorIs(t, err, unix.EPIPE)
}

// A reader does not notice that its writer is exchanged.
func TestHoldWriter(t *testing.T) {
	ci.Parallel(t)
	path := testFifo(t)
	_, err := HoldWriter(path)
	must.ErrorIs(t, err, unix.ENXIO) // nobody reads

	r, w := openBoth(t, path)
	held, err := HoldWriter(path)
	must.NoError(t, err)
	must.NoError(t, w.Close())

	next, err := OpenWriter(path)
	must.NoError(t, err)
	_, err = next.Write([]byte("more"))
	must.NoError(t, err)
	must.NoError(t, next.Close())
	must.NoError(t, held.Close())
	all, err := io.ReadAll(r)
	must.NoError(t, err)
	must.Eq(t, "more", string(all))
}
