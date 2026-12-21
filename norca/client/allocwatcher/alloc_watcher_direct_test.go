// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocwatcher

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	nconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

const (
	directTestdata   = "../../helper/tlsutil/testdata/"
	directCAFile     = directTestdata + "norca-agent-ca.pem"
	directClientCert = directTestdata + "global-client-norca.pem"
	directClientKey  = directTestdata + "global-client-norca-key.pem"
	directServerCert = directTestdata + "global-server-norca.pem"
	directServerKey  = directTestdata + "global-server-norca-key.pem"
)

// directTestTLS is the agent TLS of a client of the region global.
func directTestTLS() *nconfig.TLSConfig {
	return &nconfig.TLSConfig{
		EnableHTTP:           true,
		EnableRPC:            true,
		VerifyServerHostname: true,
		CAFile:               directCAFile,
		CertFile:             directClientCert,
		KeyFile:              directClientKey,
	}
}

// directServer plays the listener of the direct path on the node of the
// previous allocation, with the wire format of the client package's listener:
// TLS with the protocol AllocDirectSnapshotALPN and a required client
// certificate of the CA, one AllocDirectSnapshotRequest, then
// AllocSnapshotFrames. It answers attempt n (from 1) with serve.
type directServer struct {
	addr  string
	serve func(attempt int, enc *codec.Encoder)

	// drop is the count of the next connections that the server closes at
	// once, before the TLS handshake, as the listener does over its
	// connection caps; accepted counts every connection.
	drop     atomic.Int64
	accepted atomic.Int64

	mu       sync.Mutex
	attempts int
	reqs     []cstructs.AllocDirectSnapshotRequest
	peers    []string
}

// newDirectServer starts a directServer that presents the certificate in
// certFile.
func newDirectServer(t *testing.T, certFile, keyFile string, serve func(attempt int, enc *codec.Encoder)) *directServer {
	t.Helper()
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	must.NoError(t, err)
	caPEM, err := os.ReadFile(directCAFile)
	must.NoError(t, err)
	pool := x509.NewCertPool()
	must.True(t, pool.AppendCertsFromPEM(caPEM))

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		NextProtos:   []string{cstructs.AllocDirectSnapshotALPN},
		MinVersion:   tls.VersionTLS12,
	})
	must.NoError(t, err)

	s := &directServer{addr: ln.Addr().String(), serve: serve}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepted.Add(1)
			if s.drop.Add(-1) >= 0 {
				conn.Close()
				continue
			}
			wg.Go(func() { s.handle(conn) })
		}
	})
	return s
}

func (s *directServer) handle(conn net.Conn) {
	defer conn.Close()
	tc := conn.(*tls.Conn)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tc.Handshake(); err != nil {
		return
	}
	var req cstructs.AllocDirectSnapshotRequest
	if err := codec.NewDecoder(conn, structs.MsgpackHandle).Decode(&req); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})

	s.mu.Lock()
	s.attempts++
	attempt := s.attempts
	s.reqs = append(s.reqs, req)
	s.peers = append(s.peers, tc.ConnectionState().PeerCertificates[0].Subject.CommonName)
	s.mu.Unlock()

	s.serve(attempt, codec.NewEncoder(conn, structs.MsgpackHandle))
}

func (s *directServer) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

// tcpListener accepts TCP connections and hands each to handle; it returns
// its address and the count of the connections it accepted.
func tcpListener(t *testing.T, handle func(conn net.Conn)) (string, func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	var accepted atomic.Int64
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			wg.Go(func() { handle(conn) })
		}
	})
	return ln.Addr().String(), func() int { return int(accepted.Load()) }
}

// silentListener accepts TCP connections and never speaks TLS on them: a
// handshake waits until the dial timeout. The connections stay open until the
// test ends.
func silentListener(t *testing.T) string {
	t.Helper()
	done := make(chan struct{})
	addr, _ := tcpListener(t, func(conn net.Conn) {
		defer conn.Close()
		<-done
	})
	// Registered after tcpListener's cleanup, so it runs first.
	t.Cleanup(func() { close(done) })
	return addr
}

// refusedAddr returns an address whose port refuses connections.
func refusedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	addr := ln.Addr().String()
	must.NoError(t, ln.Close())
	return addr
}

