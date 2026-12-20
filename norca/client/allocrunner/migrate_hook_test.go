// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"fmt"
	"io"
	"strings"
	"testing"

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
			h := newDiskMigrationHook(logger, migrator, dir, events)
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
