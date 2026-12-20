// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"bytes"
	"testing"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The request and the frames of Allocations.Snapshot keep every field on the
// wire. With the tag codegen_generated (release builds) a type that embeds
// QueryOptions and has no generated codec of its own takes the generated
// codec of QueryOptions, which writes and reads QueryOptions only: the
// request lost its AllocID and MigrateToken. Run with -tags
// codegen_generated to cover the generated codec.
func TestAllocSnapshot_MsgpackRoundTrip(t *testing.T) {
	ci.Parallel(t)

	req := AllocSnapshotRequest{
		AllocID:      "8f0c5d2e-1a7b-4c3d-9e6f-0a1b2c3d4e5f",
		MigrateToken: "the-token",
		QueryOptions: structs.QueryOptions{Region: "mdc", AuthToken: "the-secret"},
	}
	var buf bytes.Buffer
	must.NoError(t, codec.NewEncoder(&buf, structs.MsgpackHandle).Encode(&req))
	var gotReq AllocSnapshotRequest
	must.NoError(t, codec.NewDecoder(&buf, structs.MsgpackHandle).Decode(&gotReq))
	must.Eq(t, req.AllocID, gotReq.AllocID)
	must.Eq(t, req.MigrateToken, gotReq.MigrateToken)
	must.Eq(t, req.Region, gotReq.Region)
	must.Eq(t, req.AuthToken, gotReq.AuthToken)

	frame := AllocSnapshotFrame{Payload: []byte("data"), End: true}
	buf.Reset()
	must.NoError(t, codec.NewEncoder(&buf, structs.MsgpackHandle).Encode(&frame))
	var gotFrame AllocSnapshotFrame
	must.NoError(t, codec.NewDecoder(&buf, structs.MsgpackHandle).Decode(&gotFrame))
	must.Eq(t, frame, gotFrame)
}
