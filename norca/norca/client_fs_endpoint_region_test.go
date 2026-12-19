// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	codec "github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// firstStreamFrame dials the RPC listener of srv as a server of its region
// does to open a streaming RPC, sends args to method and returns the first
// frame of the answer.
func firstStreamFrame(t *testing.T, srv *Server, method string, args any) cstructs.StreamErrWrapper {
	t.Helper()
	conn, err := srv.streamingRpc(&serverParts{Addr: srv.config.RPCAddr}, method)
	must.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	must.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	must.NoError(t, codec.NewEncoder(conn, structs.MsgpackHandle).Encode(args))
	var frame cstructs.StreamErrWrapper
	must.NoError(t, codec.NewDecoder(conn, structs.MsgpackHandle).Decode(&frame))
	return frame
}

// TestClientFS_RequestRegion checks the region check of the streaming file
// system endpoints: a request for another region is refused with 400 before
// the allocation is looked up, and one for the region of the server goes on
// to the lookup (404 for an allocation that does not exist).
func TestClientFS_RequestRegion(t *testing.T) {
	ci.Parallel(t)

	srv, stop := TestServer(t, nil)
	t.Cleanup(stop)
	own := srv.Region()

	stream := func(region string) any {
		return &cstructs.FsStreamRequest{
			AllocID:      uuid.Generate(),
			Path:         "alloc/logs/web.stdout.0",
			Origin:       "start",
			QueryOptions: structs.QueryOptions{Region: region},
		}
	}
	logs := func(region string) any {
		return &cstructs.FsLogsRequest{
			AllocID:      uuid.Generate(),
			Task:         "web",
			LogType:      "stdout",
			Origin:       "start",
			QueryOptions: structs.QueryOptions{Region: region},
		}
	}

	for _, tc := range []struct {
		name     string
		method   string
		args     func(region string) any
		region   string
		wantCode int64
		wantMsg  string
	}{
		{
			name:     "stream for another region",
			method:   "FileSystem.Stream",
			args:     stream,
			region:   "two",
			wantCode: 400,
			wantMsg:  structs.RegionNotServedMsg("two"),
		},
		{
			name:     "logs for another region",
			method:   "FileSystem.Logs",
			args:     logs,
			region:   "two",
			wantCode: 400,
			wantMsg:  structs.RegionNotServedMsg("two"),
		},
		{
			name:     "stream for the region of the server",
			method:   "FileSystem.Stream",
			args:     stream,
			region:   own,
			wantCode: 404,
			wantMsg:  structs.ErrUnknownAllocationPrefix,
		},
		{
			name:     "logs for the region of the server",
			method:   "FileSystem.Logs",
			args:     logs,
			region:   own,
			wantCode: 404,
			wantMsg:  structs.ErrUnknownAllocationPrefix,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := firstStreamFrame(t, srv, tc.method, tc.args(tc.region))
			must.SliceEmpty(t, frame.Payload)
			must.NotNil(t, frame.Error)
			must.StrContains(t, frame.Error.Error(), tc.wantMsg)
			must.NotNil(t, frame.Error.Code)
			must.Eq(t, tc.wantCode, *frame.Error.Code)
		})
	}
}