// newDirectPrevAlloc returns the watcher of a previous allocation on another
// node in mode, whose servers named the direct path direct; the relay is
// rpc. This node is in dc1 and has the agent TLS of the region global.
func newDirectPrevAlloc(t *testing.T, rpc RPCer, mode string, direct *structs.DirectMigrate) (*remotePrevAlloc, *allocdir.AllocDir) {
	t.Helper()
	p, dest := newRelayPrevAlloc(t, rpc)
	p.config.TLSConfig = directTestTLS()
	p.mode = mode
	p.direct = direct
	return p, dest
}

// directData is the snapshot that the fakes send.
func directData(t *testing.T) []byte {
	t.Helper()
	return snapshotBytes(t,
		dirEntry("alloc/data"),
		fileEntry("alloc/data/state.db", "the state"),
		dirEntry("web/local"),
		fileEntry("web/local/cache.txt", "the cache"),
	)
}

// mustHaveDirectData checks that the snapshot of directData is in dest.
func mustHaveDirectData(t *testing.T, dest *allocdir.AllocDir) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dest.AllocDir, "alloc", "data", "state.db"))
	must.NoError(t, err)
	must.Eq(t, "the state", string(got))
	got, err = os.ReadFile(filepath.Join(dest.AllocDir, "web", "local", "cache.txt"))
	must.NoError(t, err)
	must.Eq(t, "the cache", string(got))
}

// The path table of the direct path: the mode of this node against where the
// old node is and what the servers named. Every cell says which side was
// asked and the path the migration reports.
func TestRemotePrevAlloc_PathTable(t *testing.T) {
	ci.Parallel(t)

	type where int
	const (
		sameDCWithAddress where = iota
		sameDCNoAddress
		otherDC
	)

	cases := []struct {
		name      string
		mode      string
		where     where
		wantPath  string
		wantErr   string // "" for a migration that succeeds
		wantDir   int    // requests the direct fake received
		wantRelay int    // requests the relay fake received
	}{
		{name: "auto same dc", mode: config.AllocMigrateAuto, where: sameDCWithAddress, wantPath: "direct", wantDir: 1},
		{name: "auto same dc no address", mode: config.AllocMigrateAuto, where: sameDCNoAddress, wantPath: "relay", wantRelay: 1},
		{name: "auto other dc", mode: config.AllocMigrateAuto, where: otherDC, wantPath: "relay", wantRelay: 1},
		{name: "direct same dc", mode: config.AllocMigrateDirect, where: sameDCWithAddress, wantPath: "direct", wantDir: 1},
		{
			name: "direct same dc no address", mode: config.AllocMigrateDirect, where: sameDCNoAddress,
			wantPath: "direct", wantErr: "direct mode, the previous node has no direct listener",
		},
		{
			name: "direct other dc", mode: config.AllocMigrateDirect, where: otherDC,
			wantPath: "direct", wantErr: "direct mode, the previous allocation is in datacenter dc2",
		},
		{name: "relay same dc", mode: config.AllocMigrateRelay, where: sameDCWithAddress, wantPath: "relay", wantRelay: 1},
		{name: "relay same dc no address", mode: config.AllocMigrateRelay, where: sameDCNoAddress, wantPath: "relay", wantRelay: 1},
		{name: "relay other dc", mode: config.AllocMigrateRelay, where: otherDC, wantPath: "relay", wantRelay: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := directData(t)
			srv := newDirectServer(t, directClientCert, directClientKey, func(_ int, enc *codec.Encoder) {
				sendFrames(enc, data, true)
			})
			rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}

			var direct *structs.DirectMigrate
			switch tc.where {
			case sameDCWithAddress:
				direct = &structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"}
			case sameDCNoAddress:
				direct = &structs.DirectMigrate{Datacenter: "dc1"}
			case otherDC:
				// The servers name no address for another datacenter;
				// one named anyway (a server bug) is not used.
				direct = &structs.DirectMigrate{Datacenter: "dc2", Address: srv.addr, Token: "the-direct-token"}
			}
			p, dest := newDirectPrevAlloc(t, rpc, tc.mode, direct)

			err := p.Migrate(context.Background(), dest)
			if tc.wantErr == "" {
				must.NoError(t, err)
				mustHaveDirectData(t, dest)
			} else {
				must.EqError(t, err, tc.wantErr)
			}
			must.Eq(t, tc.wantDir, srv.calls())
			must.Eq(t, tc.wantRelay, rpc.calls())
			must.Eq(t, tc.wantPath, p.lastPath())
			must.DirNotExists(t, filepath.Join(p.config.AllocDir, "prev"))
		})
	}
}

