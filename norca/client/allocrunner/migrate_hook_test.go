// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/allocwatcher"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
)

// refusingRelayRPC plays the servers for a previous allocation on another
// node that has completed: the relay refuses its snapshot.
type refusingRelayRPC struct {
	prevID string
}

func (r refusingRelayRPC) RPC(method string, _ any, reply any) error {
	if method != "Alloc.GetAlloc" {
		return fmt.Errorf("unexpected RPC %s", method)
	}
	prev := mock.Alloc()
	prev.ID = r.prevID
	prev.NodeID = "old-node"
	prev.ClientStatus = structs.AllocClientStatusComplete
	resp := reply.(*structs.SingleAllocResponse)
	resp.Alloc = prev
	resp.Index = 1
	return nil
}

func (r refusingRelayRPC) RemoteStreamingRpcHandler(method string) (structs.StreamingRpcHandler, error) {
	if method != cstructs.AllocSnapshotRPCMethod {
		return nil, fmt.Errorf("unexpected streaming RPC %s", method)
	}
	return func(conn io.ReadWriteCloser) {
		defer conn.Close()
		var req cstructs.AllocSnapshotRequest
		if err := codec.NewDecoder(conn, structs.MsgpackHandle).Decode(&req); err != nil {
			return
		}
		_ = codec.NewEncoder(conn, structs.MsgpackHandle).Encode(&cstructs.StreamErrWrapper{
			Error: cstructs.NewRpcError(structs.ErrPermissionDenied, pointer.Of(int64(403))),
		})
	}, nil
}

// The event of a migration that failed names the path of its last attempt.
func TestMigrateHook_EventNamesPath(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		mode    string
		direct  *structs.DirectMigrate
		want    string
		wantEnd string
	}{
		{
			name:    "relay refused",
			mode:    config.AllocMigrateRelay,
			direct:  &structs.DirectMigrate{Datacenter: "dc1"},
			want:    structs.ErrPermissionDenied.Error(),
			wantEnd: " (path: relay)",
		},
		{
			name:    "direct mode, other datacenter",
			mode:    config.AllocMigrateDirect,
			direct:  &structs.DirectMigrate{Datacenter: "dc2"},
			want:    "direct mode, the previous allocation is in datacenter dc2",
			wantEnd: " (path: direct)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := testlog.HCLogger(t)
			alloc := mock.Alloc()
			alloc.PreviousAllocation = "prev-alloc"
			alloc.Job.TaskGroups[0].EphemeralDisk.Migrate = true

			_, migrator := allocwatcher.NewAllocWatcher(allocwatcher.Config{
				Alloc: alloc,
				RPC:   refusingRelayRPC{prevID: alloc.PreviousAllocation},
				Config: &config.Config{
					Region:       "global",
					AllocDir:     t.TempDir(),
					Node:         mock.Node(),
					AllocMigrate: &config.AllocMigrateConfig{Mode: tc.mode},
				},
				MigrateToken:  "the-token",
				DirectMigrate: tc.direct,
				Logger:        logger,
			})

			dir := allocdir.NewAllocDir(logger, t.TempDir(), alloc.ID)
			must.NoError(t, dir.Build())
			events := &fakeTaskEvents{}
			h := newDiskMigrationHook(context.Background(), logger, migrator, dir, events)
			must.NoError(t, h.Prerun())

			events.mu.Lock()
			defer events.mu.Unlock()
			must.SliceLen(t, 1, events.events)
			ev := events.events[0]
			must.Eq(t, structs.TaskPreviousDataNotMigrated, ev.Type)
			must.StrContains(t, ev.Message, tc.want)
			must.True(t, strings.HasSuffix(ev.Message, tc.wantEnd), must.Sprintf("message %q", ev.Message))
		})
	}
}

// blockingMigrator migrates until its context ends, or for a minute.
type blockingMigrator struct {
	started chan struct{}
	ended   chan error
}

func newBlockingMigrator() *blockingMigrator {
	return &blockingMigrator{started: make(chan struct{}), ended: make(chan error, 1)}
}

func (m *blockingMigrator) Wait(context.Context) error { return nil }
func (m *blockingMigrator) IsWaiting() bool            { return false }
func (m *blockingMigrator) IsMigrating() bool          { return false }

func (m *blockingMigrator) Migrate(ctx context.Context, _ *allocdir.AllocDir) error {
	close(m.started)
	select {
	case <-ctx.Done():
		m.ended <- ctx.Err()
		return ctx.Err()
	case <-time.After(time.Minute):
		m.ended <- nil
		return nil
	}
}

// A migration that waits (a busy old node may be asked again for many
// minutes) ends when its allocation is stopped or destroyed, or when the
// client shuts down: the runner does not wait for it. A stopped allocation
// and a shut-down runner do not mark their tasks failed for it.
func TestMigrateHook_RunnerEndsMigration(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		end  func(ar *allocRunner, alloc *structs.Allocation) <-chan struct{}
	}{
		{name: "stop", end: func(ar *allocRunner, alloc *structs.Allocation) <-chan struct{} {
			update := alloc.Copy()
			update.DesiredStatus = structs.AllocDesiredStatusStop
			update.AllocModifyIndex++
			ar.Update(update)
			return ar.WaitCh()
		}},
		{name: "destroy", end: func(ar *allocRunner, _ *structs.Allocation) <-chan struct{} {
			ar.Destroy()
			return ar.DestroyCh()
		}},
		{name: "shutdown", end: func(ar *allocRunner, _ *structs.Allocation) <-chan struct{} {
			ar.Shutdown()
			return ar.ShutdownCh()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alloc := mock.Alloc()
			alloc.PreviousAllocation = "prev-alloc"
			alloc.Job.TaskGroups[0].EphemeralDisk.Migrate = true
			task := alloc.Job.TaskGroups[0].Tasks[0]
			task.Driver = "mock_driver"
			task.KillTimeout = 10 * time.Millisecond
			task.Config = map[string]any{"run_for": "10s"}

			conf, cleanup := testAllocRunnerConfig(t, alloc)
			defer cleanup()
			migrator := newBlockingMigrator()
			conf.PrevAllocMigrator = migrator
			arIface, err := NewAllocRunner(conf)
			must.NoError(t, err)
			ar := arIface.(*allocRunner)
			defer destroy(ar)

			go ar.Run()
			select {
			case <-migrator.started:
			case <-time.After(10 * time.Second):
				t.Fatal("the migration did not start")
			}

			done := tc.end(ar, alloc)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the runner waited for the migration")
			}
			must.ErrorIs(t, <-migrator.ended, context.Canceled)

			if tc.name != "destroy" {
				for name, ts := range ar.AllocState().TaskStates {
					must.False(t, ts.Failed, must.Sprintf("task %s failed: %v", name, ts.Events))
				}
			}
		})
	}
}
