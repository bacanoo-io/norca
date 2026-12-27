// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/version"
)

// testArchive returns the archive of a snapshot, without the checksums at its end.
func testArchive(t testing.TB, index uint64, header *structs.SnapshotHeader, payload []byte) []byte {
	var content bytes.Buffer
	must.NoError(t, codec.NewEncoder(&content, structs.MsgpackHandle).Encode(header))
	content.Write(payload)
	meta, err := json.Marshal(&raft.SnapshotMeta{Index: index, Term: 3, Size: int64(content.Len())})
	must.NoError(t, err)

	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	must.NoError(t, err)
	archive := tar.NewWriter(gz)
	for _, file := range []struct {
		name string
		data []byte
	}{{"meta.json", meta}, {"state.bin", content.Bytes()}} {
		must.NoError(t, archive.WriteHeader(&tar.Header{Name: file.name, Mode: 0o600, Size: int64(len(file.data))}))
		_, err = archive.Write(file.data)
		must.NoError(t, err)
	}
	must.NoError(t, archive.Close())
	must.NoError(t, gz.Close())
	return buf.Bytes()
}

// A backup is only read when its state is the one that its record describes.
func TestManager_StateOfAnotherBackup(t *testing.T) {
	ci.Parallel(t)
	restore := func(archive io.Reader) (*state.StateStore, error) {
		_, err := io.Copy(io.Discard, archive)
		return state.TestStateStore(t), err
	}
	now := time.Now()
	for _, tc := range []struct {
		name  string
		index uint64 // added to the one of the backup
		time  time.Duration
		other structs.SnapshotHeader
		err   string
	}{
		{name: "the same"},
		{name: "a clock that was set meanwhile", time: -50 * time.Minute},
		{name: "another region", other: structs.SnapshotHeader{Region: "us"}, err: `the region is "us", not "eu"`},
		{name: "another version", other: structs.SnapshotHeader{NorcaVersion: "0.0.1"}, err: `the Norca version is "0.0.1"`},
		{name: "another index", index: 1, err: "the Raft index is"},
		{name: "an older state", time: -2 * time.Hour, err: "the time is"},
		{name: "a newer state", time: 2 * time.Hour, err: "the time is"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			env := newTestEnv(t, 1024)
			env.deps.Snapshot = func() (Snapshot, error) {
				header := structs.SnapshotHeader{Region: "eu", NorcaVersion: version.NorcaVersion, CreateTime: now.Add(tc.time).UnixNano()}
				if tc.other.Region != "" {
					header.Region = tc.other.Region
				}
				if tc.other.NorcaVersion != "" {
					header.NorcaVersion = tc.other.NorcaVersion
				}
				return &memSnapshot{index: 1000, data: testArchive(t, 1000+tc.index, &header, env.payload)}, nil
			}
			m := lead(t, New(env.config("primary"), env.deps))
			record, err := m.Save(SaveOptions{})
			must.NoError(t, err)
			dest, st, err := m.ReadDestination(record, "")
			must.NoError(t, err)

			_, err = DownloadState(t.Context(), dest, record, st, env.identities(t), io.Discard)
			_, lerr := m.Load(t.Context(), record, "", env.identity.String(), restore)
			if tc.err == "" {
				must.NoError(t, err)
				must.NoError(t, lerr)
				return
			}
			must.ErrorContains(t, err, tc.err)
			must.ErrorContains(t, lerr, tc.err)
		})
	}
}

func TestCompareArchive_ID(t *testing.T) {
	ci.Parallel(t)
	now := time.Now().UTC()
	header := &structs.SnapshotHeader{Region: "eu", NorcaVersion: "1.0.0", CreateTime: now.UnixNano()}
	check := func(id string) error {
		return compareArchive(&structs.BackupRecord{ID: id, Region: "eu", NorcaVersion: "1.0.0", RaftIndex: 10,
			StartedAt: now, CompletedAt: now}, 10, header)
	}
	must.NoError(t, check(NewID(now, 10)))
	must.NoError(t, check(NewID(now.Add(-2*time.Hour), 5))) // an observer failed before
	must.ErrorContains(t, check(NewID(now, 11)), "the Raft index is 10, not 11")
	must.ErrorContains(t, check(NewID(now.Add(-48*time.Hour), 10)), "the time is")
	must.ErrorContains(t, check(NewID(now.Add(2*time.Hour), 10)), "the time is")
}

func TestReadArchive_Invalid(t *testing.T) {
	ci.Parallel(t)
	whole := testArchive(t, 1, &structs.SnapshotHeader{Region: "eu"}, nil)
	for name, archive := range map[string][]byte{
		"empty": nil, "other": []byte("not an archive"), "cut": whole[:len(whole)/3],
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := readArchive(bytes.NewReader(archive))
			must.ErrorContains(t, err, "invalid snapshot archive")
		})
	}
}