// The direct request carries the previous allocation, the migrate token and
// the direct token, over TLS with the agent certificate of this node.
func TestRemotePrevAlloc_DirectRequest(t *testing.T) {
	ci.Parallel(t)

	data := directData(t)
	srv := newDirectServer(t, directClientCert, directClientKey, func(_ int, enc *codec.Encoder) {
		sendFrames(enc, data, true)
	})
	p, dest := newDirectPrevAlloc(t, &relayRPC{}, config.AllocMigrateAuto,
		&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})
	log := captureMigratorLog(p)

	must.NoError(t, p.Migrate(context.Background(), dest))
	mustHaveDirectData(t, dest)
	mustLogMigrated(t, log, "direct", len(data))

	srv.mu.Lock()
	defer srv.mu.Unlock()
	must.Eq(t, []cstructs.AllocDirectSnapshotRequest{{
		AllocID: "prev", MigrateToken: "the-token", DirectToken: "the-direct-token",
	}}, srv.reqs)
	must.Eq(t, []string{"client.global.norca"}, srv.peers)
}

// The old node must present the certificate of a client of the region: one
// with the name of a server is refused in the handshake, and auto takes the
// relay.
func TestRemotePrevAlloc_DirectVerifiesPeer(t *testing.T) {
	ci.Parallel(t)

	data := directData(t)
	srv := newDirectServer(t, directServerCert, directServerKey, func(_ int, enc *codec.Encoder) {
		sendFrames(enc, data, true)
	})
	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateAuto,
		&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})

	must.NoError(t, p.Migrate(context.Background(), dest))
	mustHaveDirectData(t, dest)
	must.Eq(t, 0, srv.calls())
	must.Eq(t, 1, rpc.calls())
	must.Eq(t, "relay", p.lastPath())
}

// A port that accepts TCP but never answers TLS (packets of the handshake
// dropped): after the dial timeout, the same attempt takes the relay.
func TestRemotePrevAlloc_AutoFallsBackOnConnectTimeout(t *testing.T) {
	ci.Parallel(t)

	data := directData(t)
	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateAuto,
		&structs.DirectMigrate{Datacenter: "dc1", Address: silentListener(t), Token: "the-direct-token"})
	p.dialTimeout = 300 * time.Millisecond
	// A wait before another attempt longer than the test would show that
	// the relay came only with a second attempt.
	p.retryWait = time.Hour

	start := time.Now()
	must.NoError(t, p.Migrate(context.Background(), dest))
	elapsed := time.Since(start)

	mustHaveDirectData(t, dest)
	must.Eq(t, 1, rpc.calls())
	must.Eq(t, "relay", p.lastPath())
	must.GreaterEq(t, 300*time.Millisecond, elapsed)
	must.Less(t, 30*time.Second, elapsed)
}

// A refused port takes the relay at once, without the dial timeout.
func TestRemotePrevAlloc_AutoFallsBackOnRefused(t *testing.T) {
	ci.Parallel(t)

	data := directData(t)
	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateAuto,
		&structs.DirectMigrate{Datacenter: "dc1", Address: refusedAddr(t), Token: "the-direct-token"})
	p.dialTimeout = time.Minute
	p.retryWait = time.Hour
	log := captureMigratorLog(p)

	start := time.Now()
	must.NoError(t, p.Migrate(context.Background(), dest))
	elapsed := time.Since(start)

	mustHaveDirectData(t, dest)
	must.Eq(t, 1, rpc.calls())
	must.Eq(t, "relay", p.lastPath())
	must.Less(t, 10*time.Second, elapsed)
	mustLogMigrated(t, log, "relay", len(data))
}

// Once auto took the relay, a later attempt takes it again: a connection
// closed before the TLS handshake (the old listener drops one over its
// per-IP limit that way) is tried once, and the cut relay stream is retried
// on the relay.
func TestRemotePrevAlloc_AutoStaysOnRelay(t *testing.T) {
	ci.Parallel(t)

	data := directData(t)
	addr, accepted := tcpListener(t, func(conn net.Conn) { conn.Close() })
	rpc := &relayRPC{serve: func(attempt int, enc *codec.Encoder, _ <-chan struct{}) {
		if attempt == 1 {
			sendFrames(enc, data[:512], false)
			return
		}
		sendFrames(enc, data, true)
	}}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateAuto,
		&structs.DirectMigrate{Datacenter: "dc1", Address: addr, Token: "the-direct-token"})

	must.NoError(t, p.Migrate(context.Background(), dest))
	mustHaveDirectData(t, dest)
	must.Eq(t, 1, accepted())
	must.Eq(t, 2, rpc.calls())
	must.Eq(t, "relay", p.lastPath())
}

