// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// slowStore makes the store of a bus one that takes long to open: a stream in
// it is read from a pipe, which gives nothing until release is called.
func slowStore(t *testing.T, storeDir string) (release func()) {
	t.Helper()
	dir := streamDir(storeDir, "SLOW")
	must.NoError(t, os.MkdirAll(dir, 0o700))
	pipe := filepath.Join(dir, "meta.inf")
	must.NoError(t, unix.Mkfifo(pipe, 0o600))
	released := false
	release = func() {
		if released {
			return
		}
		released = true
		// Without a reader the open fails: there is nothing to release.
		f, err := os.OpenFile(pipe, os.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			_ = f.Close()
		}
	}
	t.Cleanup(release)
	return release
}

func waitState(t *testing.T, s *Server, state string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st, err := s.Status()
		must.NoError(t, err)
		if st.State == state {
			return
		}
		must.True(t, time.Now().Before(deadline), must.Sprintf("%s: %s", st.State, st.Error))
	}
}

// A bus that needs long for its store does not hold up the server, says what
// it does, and takes what changed meanwhile.
func TestBus_SlowStart(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	release := slowStore(t, c.StoreDir)

	s := startServer(t, c, newTestAuthz().authorize)
	st, err := s.Status()
	must.NoError(t, err)
	must.Eq(t, structs.BusStateStarting, st.State)
	must.StrContains(t, st.Error, "still starting")
	must.ErrorIs(t, s.NotReady(), ErrStarting)
	_, err = s.Connect()
	must.ErrorIs(t, err, ErrStarting)

	// A client is turned away at once and can go to the next server.
	conn, err := net.Dial("tcp", net.JoinHostPort(c.BindAddr, strconv.Itoa(c.Port)))
	must.NoError(t, err)
	must.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	must.Error(t, err)
	must.False(t, errors.Is(err, os.ErrDeadlineExceeded))
	must.NoError(t, conn.Close())

	// A second server joins while the first one still opens its store.
	begin := time.Now()
	must.NoError(t, s.SetRoutes(unreachable))
	must.Less(t, time.Second, time.Since(begin))
	must.True(t, s.Clustered())

	release()
	waitState(t, s, structs.BusStateRunning)
	st, err = s.Status()
	must.NoError(t, err)
	must.True(t, st.Clustered)
	must.Len(t, 1, asideStores(t, s))
	must.Len(t, 2, s.opts.Routes)
	_, line := dialSilent(t, s)
	must.StrHasPrefix(t, "INFO ", line)
}

// A bus that is stopped while it opens its store stops once that is done, and
// the server does not wait for it.
func TestBus_StoppedDuringStart(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	release := slowStore(t, c.StoreDir)
	s := startServer(t, c, newTestAuthz().authorize)

	begin := time.Now()
	s.Shutdown()
	must.Less(t, 2*stopTimeout, time.Since(begin))

	release()
	select {
	case <-s.launching:
	case <-time.After(30 * time.Second):
		t.Fatal("the start did not end")
	}
	// The ports and the store are free again.
	must.NoError(t, os.RemoveAll(streamDir(c.StoreDir, "SLOW")))
	s = startServer(t, c, newTestAuthz().authorize)
	must.True(t, s.JetStreamReady())
}
