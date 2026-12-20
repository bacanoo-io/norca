// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

// AllocSnapshotRPCMethod is the streaming RPC that moves the data of an
// allocation with ephemeral_disk migrate to its replacement on another node.
// The client of the replacement calls it on a server, with its node secret;
// the server forwards it over the RPC session of the node that ran the
// previous allocation, which answers with the snapshot of the alloc dir
// (AllocDir.Snapshot) in AllocSnapshotFrames. Inside a datacenter the same
// snapshot can also go from client to client directly (AllocDirectSnapshotALPN).
// The request and the frame types are in structs.go, which has a generated
// codec.
const AllocSnapshotRPCMethod = "Allocations.Snapshot"

// AllocSnapshotFrameSize is the largest payload of one AllocSnapshotFrame.
const AllocSnapshotFrameSize = 64 * 1024

// AllocDirectSnapshotALPN is the TLS application protocol of the listener of
// the direct path (client.alloc_migrate.port). On a connection with it, the
// client of the replacement sends one AllocDirectSnapshotRequest, and the node
// of the previous allocation answers with AllocSnapshotFrames, as on the relay.
const AllocDirectSnapshotALPN = "norca-alloc-migrate/1"