// In direct mode a connection that cannot be made is retried like a relay
// failure, never on the relay, and the migration fails after the attempts:
// a refused dial, and a TLS handshake that the old node refuses with an
// alert or whose certificate this node refuses, count against them. Only an
// old node that is busy (busyBudget) does not.
func TestRemotePrevAlloc_DirectModeRetriesUnreachable(t *testing.T) {
	ci.Parallel(t)

	certRefused := newDirectServer(t, directServerCert, directServerKey, func(int, *codec.Encoder) {})
	cases := []struct {
		name string
		addr string
	}{
		{name: "dial refused", addr: refusedAddr(t)},
		{name: "certificate of the old node refused", addr: certRefused.addr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpc := &relayRPC{serve: serveAll(func(*codec.Encoder) {})}
			p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateDirect,
				&structs.DirectMigrate{Datacenter: "dc1", Address: tc.addr, Token: "the-direct-token"})
			// A busy old node would be asked again for an hour.
			p.busyBudget = time.Hour

			err := p.Migrate(context.Background(), dest)
			must.ErrorIs(t, err, errMigrateDirectUnreachable)
			must.False(t, errors.Is(err, errMigrateDirectClosed), must.Sprint(err))
			must.ErrorContains(t, err, "gave up after 5 attempts")
			must.Eq(t, 0, rpc.calls())
			must.Eq(t, "direct", p.lastPath())
			must.DirNotExists(t, filepath.Join(p.config.AllocDir, "prev"))
		})
	}
	must.Eq(t, int64(migrateAttempts), certRefused.accepted.Load())
}

// In direct mode a busy old node does not use up the attempts: it answers
// 503 (its transfers stayed taken for the wait of its listener) or closes the
// connection in the TLS handshake (its connection caps). The migration asks
// again until the busy budget is spent, and keeps the data when the old node
// serves it. The attempts that fail otherwise still count, apart from the
// busy answers.
func TestRemotePrevAlloc_DirectBusyDoesNotUseAttempts(t *testing.T) {
	ci.Parallel(t)

	const busy = migrateAttempts + 2
	data := directData(t)

	t.Run("503", func(t *testing.T) {
		answer503 := serveCode(503)
		srv := newDirectServer(t, directClientCert, directClientKey, func(attempt int, enc *codec.Encoder) {
			switch {
			case attempt <= busy:
				answer503(attempt, enc)
			case attempt <= busy+migrateAttempts-1:
				// Cut streams count: one attempt is left after them.
				sendFrames(enc, data[:512], false)
			default:
				sendFrames(enc, data, true)
			}
		})
		rpc := &relayRPC{serve: serveAll(func(*codec.Encoder) {})}
		p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateDirect,
			&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})
		log := captureMigratorLog(p)

		must.NoError(t, p.Migrate(context.Background(), dest))
		mustHaveDirectData(t, dest)
		must.Eq(t, busy+migrateAttempts, srv.calls())
		must.Eq(t, 0, rpc.calls())
		must.Eq(t, "direct", p.lastPath())
		must.Eq(t, busy, strings.Count(log.String(), "[INFO]  alloc_migrator: the previous node is busy, asking again"))
	})

	t.Run("closed in the handshake", func(t *testing.T) {
		srv := newDirectServer(t, directClientCert, directClientKey, func(_ int, enc *codec.Encoder) {
			sendFrames(enc, data, true)
		})
		srv.drop.Store(busy)
		rpc := &relayRPC{serve: serveAll(func(*codec.Encoder) {})}
		p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateDirect,
			&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})

		must.NoError(t, p.Migrate(context.Background(), dest))
		mustHaveDirectData(t, dest)
		must.Eq(t, int64(busy+1), srv.accepted.Load())
		must.Eq(t, 1, srv.calls())
		must.Eq(t, 0, rpc.calls())
	})
}

