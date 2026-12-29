// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package raftutil

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/iotest"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// memSink keeps a snapshot in memory.
type memSink struct{ bytes.Buffer }

func (*memSink) ID() string    { return "test" }
func (*memSink) Cancel() error { return nil }
func (*memSink) Close() error  { return nil }

// archiveOf returns the archive of a snapshot, as helper/snapshot writes it.
func archiveOf(t *testing.T, state []byte) []byte {
	t.Helper()
	meta, err := json.Marshal(&raft.SnapshotMeta{Index: 100, Term: 1, Size: int64(len(state))})
	must.NoError(t, err)
	sums := fmt.Sprintf("%x  meta.json\n%x  state.bin\n", sha256.Sum256(meta), sha256.Sum256(state))

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	archive := tar.NewWriter(gz)
	for _, file := range []struct {
		name string
		data []byte
	}{{"meta.json", meta}, {"state.bin", state}, {"SHA256SUMS", []byte(sums)}} {
		must.NoError(t, archive.WriteHeader(&tar.Header{Name: file.name, Mode: 0o600, Size: int64(len(file.data))}))
		_, err = archive.Write(file.data)
		must.NoError(t, err)
	}
	must.NoError(t, archive.Close())
	must.NoError(t, gz.Close())
	return buf.Bytes()
}

// testState returns a snapshot with jobs between objects of other types.
func testState(t *testing.T) (state []byte, jobs []*structs.Job) {
	t.Helper()
	logger := hclog.NewNullLogger()
	broker, err := norca.NewEvalBroker(1, 1, 1, 1)
	must.NoError(t, err)
	fsm, err := norca.NewFSM(&norca.FSMConfig{
		EvalBroker: broker, Periodic: norca.NewPeriodicDispatch(logger, nil), Blocked: norca.NewBlockedEvals(nil, logger),
		Logger: logger, Region: "eu", JobTrackedVersions: structs.JobDefaultTrackedVersions,
	})
	must.NoError(t, err)
	store := fsm.State()

	must.NoError(t, store.UpsertNamespaces(1, []*structs.Namespace{{Name: "prod"}}))
	node := mock.Node()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 2, node))
	for i, ns := range []string{"default", "prod", "prod"} {
		job := mock.Job()
		job.Namespace, job.ID = ns, fmt.Sprintf("job-%d", i)
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, uint64(10+i), nil, job))
		alloc := mock.AllocForNode(node)
		alloc.Namespace, alloc.JobID, alloc.Job = ns, job.ID, job
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, uint64(20+i), []*structs.Allocation{alloc}))
		eval := mock.Eval()
		eval.Namespace, eval.JobID = ns, job.ID
		must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, uint64(30+i), []*structs.Evaluation{eval}))
		jobs = append(jobs, job)
	}
	// A second version: the older one is in the snapshot too, but is not a job of the state.
	second := jobs[0].Copy()
	second.TaskGroups[0].EphemeralDisk = &structs.EphemeralDisk{SizeMB: 10, Sticky: true}
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 40, nil, second))
	jobs[0] = second
	must.NoError(t, store.UpsertDeployment(41, mock.Deployment()))
	must.NoError(t, store.UpsertACLPolicies(structs.MsgTypeTestSetup, 42, []*structs.ACLPolicy{mock.ACLPolicy()}))
	must.NoError(t, store.UpsertACLTokens(structs.MsgTypeTestSetup, 43, []*structs.ACLToken{mock.ACLToken()}))

	snap, err := fsm.Snapshot()
	must.NoError(t, err)
	defer snap.Release()
	var sink memSink
	must.NoError(t, snap.Persist(&sink))
	return sink.Bytes(), jobs
}

func TestJobsFromArchive(t *testing.T) {
	ci.Parallel(t)
	state, jobs := testState(t)

	var found []*structs.Job
	source := bytes.NewReader(archiveOf(t, state))
	must.NoError(t, JobsFromArchive(source, func(job *structs.Job) { found = append(found, job) }))
	must.Len(t, len(jobs), found)
	for i, job := range found {
		must.Eq(t, jobs[i].NamespacedID(), job.NamespacedID())
		must.Eq(t, jobs[i].TaskGroups[0].EphemeralDisk, job.TaskGroups[0].EphemeralDisk)
	}
	must.Zero(t, source.Len(), must.Sprint("the archive is read to its end"))
}

func TestJobsFromArchive_Damaged(t *testing.T) {
	ci.Parallel(t)
	state, _ := testState(t)
	whole := archiveOf(t, state)

	for name, tc := range map[string]struct {
		archive io.Reader
		err     string
	}{
		"empty":         {archive: bytes.NewReader(nil), err: "decompress"},
		"cut":           {archive: bytes.NewReader(whole[:len(whole)/2]), err: "unexpected EOF"},
		"a cut state":   {archive: bytes.NewReader(archiveOf(t, state[:len(state)/2])), err: "EOF"},
		"a wrong state": {archive: bytes.NewReader(archiveOf(t, append(bytes.Clone(state), 1, 0xc1))), err: "msgpack"},
		"the store ends": {archive: io.MultiReader(bytes.NewReader(whole[:len(whole)/2]),
			iotest.ErrReader(errors.New("connection lost"))), err: "connection lost"},
		// More than any buffer holds stands behind the damage.
		"a wrong start": {archive: bytes.NewReader(archiveOf(t, append([]byte{0xc1}, bytes.Repeat(state, 200)...))), err: "header"},
	} {
		t.Run(name, func(t *testing.T) {
			must.ErrorContains(t, JobsFromArchive(tc.archive, func(*structs.Job) {}), tc.err)
		})
	}

	// A job that is not whole is not handed out.
	var cut bytes.Buffer
	enc := codec.NewEncoder(&cut, structs.MsgpackHandle)
	must.NoError(t, enc.Encode(&structs.SnapshotHeader{}))
	cut.WriteByte(byte(norca.JobSnapshot))
	must.NoError(t, enc.Encode(mock.Job()))
	cut.Truncate(cut.Len() - 1)
	err := JobsFromArchive(bytes.NewReader(archiveOf(t, cut.Bytes())), func(*structs.Job) { t.Error("half a job") })
	must.ErrorContains(t, err, "EOF")
}
