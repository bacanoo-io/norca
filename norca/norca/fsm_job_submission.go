// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/hashicorp/raft"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// JobSubmissionSnapshot is the snapshot type of the source of a job version
// (the HCL or JSON it was submitted as).
//
// The sources were written to the Raft log only, never to a snapshot: a
// server that restored its state from a snapshot had no source for any job
// version from before the snapshot, and `job inspect` and the UI showed none.
const JobSubmissionSnapshot SnapshotType = 124

// persistJobSubmissions persists the sources of the job versions.
func (s *nomadSnapshot) persistJobSubmissions(sink raft.SnapshotSink, encoder *codec.Encoder) error {
	iter, err := s.snap.JobSubmissions(nil)
	if err != nil {
		return err
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		sub := raw.(*structs.JobSubmission)
		sink.Write([]byte{byte(JobSubmissionSnapshot)})
		if err := encoder.Encode(sub); err != nil {
			return err
		}
	}
	return nil
}

// restoreJobSubmissionSnapshot restores the source of a job version.
func restoreJobSubmissionSnapshot(restore *state.StateRestore, dec *codec.Decoder) error {
	sub := new(structs.JobSubmission)
	if err := dec.Decode(sub); err != nil {
		return err
	}
	return restore.JobSubmissionRestore(sub)
}