// A busy old node that stays busy past the busy budget ends the migration as
// spent attempts do: not migrated, with the busy budget named in the error
// and the log.
func TestRemotePrevAlloc_DirectBusyBudgetSpent(t *testing.T) {
	ci.Parallel(t)

	srv := newDirectServer(t, directClientCert, directClientKey, serveCode(503))
	rpc := &relayRPC{serve: serveAll(func(*codec.Encoder) {})}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateDirect,
		&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})
	p.retryWait = 10 * time.Millisecond
	p.busyBudget = time.Second
	log := captureMigratorLog(p)

	start := time.Now()
	err := p.Migrate(context.Background(), dest)
	elapsed := time.Since(start)

	must.ErrorContains(t, err, "refused")
	must.ErrorContains(t, err, "busy budget of direct mode")
	must.GreaterEq(t, p.busyBudget, elapsed)
	must.Less(t, p.busyBudget+5*time.Second, elapsed)
	must.Greater(t, migrateAttempts, srv.calls())
	must.Eq(t, 0, rpc.calls())
	must.Eq(t, "direct", p.lastPath())
	must.DirNotExists(t, filepath.Join(p.config.AllocDir, "prev"))
	mustLogLine(t, log, "[WARN]", "the previous node stayed busy for the busy budget of direct mode, giving up")
}

// A migration that is cancelled while it asks a busy old node again ends at
// once: in the pause between two attempts, and while the listener holds the
// request.
func TestRemotePrevAlloc_DirectBusyCancelled(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		hold bool
	}{
		{name: "in the pause"},
		{name: "held by the listener", hold: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			srv := newDirectServer(t, directClientCert, directClientKey, func(attempt int, enc *codec.Encoder) {
				if tc.hold && attempt > 1 {
					// The listener holds the request; the frame comes
					// only when the test ends.
					<-release
					return
				}
				serveCode(503)(attempt, enc)
			})
			// Registered after the server's cleanup, so it runs first.
			t.Cleanup(func() { close(release) })
			p, dest := newDirectPrevAlloc(t, &relayRPC{}, config.AllocMigrateDirect,
				&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})
			p.retryWait = 200 * time.Millisecond
			p.idleTimeout = time.Hour
			p.busyBudget = time.Hour

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- p.Migrate(ctx, dest) }()

			must.Wait(t, wait.InitialSuccess(
				wait.BoolFunc(func() bool { return srv.calls() >= 2 }),
				wait.Timeout(10*time.Second),
				wait.Gap(10*time.Millisecond),
			))
			cancel()
			select {
			case err := <-errCh:
				must.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("the cancelled migration did not end")
			}
		})
	}
}

// A direct stream cut after some bytes is retried on the direct path, not on
// the relay, from a fresh temporary dir.
func TestRemotePrevAlloc_DirectCutRetriesDirect(t *testing.T) {
	ci.Parallel(t)

	big := strings.Repeat("0123456789abcdef", 4096) // 64 KiB
	data := snapshotBytes(t, dirEntry("alloc/data"), fileEntry("alloc/data/big.bin", big))

	var p *remotePrevAlloc
	var leftover atomic.Bool
	srv := newDirectServer(t, directClientCert, directClientKey, func(attempt int, enc *codec.Encoder) {
		if attempt == 1 {
			sendFrames(enc, data[:10*1024], false)
			return
		}
		// The partial file of the first attempt must be gone.
		if _, err := os.Stat(filepath.Join(p.config.AllocDir, "prev", "alloc", "data", "big.bin")); err == nil {
			leftover.Store(true)
		}
		sendFrames(enc, data, true)
	})
	rpc := &relayRPC{serve: serveAll(func(*codec.Encoder) {})}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateAuto,
		&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})

	must.NoError(t, p.Migrate(context.Background(), dest))
	got, err := os.ReadFile(filepath.Join(dest.AllocDir, "alloc", "data", "big.bin"))
	must.NoError(t, err)
	must.Eq(t, big, string(got))

	must.Eq(t, 2, srv.calls())
	must.Eq(t, 0, rpc.calls())
	must.False(t, leftover.Load())
	must.Eq(t, "direct", p.lastPath())
	must.DirNotExists(t, filepath.Join(p.config.AllocDir, "prev"))
}

