// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocwatcher

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
)

// relayRPC plays the servers for the Allocations.Snapshot streaming RPC: it
// records the requests and answers attempt n (from 1) with serve. gone is
// closed when the requesting side closes the stream.
type relayRPC struct {
	serve func(attempt int, enc *codec.Encoder, gone <-chan struct{})

	mu       sync.Mutex
	attempts int
	reqs     []cstructs.AllocSnapshotRequest
}

func (r *relayRPC) RPC(method string, _, _ any) error {
	return fmt.Errorf("unexpected RPC %s", method)
}

func (r *relayRPC) RemoteStreamingRpcHandler(method string) (structs.StreamingRpcHandler, error) {
	if method != cstructs.AllocSnapshotRPCMethod {
		return nil, fmt.Errorf("unexpected streaming RPC %s", method)
	}
	r.mu.Lock()
	r.attempts++
	attempt := r.attempts
	r.mu.Unlock()

	return func(conn io.ReadWriteCloser) {
		defer conn.Close()
		var req cstructs.AllocSnapshotRequest
		if err := codec.NewDecoder(conn, structs.MsgpackHandle).Decode(&req); err != nil {
			return
		}
		r.mu.Lock()
		r.reqs = append(r.reqs, req)
		r.mu.Unlock()

		// Nothing more comes from the requesting side: a read ends
		// when it closes the stream.
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			_, _ = io.Copy(io.Discard, conn)
		}()
		r.serve(attempt, codec.NewEncoder(conn, structs.MsgpackHandle), gone)
	}, nil
}

// serveAll answers every attempt with serve.
func serveAll(serve func(enc *codec.Encoder)) func(int, *codec.Encoder, <-chan struct{}) {
	return func(_ int, enc *codec.Encoder, _ <-chan struct{}) { serve(enc) }
}

func (r *relayRPC) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts
}

// snapshotBytes returns the tar stream of the entries.
func snapshotBytes(t *testing.T, entries ...snapshotEntry) []byte {
	t.Helper()
	b, err := io.ReadAll(buildSnapshot(t, entries...))
	must.NoError(t, err)
	return b
}

// sendFrames sends data in frames of a few bytes, and the last frame of a
// complete snapshot if end is set.
func sendFrames(enc *codec.Encoder, data []byte, end bool) {
	for len(data) > 0 {
		n := min(len(data), 100)
		if err := enc.Encode(&cstructs.AllocSnapshotFrame{Payload: data[:n]}); err != nil {
			return
		}
		data = data[n:]
	}
	if end {
		_ = enc.Encode(&cstructs.AllocSnapshotFrame{End: true})
	}
}

// newRelayPrevAlloc returns the watcher of a previous allocation on another
// node that has terminated (Wait set its node), for a new allocation with
// one task, web.
func newRelayPrevAlloc(t *testing.T, rpc RPCer) (*remotePrevAlloc, *allocdir.AllocDir) {
	t.Helper()
	logger := testlog.HCLogger(t)
	allocDir := t.TempDir()
	node := mock.Node()

	dest := allocdir.NewAllocDir(logger, allocDir, "new")
	must.NoError(t, dest.Build())

	return &remotePrevAlloc{
		logger:       logger,
		allocID:      "new",
		prevAllocID:  "prev",
		tasks:        []*structs.Task{{Name: "web"}},
		config:       &config.Config{Region: "global", AllocDir: allocDir, Node: node},
		migrate:      true,
		rpc:          rpc,
		nodeID:       "old-node",
		migrateToken: "the-token",
		retryWait:    time.Millisecond,
		idleTimeout:  5 * time.Second,
	}, dest
}

// The data of the previous allocation comes through the servers with the
// secret ID of this node and the migrate token, in frames, and lands in the
// new alloc dir.
func TestPrevAlloc_Migrate_Relay(t *testing.T) {
	ci.Parallel(t)

	data := snapshotBytes(t,
		dirEntry("alloc/data"),
		fileEntry("alloc/data/state.db", "the state"),
		dirEntry("web/local"),
		fileEntry("web/local/cache.txt", "the cache"),
	)
	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
	p, dest := newRelayPrevAlloc(t, rpc)

	must.NoError(t, p.Migrate(context.Background(), dest))

	got, err := os.ReadFile(filepath.Join(dest.AllocDir, "alloc", "data", "state.db"))
	must.NoError(t, err)
	must.Eq(t, "the state", string(got))
	got, err = os.ReadFile(filepath.Join(dest.AllocDir, "web", "local", "cache.txt"))
	must.NoError(t, err)
	must.Eq(t, "the cache", string(got))

	must.Eq(t, 1, rpc.calls())
	must.SliceLen(t, 1, rpc.reqs)
	req := rpc.reqs[0]
	must.Eq(t, "prev", req.AllocID)
	must.Eq(t, "the-token", req.MigrateToken)
	must.Eq(t, p.config.Node.SecretID, req.AuthToken)
	must.Eq(t, "global", req.Region)

	// The temporary alloc dir of the previous allocation is gone.
	must.DirNotExists(t, filepath.Join(p.config.AllocDir, "prev"))
}

