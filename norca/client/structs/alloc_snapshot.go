// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// AllocSnapshotRPCMethod is the streaming RPC that moves the data of an
// allocation with ephemeral_disk migrate to its replacement on another node.
// The client of the replacement calls it on a server, with its node secret;
// the server forwards it over the RPC session of the node that ran the
// previous allocation, which answers with the snapshot of the alloc dir
// (AllocDir.Snapshot) in AllocSnapshotFrames. The data never goes from client
// to client directly.
const AllocSnapshotRPCMethod = "Allocations.Snapshot"

// AllocSnapshotFrameSize is the largest payload of one AllocSnapshotFrame.
const AllocSnapshotFrameSize = 64 * 1024

// AllocSnapshotRequest is the request of the AllocSnapshotRPCMethod streaming
// RPC.
type AllocSnapshotRequest struct {
	// AllocID is the previous allocation, whose data is requested.
	AllocID string

	// MigrateToken is the migrate token the servers gave the requesting node
	// for its allocation (NodeClientAllocsResponse.MigrateTokens). The node
	// of the previous allocation checks it.
	MigrateToken string

	// QueryOptions carry the region and, as the AuthToken, the secret ID of
	// the requesting node. The servers check that the node runs an
	// allocation that replaces AllocID, and remove the AuthToken before they
	// forward the request to the node of the previous allocation.
	structs.QueryOptions
}

// AllocSnapshotFrame is one frame of the answer to an AllocSnapshotRequest.
// The payloads of the frames, in order, are the tar stream of the snapshot.
// A complete snapshot ends with a frame with End set; a stream that ends
// without one was cut and its data is incomplete. An error ends the stream
// with a frame with Error set; the frame has the fields of StreamErrWrapper,
// so the errors the servers send with it decode into this frame too.
type AllocSnapshotFrame struct {
	// Error stores an error that ended the snapshot.
	Error *RpcError

	// Payload is the next part of the tar stream.
	Payload []byte

	// End marks the last frame of a complete snapshot.
	End bool
}
