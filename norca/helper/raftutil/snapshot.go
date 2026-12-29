// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package raftutil

import (
	"bufio"
	"fmt"
	"io"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/hashicorp/raft"

	"github.com/bacanoo-io/norca/norca/helper/snapshot"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func RestoreFromArchive(archive io.Reader, filter *norca.FSMFilter) (*state.StateStore, *raft.SnapshotMeta, error) {
	logger := hclog.L()

	fsm, err := dummyFSM(logger)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create FSM: %w", err)
	}

	// r is closed by RestoreFiltered, w is closed by CopySnapshot
	r, w := io.Pipe()

	errCh := make(chan error)
	metaCh := make(chan *raft.SnapshotMeta)

	go func() {
		meta, err := snapshot.CopySnapshot(archive, w)
		if err != nil {
			errCh <- fmt.Errorf("failed to read snapshot: %w", err)
		} else {
			metaCh <- meta
		}
	}()

	err = fsm.RestoreWithFilter(r, filter)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to restore from snapshot: %w", err)
	}

	select {
	case err := <-errCh:
		return nil, nil, err
	case meta := <-metaCh:
		return fsm.State(), meta, nil
	}
}

// JobsFromArchive calls visit with each job of the state in a snapshot archive. It builds no
// state store: only one object of the state is in memory at a time. The archive is read to its
// end, and an object that can't be read is an error, of whatever type it is.
func JobsFromArchive(archive io.Reader, visit func(*structs.Job)) error {
	r, w := io.Pipe()
	copied := make(chan error, 1)
	go func() {
		_, err := snapshot.CopySnapshot(archive, w) // closes w
		copied <- err
	}()

	err := readJobs(bufio.NewReaderSize(r, 64<<10), visit)
	// To the end also after an error: when the archive is damaged, that is the cause.
	_, _ = io.Copy(io.Discard, r)
	if cerr := <-copied; cerr != nil {
		return cerr
	}
	return err
}

// readJobs reads the state of a snapshot: a header, then for each object one byte with its type
// and the object.
func readJobs(state *bufio.Reader, visit func(*structs.Job)) error {
	dec := codec.NewDecoder(state, structs.MsgpackHandle)
	var skipped struct{} // no field: the content is read and dropped
	if err := dec.Decode(&skipped); err != nil {
		return fmt.Errorf("failed to read the header of the snapshot: %w", err)
	}
	for {
		kind, err := state.ReadByte()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if norca.SnapshotType(kind) == norca.JobSnapshot {
			job := new(structs.Job)
			if err = dec.Decode(job); err == nil {
				visit(job)
			}
		} else {
			err = dec.Decode(&skipped)
		}
		if err != nil {
			return fmt.Errorf("failed to read an object of type %d of the snapshot: %w", kind, err)
		}
	}
}
