// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
)

// readSnapshotStream sends req to the handler of Allocations.Snapshot and
// returns the tar stream it answers with, or the error of its error frame.
// complete reports whether the stream ended with the last frame of a
// complete snapshot.
func readSnapshotStream(t *testing.T, c *Client, req *cstructs.AllocSnapshotRequest) (data []byte, complete bool, err error) {
	t.Helper()

	handler, herr := c.StreamingRpcHandler(cstructs.AllocSnapshotRPCMethod)
	must.NoError(t, herr)

	p1, p2 := net.Pipe()
	defer p1.Close()
	go handler(p2)
	must.NoError(t, p1.SetDeadline(time.Now().Add(10*time.Second)))
	must.NoError(t, codec.NewEncoder(p1, structs.MsgpackHandle).Encode(req))

	var buf bytes.Buffer
	dec := codec.NewDecoder(p1, structs.MsgpackHandle)
	for {
		var frame cstructs.AllocSnapshotFrame
		if derr := dec.Decode(&frame); derr != nil {
			return buf.Bytes(), false, nil
		}
		if frame.Error != nil {
			return buf.Bytes(), false, frame.Error
		}
		buf.Write(frame.Payload)
		if frame.End {
			return buf.Bytes(), true, nil
		}
	}
}

// The node of a previous allocation sends its snapshot to the bearer of the
// migrate token of the allocation, and to no one else.
func TestAllocations_Snapshot_ACL(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanupS := norca.TestACLServer(t, nil)
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)

	c, cleanupC := TestClient(t, func(c *config.Config) {
		c.ACLEnabled = true
		c.Servers = []string{s.GetConfig().RPCAddr.String()}
	})
	defer cleanupC()

	job := mock.BatchJob()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Tasks[0].Config = map[string]interface{}{"run_for": "20s"}
	alloc := testutil.WaitForRunningWithToken(t, s.RPC, job, root.SecretID)[0]

	dataFile := filepath.Join(c.GetConfig().AllocDir, alloc.ID, "alloc", "data", "state.db")
	must.NoError(t, os.WriteFile(dataFile, []byte("the state"), 0o644))

	token, err := structs.GenerateMigrateToken(alloc.ID, c.Node().SecretID)
	must.NoError(t, err)
	otherToken, err := structs.GenerateMigrateToken(uuid.Generate(), c.Node().SecretID)
	must.NoError(t, err)
	foreignToken, err := structs.GenerateMigrateToken(alloc.ID, uuid.Generate())
	must.NoError(t, err)

	refusals := []struct {
		name  string
		token string
	}{
		{name: "no token", token: ""},
		{name: "token of another allocation", token: otherToken},
		{name: "token made with another node's secret", token: foreignToken},
		{name: "management token", token: root.SecretID},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			data, _, err := readSnapshotStream(t, c, &cstructs.AllocSnapshotRequest{
				AllocID:      alloc.ID,
				MigrateToken: tc.token,
				QueryOptions: structs.QueryOptions{Region: "global", AuthToken: root.SecretID},
			})
			must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
			var rpcErr *cstructs.RpcError
			must.True(t, errors.As(err, &rpcErr))
			must.Eq(t, int64(403), *rpcErr.Code)
			must.SliceEmpty(t, data)
		})
	}

	t.Run("unknown allocation", func(t *testing.T) {
		id := uuid.Generate()
		tok, err := structs.GenerateMigrateToken(id, c.Node().SecretID)
		must.NoError(t, err)
		_, _, err = readSnapshotStream(t, c, &cstructs.AllocSnapshotRequest{
			AllocID:      id,
			MigrateToken: tok,
			QueryOptions: structs.QueryOptions{Region: "global"},
		})
		must.ErrorContains(t, err, "Unknown allocation")
	})

	t.Run("migrate token", func(t *testing.T) {
		data, complete, err := readSnapshotStream(t, c, &cstructs.AllocSnapshotRequest{
			AllocID:      alloc.ID,
			MigrateToken: token,
			QueryOptions: structs.QueryOptions{Region: "global"},
		})
		must.NoError(t, err)
		must.True(t, complete)

		found := false
		tr := tar.NewReader(bytes.NewReader(data))
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			must.NoError(t, err)
			if hdr.Name == "alloc/data/state.db" {
				body, err := io.ReadAll(tr)
				must.NoError(t, err)
				must.Eq(t, "the state", string(body))
				found = true
			}
		}
		must.True(t, found, must.Sprint("alloc/data/state.db not in the snapshot"))
	})
}

// The snapshot frames carry at most AllocSnapshotFrameSize bytes each, and
// the frames together are the snapshot.
func TestAllocations_Snapshot_FrameSize(t *testing.T) {
	ci.Parallel(t)

	var frames []cstructs.AllocSnapshotFrame
	var buf bytes.Buffer
	enc := codec.NewEncoder(&buf, structs.MsgpackHandle)
	w := &snapshotFrameWriter{encoder: enc}

	data := bytes.Repeat([]byte("0123456789"), cstructs.AllocSnapshotFrameSize/4)
	n, err := w.Write(data)
	must.NoError(t, err)
	must.Eq(t, len(data), n)

	dec := codec.NewDecoder(&buf, structs.MsgpackHandle)
	var got []byte
	for {
		var f cstructs.AllocSnapshotFrame
		if err := dec.Decode(&f); err != nil {
			break
		}
		must.LessEq(t, cstructs.AllocSnapshotFrameSize, len(f.Payload))
		frames = append(frames, f)
		got = append(got, f.Payload...)
	}
	must.Eq(t, 3, len(frames))
	must.Eq(t, data, got)
	must.Eq(t, int64(len(data)), w.sent)
}