// serveCode answers every direct request with an error frame of code.
func serveCode(code int64) func(int, *codec.Encoder) {
	return func(_ int, enc *codec.Encoder) {
		_ = enc.Encode(&cstructs.StreamErrWrapper{
			Error: cstructs.NewRpcError(errors.New("refused"), pointer.Of(code)),
		})
	}
}

// An old node that answers busy (its transfers are taken), forbidden (another
// node at a stale address) or not found makes auto take the relay for the
// same attempt and every later one: the relay stream cut on the first relay
// attempt is retried on the relay, and the old node is asked directly once.
func TestRemotePrevAlloc_AutoFallsBackOnAnswer(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		code   int64
		reason string
	}{
		{code: 503, reason: "busy (503)"},
		{code: 403, reason: "forbidden (403)"},
		{code: 404, reason: "not found (404)"},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("code %d", tc.code), func(t *testing.T) {
			data := directData(t)
			srv := newDirectServer(t, directClientCert, directClientKey, serveCode(tc.code))
			rpc := &relayRPC{serve: func(attempt int, enc *codec.Encoder, _ <-chan struct{}) {
				if attempt == 1 {
					sendFrames(enc, data[:512], false)
					return
				}
				sendFrames(enc, data, true)
			}}
			p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateAuto,
				&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})
			log := captureMigratorLog(p)

			must.NoError(t, p.Migrate(context.Background(), dest))
			mustHaveDirectData(t, dest)
			must.Eq(t, 1, srv.calls())
			must.Eq(t, 2, rpc.calls())
			must.Eq(t, "relay", p.lastPath())
			mustLogMigrated(t, log, "relay", len(data))
			mustLogLine(t, log, "[INFO]", "the previous node did not send the data directly, using the relay",
				fmt.Sprintf("reason=%q", tc.reason))
		})
	}
}

// The listener of the old node holds a request while its transfers are taken
// for about cstructs.AllocDirectSlotWait. The wait of this side for the first
// frame, migrateIdleTimeout, is at least twice as long, so that the answer
// after the wait, 503 or the first frame, still reaches it.
func TestRemotePrevAlloc_IdleTimeoutCoversListenerWait(t *testing.T) {
	ci.Parallel(t)
	must.Positive(t, cstructs.AllocDirectSlotWait)
	must.GreaterEq(t, 2*cstructs.AllocDirectSlotWait, migrateIdleTimeout)
}

// The listener of the old node holds a request while its transfers are taken,
// and answers busy (503) only when the wait ends without one. Auto still takes
// the relay on that late 503, for the same attempt; the idle timeout of this
// side, longer than the wait, does not end the attempt first. In direct mode
// the late 503 is retried directly.
func TestRemotePrevAlloc_BusyAfterWait(t *testing.T) {
	ci.Parallel(t)

	const listenerWait = time.Second
	cases := []struct {
		mode      string
		wantDir   int
		wantRelay int
		wantPath  string
	}{
		{mode: config.AllocMigrateAuto, wantDir: 1, wantRelay: 1, wantPath: "relay"},
		{mode: config.AllocMigrateDirect, wantDir: 2, wantRelay: 0, wantPath: "direct"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			data := directData(t)
			busy := serveCode(503)
			srv := newDirectServer(t, directClientCert, directClientKey, func(attempt int, enc *codec.Encoder) {
				if attempt == 1 {
					time.Sleep(listenerWait)
					busy(attempt, enc)
					return
				}
				sendFrames(enc, data, true)
			})
			rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
			p, dest := newDirectPrevAlloc(t, rpc, tc.mode,
				&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})
			p.idleTimeout = 10 * listenerWait
			p.retryWait = 10 * time.Millisecond
			log := captureMigratorLog(p)

			start := time.Now()
			must.NoError(t, p.Migrate(context.Background(), dest))
			must.GreaterEq(t, listenerWait, time.Since(start))

			mustHaveDirectData(t, dest)
			must.Eq(t, tc.wantDir, srv.calls())
			must.Eq(t, tc.wantRelay, rpc.calls())
			must.Eq(t, tc.wantPath, p.lastPath())
			if tc.mode == config.AllocMigrateAuto {
				mustLogLine(t, log, "[INFO]", "the previous node did not send the data directly, using the relay",
					`reason="busy (503)"`)
			}
		})
	}
}

