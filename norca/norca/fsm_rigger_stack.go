// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/hashicorp/raft"
)

// RiggerStackRecordSnapshot is the snapshot type of the records of the
// stacks of Rigger. It uses the number of the Raft message type that writes
// them.
const RiggerStackRecordSnapshot SnapshotType = 121

func (n *nomadFSM) applyRiggerOperationWrite(msgType structs.MessageType, buf []byte, index uint64) interface{} {
	defer metrics.MeasureSince([]string{"server", "fsm", "apply_rigger_operation_write"}, time.Now())
	var req structs.RiggerOperationWriteRequest
	if err := structs.Decode(buf, &req); err != nil {
		panic(fmt.Errorf("failed to decode request: %v", err))
	}

	// A check-and-set conflict is an expected outcome, not an FSM failure.
	if err := n.state.ApplyRiggerOperation(msgType, index, &req); err != nil {
		if !structs.IsObjectConflictError(err) {
			n.logger.Error("ApplyRiggerOperation failed", "error", err)
		}
		return err
	}
	return nil
}

// restoreRiggerStackRecordSnapshot restores the record of a stack.
func restoreRiggerStackRecordSnapshot(restore *state.StateRestore, dec *codec.Decoder) error {
	rec := new(structs.RiggerStackRecord)
	if err := dec.Decode(rec); err != nil {
		return err
	}
	return restore.RiggerStackRecordRestore(rec)
}

// persistRiggerStackRecords persists the records of the stacks of Rigger.
func (s *nomadSnapshot) persistRiggerStackRecords(sink raft.SnapshotSink, encoder *codec.Encoder) error {
	iter, err := s.snap.RiggerStackRecords(nil)
	if err != nil {
		return err
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		rec := raw.(*structs.RiggerStackRecord)
		sink.Write([]byte{byte(RiggerStackRecordSnapshot)})
		if err := encoder.Encode(rec); err != nil {
			return err
		}
	}
	return nil
}
