// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/hashicorp/raft"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// archiveTimeTolerance is how far the time of the state in an archive may be from the
	// time of its backup: the clock of a server can be set while it takes a backup.
	archiveTimeTolerance = time.Hour

	// idTimeTolerance is how long before a backup its ID may have been given: the leader
	// takes a backup with the same ID when an observer could not.
	idTimeTolerance = 24 * time.Hour
)

// archiveCheck compares a snapshot archive with the record of its backup, while the archive
// is read through it. The record of a backup that is only in a store comes from a manifest
// that anybody with access to the store can have changed.
type archiveCheck struct {
	io.Reader
	pw     *io.PipeWriter
	result chan error
}

func newArchiveCheck(record *structs.BackupRecord, archive io.Reader) *archiveCheck {
	pr, pw := io.Pipe()
	c := &archiveCheck{Reader: io.TeeReader(archive, pw), pw: pw, result: make(chan error, 1)}
	go func() {
		index, header, err := readArchive(pr)
		if err == nil {
			err = compareArchive(record, index, header)
		}
		_, _ = io.Copy(io.Discard, pr)
		c.result <- err
	}()
	return c
}

// finish returns the result. It must be called, when nothing more is read.
func (c *archiveCheck) finish() error {
	c.pw.Close()
	return <-c.result
}

// readArchive reads the index and the header of the state from the start of an archive (see
// helper/snapshot).
func readArchive(r io.Reader) (uint64, *structs.SnapshotHeader, error) {
	fail := func(err error) (uint64, *structs.SnapshotHeader, error) {
		return 0, nil, fmt.Errorf("invalid snapshot archive: %w", err)
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fail(err)
	}
	archive := tar.NewReader(gz)
	next := func(name string) error {
		hdr, err := archive.Next()
		if err == nil && hdr.Name != name {
			err = fmt.Errorf("%q instead of %q", hdr.Name, name)
		}
		return err
	}

	var meta raft.SnapshotMeta
	if err := next("meta.json"); err != nil {
		return fail(err)
	}
	if err := json.NewDecoder(io.LimitReader(archive, 1<<20)).Decode(&meta); err != nil {
		return fail(err)
	}
	var header structs.SnapshotHeader
	if err := next("state.bin"); err != nil {
		return fail(err)
	}
	if err := codec.NewDecoder(io.LimitReader(archive, 1<<16), structs.MsgpackHandle).Decode(&header); err != nil {
		return fail(err)
	}
	return meta.Index, &header, nil
}

// compareArchive returns an error if the state in an archive is not the one that the record
// of the backup describes.
func compareArchive(record *structs.BackupRecord, index uint64, header *structs.SnapshotHeader) error {
	differs := func(what string, state, backup any) error {
		return fmt.Errorf("the state in backup %s is not the one its manifest describes: the %s is %v, not %v",
			record.ID, what, state, backup)
	}
	idTime, idIndex, err := ParseID(record.ID)
	if err != nil {
		return err
	}
	taken := time.Unix(0, header.CreateTime).UTC()
	switch {
	case header.Region != record.Region:
		return differs("region", fmt.Sprintf("%q", header.Region), fmt.Sprintf("%q", record.Region))
	case header.NorcaVersion != record.NorcaVersion:
		return differs("Norca version", fmt.Sprintf("%q", header.NorcaVersion), fmt.Sprintf("%q", record.NorcaVersion))
	case index != record.RaftIndex:
		return differs("Raft index", index, record.RaftIndex)
	case idIndex > index:
		return differs("Raft index", index, idIndex)
	case taken.Before(record.StartedAt.Add(-archiveTimeTolerance)), taken.After(record.CompletedAt.Add(archiveTimeTolerance)):
		return differs("time", taken.Format(time.RFC3339), record.StartedAt.Format(time.RFC3339))
	case idTime.Before(taken.Add(-idTimeTolerance)), idTime.After(taken.Add(archiveTimeTolerance)):
		return differs("time", taken.Format(time.RFC3339), idTime.Format(time.RFC3339))
	}
	return nil
}