// A bad request (400) is final in auto mode, as on the relay; in direct mode
// a forbidden (403) or not-found (404) answer is final too. One attempt, no
// relay.
func TestRemotePrevAlloc_DirectFinalErrors(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		mode string
		code int64
	}{
		{mode: config.AllocMigrateAuto, code: 400},
		{mode: config.AllocMigrateDirect, code: 400},
		{mode: config.AllocMigrateDirect, code: 403},
		{mode: config.AllocMigrateDirect, code: 404},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s code %d", tc.mode, tc.code), func(t *testing.T) {
			srv := newDirectServer(t, directClientCert, directClientKey, serveCode(tc.code))
			rpc := &relayRPC{serve: serveAll(func(*codec.Encoder) {})}
			p, dest := newDirectPrevAlloc(t, rpc, tc.mode,
				&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})

			err := p.Migrate(context.Background(), dest)
			must.ErrorContains(t, err, "refused")
			must.Eq(t, 1, srv.calls())
			must.Eq(t, 0, rpc.calls())
			must.Eq(t, "direct", p.lastPath())
		})
	}
}

// In direct mode an old node that answers busy (503) is asked again,
// directly, never on the relay.
func TestRemotePrevAlloc_DirectModeRetriesBusy(t *testing.T) {
	ci.Parallel(t)

	data := directData(t)
	busy := serveCode(503)
	srv := newDirectServer(t, directClientCert, directClientKey, func(attempt int, enc *codec.Encoder) {
		if attempt == 1 {
			busy(attempt, enc)
			return
		}
		sendFrames(enc, data, true)
	})
	rpc := &relayRPC{serve: serveAll(func(*codec.Encoder) {})}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateDirect,
		&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})

	must.NoError(t, p.Migrate(context.Background(), dest))
	mustHaveDirectData(t, dest)
	must.Eq(t, 2, srv.calls())
	must.Eq(t, 0, rpc.calls())
	must.Eq(t, "direct", p.lastPath())
}

// An old node that refuses the certificate of this node with TLS 1.3 does so
// only after this side finished the handshake: the connection closes before
// the first answer frame (closedSilent). Auto takes the relay for the same
// attempt.
func TestRemotePrevAlloc_AutoFallsBackOnClosedSilent(t *testing.T) {
	ci.Parallel(t)

	cert, err := tls.LoadX509KeyPair(directClientCert, directClientKey)
	must.NoError(t, err)
	caPEM, err := os.ReadFile(directCAFile)
	must.NoError(t, err)
	pool := x509.NewCertPool()
	must.True(t, pool.AppendCertsFromPEM(caPEM))
	serverConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		NextProtos:   []string{cstructs.AllocDirectSnapshotALPN},
		MinVersion:   tls.VersionTLS13,
		// The listener refuses a peer without the exact client name; this
		// one refuses every peer.
		VerifyConnection: func(tls.ConnectionState) error { return errors.New("not a client of the region") },
	}
	addr, accepted := tcpListener(t, func(conn net.Conn) {
		defer conn.Close()
		tc := tls.Server(conn, serverConf)
		_ = tc.SetDeadline(time.Now().Add(10 * time.Second))
		_ = tc.Handshake()
	})

	data := directData(t)
	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateAuto,
		&structs.DirectMigrate{Datacenter: "dc1", Address: addr, Token: "the-direct-token"})
	p.retryWait = time.Hour
	log := captureMigratorLog(p)

	must.NoError(t, p.Migrate(context.Background(), dest))
	mustHaveDirectData(t, dest)
	must.Eq(t, 1, accepted())
	must.Eq(t, 1, rpc.calls())
	must.Eq(t, "relay", p.lastPath())
	mustLogMigrated(t, log, "relay", len(data))
	mustLogLine(t, log, "[INFO]", "no direct connection to the previous node, using the relay",
		"closed before the answer")
}

// A node with tls.rpc off has no certificate for the direct path: auto takes
// the relay, and direct mode does not migrate.
func TestRemotePrevAlloc_NoLocalTLS(t *testing.T) {
	ci.Parallel(t)

	data := directData(t)
	srv := newDirectServer(t, directClientCert, directClientKey, func(_ int, enc *codec.Encoder) {
		sendFrames(enc, data, true)
	})
	direct := &structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"}

	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
	p, dest := newDirectPrevAlloc(t, rpc, config.AllocMigrateAuto, direct)
	p.config.TLSConfig = &nconfig.TLSConfig{}
	must.NoError(t, p.Migrate(context.Background(), dest))
	must.Eq(t, 1, rpc.calls())
	must.Eq(t, "relay", p.lastPath())

	p, dest = newDirectPrevAlloc(t, rpc, config.AllocMigrateDirect, direct)
	p.config.TLSConfig = &nconfig.TLSConfig{}
	must.EqError(t, p.Migrate(context.Background(), dest), "direct mode, tls.rpc is off on this node")
	must.Eq(t, 0, srv.calls())
}

