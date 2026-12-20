// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bufio"
	"errors"
	"io"
	"time"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	nstructs "github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
)

// snapshot answers the Allocations.Snapshot streaming RPC: it sends the
// snapshot of the alloc dir of a local allocation to the node that runs its
// replacement, through the servers. The servers checked that the requesting
// node runs the replacement; this node checks the migrate token, an HMAC of
// the allocation ID with its own secret that only the servers can make.
func (a *Allocations) snapshot(conn io.ReadWriteCloser) {
	defer metrics.MeasureSince([]string{"client", "allocations", "snapshot"}, time.Now())
	defer conn.Close()

	decoder := codec.NewDecoder(conn, nstructs.MsgpackHandle)
	encoder := codec.NewEncoder(conn, nstructs.MsgpackHandle)

	code, err := a.snapshotImpl(encoder, decoder)
	if err != nil {
		a.c.logger.Warn("sending the snapshot of an allocation failed", "error", err)
		handleStreamResultError(err, code, encoder)
	}
}

func (a *Allocations) snapshotImpl(encoder *codec.Encoder, decoder *codec.Decoder) (*int64, error) {
	var req cstructs.AllocSnapshotRequest
	if err := decoder.Decode(&req); err != nil {
		return pointer.Of(int64(500)), err
	}
	if req.AllocID == "" {
		return pointer.Of(int64(400)), allocIDNotPresentErr
	}
	if !a.c.ValidateMigrateToken(req.AllocID, req.MigrateToken) {
		return pointer.Of(int64(403)), nstructs.ErrPermissionDenied
	}
	return a.sendSnapshot(encoder, req.AllocID)
}

// sendSnapshot sends the snapshot of the alloc dir of the local allocation
// allocID in AllocSnapshotFrames, and the End frame. The caller checked that
// the peer may have it. The relay (snapshotImpl) and the listener of the
// direct path (alloc_migrate_listener.go) send the same frames with it. It
// returns the code and the error of the error frame to send; with a nil code
// and an error the stream is gone.
func (a *Allocations) sendSnapshot(encoder *codec.Encoder, allocID string) (*int64, error) {
	allocFS, err := a.c.GetAllocFS(allocID)
	if err != nil {
		code := pointer.Of(int64(500))
		if nstructs.IsErrUnknownAllocation(err) {
			code = pointer.Of(int64(404))
		}
		return code, err
	}

	a.c.logger.Info("sending the snapshot of an allocation to its replacement", "alloc_id", allocID)

	fw := &snapshotFrameWriter{encoder: encoder}
	bw := bufio.NewWriterSize(fw, cstructs.AllocSnapshotFrameSize)
	snapErr := allocFS.Snapshot(bw)
	if err := bw.Flush(); err != nil {
		// The stream is gone; the other side sees it end without the
		// last frame.
		return nil, errors.Join(snapErr, err)
	}
	if snapErr != nil {
		return pointer.Of(int64(500)), snapErr
	}

	if err := encoder.Encode(&cstructs.AllocSnapshotFrame{End: true}); err != nil {
		return nil, err
	}
	a.c.logger.Debug("sent the snapshot of an allocation", "alloc_id", allocID, "bytes", fw.sent)
	return nil, nil
}

// snapshotFrameWriter sends what is written to it as the payloads of
// AllocSnapshotFrames of at most AllocSnapshotFrameSize bytes.
type snapshotFrameWriter struct {
	encoder *codec.Encoder
	sent    int64
}

func (w *snapshotFrameWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		chunk := p[:min(len(p), cstructs.AllocSnapshotFrameSize)]
		if err := w.encoder.Encode(&cstructs.AllocSnapshotFrame{Payload: chunk}); err != nil {
			return written, err
		}
		written += len(chunk)
		w.sent += int64(len(chunk))
		p = p[len(chunk):]
	}
	return written, nil
}
