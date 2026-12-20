// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// snapshot relays the Allocations.Snapshot streaming RPC: the client of an
// allocation with ephemeral_disk migrate asks for the data of the allocation
// it replaces, and the server forwards the request over the RPC session of
// the node of the previous allocation, directly or through the server of the
// region that holds that session, and bridges the answer back. Clients never
// connect to each other for it.
//
// Only a node may ask, with its secret ID, and only for the previous
// allocation of an allocation it runs that migrates its data: an ACL token or
// a workload identity, even a management token, is refused. The node of the
// previous allocation checks the migrate token of the request as well.
func (a *ClientAllocations) snapshot(conn io.ReadWriteCloser) {
	defer conn.Close()
	defer metrics.MeasureSince([]string{"server", "alloc", "snapshot"}, time.Now())

	decoder := codec.NewDecoder(conn, structs.MsgpackHandle)
	encoder := codec.NewEncoder(conn, structs.MsgpackHandle)

	var args cstructs.AllocSnapshotRequest
	if err := decoder.Decode(&args); err != nil {
		handleStreamResultError(err, pointer.Of(int64(500)), encoder)
		return
	}

	authErr := a.srv.Authenticate(nil, &args)

	// Every region is its own cluster: a request for another is refused.
	if r := args.RequestRegion(); r != a.srv.Region() {
		handleStreamResultError(errors.New(structs.RegionNotServedMsg(r)), pointer.Of(int64(400)), encoder)
		return
	}
	a.srv.MeasureRPCRate("client_allocations", structs.RateMetricRead, &args)
	if authErr != nil {
		handleStreamResultError(structs.ErrPermissionDenied, pointer.Of(int64(403)), encoder)
		return
	}

	if args.AllocID == "" {
		handleStreamResultError(structs.ErrMissingAllocID, pointer.Of(int64(400)), encoder)
		return
	}

	snap, err := a.srv.State().Snapshot()
	if err != nil {
		handleStreamResultError(err, nil, encoder)
		return
	}

	if err := snapshotCallerReplaces(snap, args.AuthToken, args.AllocID); err != nil {
		handleStreamResultError(err, pointer.Of(int64(403)), encoder)
		return
	}

	prevAlloc, err := getAlloc(snap, args.AllocID)
	if err != nil {
		code := pointer.Of(int64(500))
		if structs.IsErrUnknownAllocation(err) {
			code = pointer.Of(int64(404))
		}
		handleStreamResultError(err, code, encoder)
		return
	}

	nodeID := prevAlloc.NodeID
	if _, err := getNodeForRpc(snap, nodeID); err != nil {
		code := pointer.Of(int64(500))
		if structs.IsErrUnknownNode(err) {
			// The node of the previous allocation is gone, with its
			// data.
			code = pointer.Of(int64(404))
		}
		handleStreamResultError(err, code, encoder)
		return
	}

	// Get a stream to the node: over its session, or through the server of
	// the region that holds the session (it checks the request again).
	var nodeConn net.Conn
	nodeState, ok := a.srv.getNodeConn(nodeID)
	if ok {
		stream, err := NodeStreamingRpc(nodeState.Session, cstructs.AllocSnapshotRPCMethod)
		if err != nil {
			handleStreamResultError(err, nil, encoder)
			return
		}
		nodeConn = stream

		// The node of the previous allocation needs the migrate token
		// only; the secret ID of the requesting node is not its to see.
		args.AuthToken = ""
	} else {
		srv, err := a.srv.serverWithNodeConn(nodeID)
		if err != nil {
			var code *int64
			if structs.IsErrNoNodeConn(err) {
				code = pointer.Of(int64(404))
			}
			handleStreamResultError(err, code, encoder)
			return
		}

		srvConn, err := a.srv.streamingRpc(srv, cstructs.AllocSnapshotRPCMethod)
		if err != nil {
			handleStreamResultError(err, nil, encoder)
			return
		}
		nodeConn = srvConn
	}
	defer nodeConn.Close()

	if err := codec.NewEncoder(nodeConn, structs.MsgpackHandle).Encode(&args); err != nil {
		handleStreamResultError(err, nil, encoder)
		return
	}

	structs.Bridge(conn, nodeConn)
}

// snapshotCallerReplaces checks that secretID is the secret ID of a node that
// runs an allocation whose data migrates from prevAllocID. The node is looked
// up by its secret whether ACLs are enabled or not, so that no other
// credential reaches the data of an allocation.
func snapshotCallerReplaces(snap *state.StateSnapshot, secretID, prevAllocID string) error {
	// A node secret is a UUID; anything else (a workload identity, say) is
	// no node.
	if !helper.IsUUID(secretID) {
		return structs.ErrPermissionDenied
	}
	node, err := snap.NodeBySecretID(nil, secretID)
	if err != nil {
		return fmt.Errorf("could not resolve node secret: %w", err)
	}
	if node == nil {
		return structs.ErrPermissionDenied
	}

	allocs, err := snap.AllocsByNode(nil, node.ID)
	if err != nil {
		return err
	}
	for _, alloc := range allocs {
		if alloc.PreviousAllocation == prevAllocID && alloc.ShouldMigrate() {
			return nil
		}
	}
	return structs.ErrPermissionDenied
}