// The migrate metrics name the path of the last attempt.
func TestRemotePrevAlloc_MetricsPathLabel(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := metrics.NewInmemSink(time.Minute, time.Hour)
	cfg := metrics.DefaultConfig("test")
	cfg.EnableHostname = false
	cfg.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(cfg, sink)
	must.NoError(t, err)
	t.Cleanup(func() { _, _ = metrics.NewGlobal(cfg, &metrics.BlackholeSink{}) })

	data := directData(t)
	srv := newDirectServer(t, directClientCert, directClientKey, func(_ int, enc *codec.Encoder) {
		sendFrames(enc, data, true)
	})
	p, dest := newDirectPrevAlloc(t, &relayRPC{}, config.AllocMigrateAuto,
		&structs.DirectMigrate{Datacenter: "dc1", Address: srv.addr, Token: "the-direct-token"})
	p.metricLabels = []metrics.Label{{Name: "alloc_id", Value: "new"}}
	must.NoError(t, p.Migrate(context.Background(), dest))

	p2, dest2 := newDirectPrevAlloc(t, &relayRPC{}, config.AllocMigrateDirect,
		&structs.DirectMigrate{Datacenter: "dc2"})
	p2.metricLabels = []metrics.Label{{Name: "alloc_id", Value: "new2"}}
	must.Error(t, p2.Migrate(context.Background(), dest2))

	var bytesSum float64
	var durations, failed int
	for _, in := range sink.Data() {
		if c, ok := in.Counters["test.client.allocs.migrate.bytes;alloc_id=new;path=direct"]; ok {
			bytesSum += c.Sum
		}
		if s, ok := in.Samples["test.client.allocs.migrate.duration;alloc_id=new;path=direct"]; ok {
			durations += s.Count
		}
		if c, ok := in.Counters["test.client.allocs.migrate.failed;alloc_id=new2;path=direct"]; ok {
			failed += c.Count
		}
	}
	must.Eq(t, float64(len(data)), bytesSum)
	must.Eq(t, 1, durations)
	must.Eq(t, 1, failed)
}

// lockedBuffer is a bytes.Buffer that a logger and the test can share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureMigratorLog gives p the logger of a migrator (migratorLogger) that
// writes into the returned buffer.
func captureMigratorLog(p *remotePrevAlloc) *lockedBuffer {
	out := &lockedBuffer{}
	base := hclog.New(&hclog.LoggerOptions{Level: hclog.Info, Output: out})
	p.logger = migratorLogger(base, p.allocID, p.prevAllocID)
	return out
}

// mustLogMigrated checks the Info line of a migration that brought size
// bytes on path, and that no token is in the log.
func mustLogMigrated(t *testing.T, log *lockedBuffer, path string, size int) {
	t.Helper()
	var line string
	for l := range strings.Lines(log.String()) {
		if strings.Contains(l, "migrated the data of the previous allocation") {
			must.Eq(t, "", line, must.Sprint("more than one line: ", log.String()))
			line = l
		}
	}
	must.StrContains(t, line, "[INFO]")
	for _, field := range []string{
		"alloc_id=new", "previous_alloc_id=prev", "path=" + path, fmt.Sprintf("bytes=%d", size),
	} {
		must.StrContains(t, line, field)
	}
	must.StrNotContains(t, log.String(), "the-token")
	must.StrNotContains(t, log.String(), "the-direct-token")
}

// mustLogLine checks that exactly one line of log holds msg, and that it is
// at level and holds every field.
func mustLogLine(t *testing.T, log *lockedBuffer, level, msg string, fields ...string) {
	t.Helper()
	var line string
	for l := range strings.Lines(log.String()) {
		if strings.Contains(l, msg) {
			must.Eq(t, "", line, must.Sprint("more than one line: ", log.String()))
			line = l
		}
	}
	must.StrContains(t, line, level, must.Sprint("no line ", msg, ": ", log.String()))
	for _, field := range fields {
		must.StrContains(t, line, field)
	}
}