// A client that ends in the middle of a migration, or after it and before the first task, makes
// the migration again after its start. What the first one left behind is in the way in both
// directories.
func TestPrevAlloc_Migrate_AfterInterruption(t *testing.T) {
	ci.Parallel(t)

	data := snapshotBytes(t,
		dirEntry("alloc/data"),
		fileEntry("alloc/data/state.db", "the state"),
		symlinkEntry("alloc/data/current", "state.db"),
		dirEntry("web/local"),
		fileEntry("web/local/cache.txt", "the cache"),
	)
	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("moved=%v", moved), func(t *testing.T) {
			p, dest := newRelayPrevAlloc(t, rpc)
			p.config.AllocDir = filepath.Dir(dest.AllocDir)

			// the first migration: its end, and what a client leaves that ends before that
			must.NoError(t, p.Migrate(context.Background(), dest))
			if !moved {
				left := allocdir.NewAllocDir(p.logger, p.config.AllocDir, "prev")
				must.NoError(t, left.Build())
				must.NoError(t, left.Move(dest, p.tasks))
			}

			must.NoError(t, p.Migrate(context.Background(), dest))
			got, err := os.ReadFile(filepath.Join(dest.AllocDir, "alloc", "data", "current"))
			must.NoError(t, err)
			must.Eq(t, "the state", string(got))
			got, err = os.ReadFile(filepath.Join(dest.AllocDir, "web", "local", "cache.txt"))
			must.NoError(t, err)
			must.Eq(t, "the cache", string(got))
			must.DirNotExists(t, filepath.Join(p.config.AllocDir, "prev"))
		})
	}
}

// A stream cut before the last frame (a server restarted) is retried from the
// start, even when the cut falls between two entries of the tar stream, where
// the tar stream alone looks complete.
func TestPrevAlloc_Migrate_RetriesInterruptedStream(t *testing.T) {
	ci.Parallel(t)

	first := snapshotBytes(t, dirEntry("alloc/data"), fileEntry("alloc/data/a.txt", "partial"))
	// Cut after the first two entries: no end-of-archive blocks.
	cut := first[:len(first)-2*512]
	full := snapshotBytes(t,
		dirEntry("alloc/data"),
		fileEntry("alloc/data/a.txt", "complete"),
		fileEntry("alloc/data/b.txt", "second"),
	)

	rpc := &relayRPC{serve: func(attempt int, enc *codec.Encoder, _ <-chan struct{}) {
		if attempt == 1 {
			sendFrames(enc, cut, false)
			return
		}
		sendFrames(enc, full, true)
	}}
	p, dest := newRelayPrevAlloc(t, rpc)

	must.NoError(t, p.Migrate(context.Background(), dest))
	must.Eq(t, 2, rpc.calls())

	got, err := os.ReadFile(filepath.Join(dest.AllocDir, "alloc", "data", "a.txt"))
	must.NoError(t, err)
	must.Eq(t, "complete", string(got))
	got, err = os.ReadFile(filepath.Join(dest.AllocDir, "alloc", "data", "b.txt"))
	must.NoError(t, err)
	must.Eq(t, "second", string(got))
}

// The retries are bounded: a stream that is cut every time fails the
// migration after migrateAttempts attempts.
func TestPrevAlloc_Migrate_RetriesBounded(t *testing.T) {
	ci.Parallel(t)

	data := snapshotBytes(t, dirEntry("alloc/data"), fileEntry("alloc/data/a.txt", "x"))
	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data[:512], false) })}
	p, dest := newRelayPrevAlloc(t, rpc)

	err := p.Migrate(context.Background(), dest)
	must.ErrorIs(t, err, errMigrateInterrupted)
	must.ErrorContains(t, err, fmt.Sprintf("gave up after %d attempts", migrateAttempts))
	must.Eq(t, migrateAttempts, rpc.calls())
	must.DirNotExists(t, filepath.Join(p.config.AllocDir, "prev"))
}

