// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/bacanoo-io/norca/rigger/source"
)

// silentListener accepts connections and says nothing on them, as a host
// that hangs in the handshake of ssh. It returns its address.
func silentListener(t *testing.T) string {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu    sync.Mutex
		conns []net.Conn
	)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			mu.Lock()

			conns = append(conns, conn)

			mu.Unlock()
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()

		mu.Lock()
		defer mu.Unlock()

		for _, c := range conns {
			_ = c.Close()
		}
	})

	return ln.Addr().String()
}

// knownHost is a line of known_hosts for addr, of a key of its own.
func knownHost(t *testing.T, addr string) []byte {
	t.Helper()

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	key, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}

	return []byte(knownhosts.Line([]string{knownhosts.Normalize(addr)}, key) + "\n")
}

// A fetch over ssh ends with its context (design 12.4), also in the
// handshake of a host that says nothing, and a second caller of the same
// repository waits for it no longer than its own context.
func TestFetcher_HangingSSH(t *testing.T) {
	t.Parallel()

	addr := silentListener(t)
	key := sshKey(t)
	hosts := knownHost(t, addr)

	f := New(t.TempDir())
	f.SetCredentials(func(context.Context, string) (*Credentials, error) {
		return &Credentials{SSHKey: key, KnownHosts: hosts}, nil
	})

	req := source.Request{Kind: source.KindGit, Repository: "ssh://git@" + addr + "/org/repo.git"}

	var wg sync.WaitGroup

	for i := range 2 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), time.Duration(300+200*i)*time.Millisecond)
			defer cancel()

			start := time.Now()

			if _, err := f.Versions(ctx, req); err == nil {
				t.Errorf("caller %d: Versions() of a host that says nothing = nil", i)
			}

			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("caller %d: Versions() returned %s after it started, its context ended after %dms", i, took, 300+200*i)
			}
		})
	}

	wg.Wait()
}

// The core reads no credential of the environment (design 12.4): an ssh
// repository without credentials of the host is refused before it is
// dialled, not read with the ssh agent of the process, as go-git does with
// no authentication. The program gives the agent as its credentials.
func TestFetcher_SSHWithoutCredentials(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer ln.Close() //nolint:errcheck // a test listener

	var dialled sync.WaitGroup

	accepted := make(chan struct{}, 4)

	dialled.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			accepted <- struct{}{}

			_ = conn.Close()
		}
	})

	req := source.Request{Kind: source.KindGit, Repository: "ssh://git@" + ln.Addr().String() + "/org/repo.git"}

	for name, creds := range map[string]CredentialsFunc{
		"no credentials function": nil,
		"no credentials":          func(context.Context, string) (*Credentials, error) { return nil, nil },
		"neither key nor agent":   func(context.Context, string) (*Credentials, error) { return &Credentials{SSHUser: "git"}, nil },
	} {
		f := New(t.TempDir())
		if creds != nil {
			f.SetCredentials(creds)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)

		if _, err := f.Versions(ctx, req); !errors.Is(err, errNoSSHCredentials) {
			t.Errorf("%s: Versions() = %v, want errNoSSHCredentials", name, err)
		}

		cancel()
	}

	_ = ln.Close()

	dialled.Wait()

	if len(accepted) > 0 {
		t.Errorf("the repository was dialled %d times without credentials", len(accepted))
	}
}

// A server is not the machine of a user: its host ignores ~/.ssh/config,
// which go-git reads for the host and the port of every ssh address.
//
//nolint:paralleltest // it sets a variable of go-git for the process
func TestIgnoreSSHConfig(t *testing.T) {
	saved := gitssh.DefaultSSHConfig

	t.Cleanup(func() { gitssh.DefaultSSHConfig = saved })

	IgnoreSSHConfig()

	if gitssh.DefaultSSHConfig != nil {
		t.Errorf("DefaultSSHConfig = %v, want none", gitssh.DefaultSSHConfig)
	}
}
