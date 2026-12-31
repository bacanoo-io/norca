// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/rigger/source"
)

// nameServer sets the way to the name server for a test. The test can't be
// parallel. In a bubble of synctest a server that never answers takes no time.
func nameServer(t *testing.T, dial func() (net.Conn, error)) {
	t.Helper()

	before, ready := net.DefaultResolver, false
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			if !ready {
				return nil, errors.New("no name server yet")
			}

			return dial()
		},
	}

	t.Cleanup(func() { net.DefaultResolver = before })

	// The first lookup of a process makes a channel in net, which must not
	// belong to a bubble.
	if _, err := net.DefaultResolver.LookupHost(t.Context(), "registry.example.com"); err == nil {
		t.Fatal("a name was found without a name server")
	}

	ready = true
}

// silent is a connection to a name server that takes a question and never
// answers. It waits a moment only: the number of the servers and of the names
// that net asks for is of the machine, and all of them must end before the
// time limit of the dial.
type silent struct{ net.Conn }

func (silent) Write(p []byte) (int, error) { return len(p), nil }

func (s silent) SetDeadline(time.Time) error {
	return s.Conn.SetDeadline(time.Now().Add(time.Millisecond))
}

func silentServer() (net.Conn, error) {
	client, _ := net.Pipe()

	return silent{client}, nil
}

// slowServer is a name server that can't be asked before the time limit of the
// dial.
func slowServer() (net.Conn, error) {
	time.Sleep(time.Minute)

	return silentServer()
}

// lockedLayer is a fetcher that has the module of a request in its cache.
func lockedLayer(t *testing.T, repository string) (*Fetcher, source.Request) {
	t.Helper()

	req := source.Request{
		Kind: source.KindOCI, Repository: repository, Version: testVersion,
		Commit: "sha256:" + strings.Repeat("b", 64), Path: testDir,
	}

	f := New(t.TempDir())
	dir := filepath.Join(f.OCIDir(repository, req.Commit), testDir)

	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "metadata.hcl"), []byte(emptyModule), 0o600); err != nil {
		t.Fatal(err)
	}

	return f, req
}

// checkLocked fetches a locked module: with the cache if cached is true, and
// with an error of the registry if not.
func checkLocked(t *testing.T, ctx context.Context, repository string, cached bool) { //nolint:revive // t is first, as in each helper
	t.Helper()

	f, req := lockedLayer(t, repository)

	if _, _, err := f.oci.Resolve(ctx, repository, testVersion); err == nil || unreachable(ctx, err) != cached {
		t.Errorf("Resolve() = %v, want an error that is no network: %v", err, cached)
	}

	if _, err := f.Fetch(ctx, req); (err == nil) != cached {
		t.Errorf("Fetch() = %v, want the module of the cache: %v", err, cached)
	}
}

// lookupsEnd is a time after which the last question to a name server has
// ended. The clock of a bubble stops with its test, so the test waits.
const lookupsEnd = 24 * time.Hour

const farRepository = "registry.example.com/org/module"

// A machine without a network often still has the address of a name server,
// which does not answer. A locked module comes from the cache there.
func TestFetcher_LockedWithoutNameServer(t *testing.T) { //nolint:paralleltest // it sets the resolver of the process
	nameServer(t, silentServer)

	synctest.Test(t, func(t *testing.T) {
		checkLocked(t, t.Context(), farRepository, true)
		time.Sleep(lookupsEnd)
	})
}

// The time limit of the dial itself is no missing network: something may be
// there that is only slow.
func TestFetcher_LockedSlowDial(t *testing.T) { //nolint:paralleltest // it sets the resolver of the process
	nameServer(t, slowServer)

	synctest.Test(t, func(t *testing.T) {
		checkLocked(t, t.Context(), farRepository, false)
		time.Sleep(lookupsEnd)
	})
}

// Who ends its own request does not get what the cache has.
func TestFetcher_LockedEndOfTheCaller(t *testing.T) { //nolint:paralleltest // it sets the resolver of the process
	nameServer(t, slowServer)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		checkLocked(t, ctx, farRepository, false)
		time.Sleep(lookupsEnd)
	})

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)

		checkLocked(t, ctx, farRepository, false)
		time.Sleep(lookupsEnd)
	})
}

func TestFetcher_LockedRefused(t *testing.T) {
	t.Parallel()

	checkLocked(t, t.Context(), "127.0.0.1:1/org/module", true)
}