// A node that brings nothing for the idle timeout ends the attempt.
func TestPrevAlloc_Migrate_IdleStream(t *testing.T) {
	ci.Parallel(t)

	data := snapshotBytes(t, dirEntry("alloc/data"), fileEntry("alloc/data/a.txt", "x"))
	rpc := &relayRPC{serve: func(attempt int, enc *codec.Encoder, gone <-chan struct{}) {
		if attempt == 1 {
			// A node that hangs: nothing comes until the stream is
			// closed.
			<-gone
			return
		}
		sendFrames(enc, data, true)
	}}
	p, dest := newRelayPrevAlloc(t, rpc)
	p.idleTimeout = 200 * time.Millisecond

	must.NoError(t, p.Migrate(context.Background(), dest))
	must.Eq(t, 2, rpc.calls())
}

// The servers have no connection to the old node for a moment (it reconnects
// after a server restart): the migration asks again.
func TestPrevAlloc_Migrate_RetriesNoNodeConn(t *testing.T) {
	ci.Parallel(t)

	data := snapshotBytes(t, dirEntry("alloc/data"), fileEntry("alloc/data/a.txt", "x"))
	rpc := &relayRPC{serve: func(attempt int, enc *codec.Encoder, _ <-chan struct{}) {
		if attempt == 1 {
			_ = enc.Encode(&cstructs.StreamErrWrapper{
				Error: cstructs.NewRpcError(structs.ErrNoNodeConn, pointer.Of(int64(404))),
			})
			return
		}
		sendFrames(enc, data, true)
	}}
	p, dest := newRelayPrevAlloc(t, rpc)

	must.NoError(t, p.Migrate(context.Background(), dest))
	must.Eq(t, 2, rpc.calls())
}

// A refusal, an unknown allocation or node and a snapshot error of the old
// node end the migration at once, with the reason.
func TestPrevAlloc_Migrate_FinalErrors(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name  string
		serve func(enc *codec.Encoder)
		want  string
	}{
		{
			name: "permission denied",
			serve: func(enc *codec.Encoder) {
				_ = enc.Encode(&cstructs.StreamErrWrapper{
					Error: cstructs.NewRpcError(structs.ErrPermissionDenied, pointer.Of(int64(403))),
				})
			},
			want: structs.ErrPermissionDenied.Error(),
		},
		{
			name: "unknown node",
			serve: func(enc *codec.Encoder) {
				_ = enc.Encode(&cstructs.StreamErrWrapper{
					Error: cstructs.NewRpcError(fmt.Errorf("%w %s", structs.ErrUnknownNode, "old-node"), pointer.Of(int64(404))),
				})
			},
			want: "Unknown node old-node",
		},
		{
			name: "unknown allocation",
			serve: func(enc *codec.Encoder) {
				_ = enc.Encode(&cstructs.StreamErrWrapper{
					Error: cstructs.NewRpcError(structs.NewErrUnknownAllocation("prev"), pointer.Of(int64(404))),
				})
			},
			want: "Unknown allocation",
		},
		{
			name: "snapshot failed on the old node",
			serve: func(enc *codec.Encoder) {
				var buf bytes.Buffer
				tw := tar.NewWriter(&buf)
				msg := []byte("Error snapshotting: disk on fire")
				_ = tw.WriteHeader(&tar.Header{
					Name: allocdir.SnapshotErrorFilename("prev"), Mode: 0o666,
					Size: int64(len(msg)), Typeflag: tar.TypeReg,
				})
				_, _ = tw.Write(msg)
				_ = tw.Close()
				sendFrames(enc, buf.Bytes(), false)
				_ = enc.Encode(&cstructs.AllocSnapshotFrame{
					Error: cstructs.NewRpcError(errors.New("disk on fire"), pointer.Of(int64(500))),
				})
			},
			want: "disk on fire",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpc := &relayRPC{serve: serveAll(tc.serve)}
			p, dest := newRelayPrevAlloc(t, rpc)

			err := p.Migrate(context.Background(), dest)
			must.ErrorContains(t, err, tc.want)
			must.Eq(t, 1, rpc.calls())
		})
	}
}

// A snapshot that comes through the relay goes through the same checks as
// any: an entry that leaves the alloc dir, by its name or through a symlink,
// fails the migration, nothing is written outside, and it is not retried.
func TestPrevAlloc_Migrate_RejectsEscapes(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		symlink bool
		entries func(outside string) []snapshotEntry
	}{
		{
			name: "parent dir",
			entries: func(string) []snapshotEntry {
				return []snapshotEntry{fileEntry("alloc/data/../../../escape.txt", "x")}
			},
		},
		{
			name:    "file through an absolute symlink",
			symlink: true,
			entries: func(outside string) []snapshotEntry {
				return []snapshotEntry{
					symlinkEntry("alloc/data/evil", outside),
					fileEntry("alloc/data/evil/escape.txt", "x"),
				}
			},
		},
		{
			name:    "file through a relative symlink",
			symlink: true,
			entries: func(string) []snapshotEntry {
				return []snapshotEntry{
					symlinkEntry("alloc/data/up", "../../.."),
					fileEntry("alloc/data/up/escape.txt", "x"),
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.symlink && runtime.GOOS == "windows" {
				t.Skip("symlinks need a privilege on Windows")
			}
			outside := t.TempDir()
			entries := append([]snapshotEntry{dirEntry("alloc/data")}, tc.entries(outside)...)
			data := snapshotBytes(t, entries...)
			rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
			p, dest := newRelayPrevAlloc(t, rpc)

			must.Error(t, p.Migrate(context.Background(), dest))
			must.Eq(t, 1, rpc.calls())

			must.FileNotExists(t, filepath.Join(outside, "escape.txt"))
			must.FileNotExists(t, filepath.Join(p.config.AllocDir, "escape.txt"))
			must.FileNotExists(t, filepath.Join(filepath.Dir(p.config.AllocDir), "escape.txt"))
		})
	}
}

// A previous allocation that was garbage collected before it could be asked
// fails the migration with the reason, instead of passing it in silence.
func TestPrevAlloc_Migrate_GarbageCollected(t *testing.T) {
	ci.Parallel(t)

	rpc := &relayRPC{serve: serveAll(func(*codec.Encoder) {})}
	p, dest := newRelayPrevAlloc(t, rpc)
	p.nodeID = ""

	err := p.Migrate(context.Background(), dest)
	must.ErrorContains(t, err, "garbage collected")
	must.Eq(t, 0, rpc.calls())
}

// A cancelled migration ends with the error of the context, at once.
func TestPrevAlloc_Migrate_Cancelled(t *testing.T) {
	ci.Parallel(t)

	rpc := &relayRPC{serve: func(_ int, _ *codec.Encoder, gone <-chan struct{}) { <-gone }}
	p, dest := newRelayPrevAlloc(t, rpc)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	err := p.Migrate(ctx, dest)
	must.ErrorIs(t, err, context.Canceled)
	must.Eq(t, 1, rpc.calls())
}

// The migrate metrics count the bytes and the duration of a migration, and
// a failed one; they are labelled with the new allocation and the path.
func TestPrevAlloc_Migrate_Metrics(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := metrics.NewInmemSink(time.Minute, time.Hour)
	cfg := metrics.DefaultConfig("test")
	cfg.EnableHostname = false
	cfg.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(cfg, sink)
	must.NoError(t, err)
	t.Cleanup(func() { _, _ = metrics.NewGlobal(cfg, &metrics.BlackholeSink{}) })

	labels := []metrics.Label{
		{Name: "alloc_id", Value: "new"},
		{Name: "namespace", Value: "default"},
		{Name: "job", Value: "shop"},
		{Name: "task_group", Value: "db"},
	}
	suffix := ";alloc_id=new;namespace=default;job=shop;task_group=db;path=relay"

	data := snapshotBytes(t, dirEntry("alloc/data"), fileEntry("alloc/data/a.txt", "x"))
	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, data, true) })}
	p, dest := newRelayPrevAlloc(t, rpc)
	p.metricLabels = labels
	must.NoError(t, p.Migrate(context.Background(), dest))

	refused := &relayRPC{serve: serveAll(func(enc *codec.Encoder) {
		_ = enc.Encode(&cstructs.StreamErrWrapper{
			Error: cstructs.NewRpcError(structs.ErrPermissionDenied, pointer.Of(int64(403))),
		})
	})}
	p2, dest2 := newRelayPrevAlloc(t, refused)
	p2.metricLabels = labels
	must.Error(t, p2.Migrate(context.Background(), dest2))

	var bytesSum float64
	var durations, failed int
	for _, in := range sink.Data() {
		if c, ok := in.Counters["test.client.allocs.migrate.bytes"+suffix]; ok {
			bytesSum += c.Sum
		}
		if c, ok := in.Counters["test.client.allocs.migrate.failed"+suffix]; ok {
			failed += c.Count
		}
		if s, ok := in.Samples["test.client.allocs.migrate.duration"+suffix]; ok {
			durations += s.Count
		}
	}
	must.Eq(t, float64(len(data)), bytesSum)
	must.Eq(t, 1, durations)
	must.Eq(t, 1, failed)
}
