// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocwatcher

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const nobody = 65534

func testIDs(t *testing.T, minID, maxID dynamic.UGID) *dynamic.IDs {
	return dynamic.NewIDs(dynamic.PoolConfig{Min: minID, Max: maxID}, cstate.NewMemDB(testlog.HCLogger(t)), "", testlog.HCLogger(t))
}

func writeFor(t *testing.T, path string, uid, gid int) {
	t.Helper()
	must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must.NoError(t, os.WriteFile(path, []byte(path), 0o600))
	must.NoError(t, os.Chown(path, uid, gid))
}

func ownerOf(t *testing.T, path string) [2]int {
	t.Helper()
	fi, err := os.Lstat(path)
	must.NoError(t, err)
	st := fi.Sys().(*syscall.Stat_t)
	return [2]int{int(st.Uid), int(st.Gid)}
}

// The files of a task belong to its user on both nodes, whatever the numbers there are. What is
// not of a task that the new node knows does not get the user of another allocation.
func TestPrevAlloc_Migrate_DynamicUsers(t *testing.T) {
	ci.Parallel(t)
	ctestutil.RequireRoot(t)

	// The old node: web has 100, db 101 and removed 102. 103 is of a task that nobody knows.
	old := testIDs(t, 100, 109)
	must.NoError(t, old.Learn("prev", &dynamic.Record{
		Tasks:  map[string]dynamic.UGID{"web": 100, "db": 101, "removed": 102, "older": 50},
		Others: []dynamic.UGID{103},
	}))
	src := allocdir.NewAllocDir(testlog.HCLogger(t), t.TempDir(), "prev")
	src.OwnerName = func(id int) string { return old.OwnerName("prev", id) }
	must.NoError(t, src.Build())
	src.NewTaskDir("web")
	local, data := filepath.Join(src.AllocDir, "web/local"), filepath.Join(src.AllocDir, "alloc/data")
	writeFor(t, filepath.Join(local, "own"), 100, 100)
	writeFor(t, filepath.Join(local, "group"), 100, 33)
	writeFor(t, filepath.Join(data, "db"), 101, 101)
	writeFor(t, filepath.Join(data, "removed"), 102, 102)
	writeFor(t, filepath.Join(data, "older"), 50, 50)
	writeFor(t, filepath.Join(data, "unknown"), 103, 103)
	writeFor(t, filepath.Join(data, "other"), 109, 109)
	writeFor(t, filepath.Join(data, "www"), 33, 33)
	writeFor(t, filepath.Join(data, "in the new range"), 205, 100)
	must.NoError(t, os.MkdirAll(filepath.Join(local, "dir"), 0o700))
	must.NoError(t, os.Chown(filepath.Join(local, "dir"), 100, 100))
	must.NoError(t, os.Symlink("own", filepath.Join(local, "link")))
	must.NoError(t, os.Lchown(filepath.Join(local, "link"), 100, 100))
	var archive bytes.Buffer
	must.NoError(t, src.Snapshot(&archive))

	rpc := &relayRPC{serve: serveAll(func(enc *codec.Encoder) { sendFrames(enc, archive.Bytes(), true) })}
	p, dest := newRelayPrevAlloc(t, rpc)
	p.ids, p.prevTasks = testIDs(t, 200, 209), []string{"web", "db", "removed"}
	must.NoError(t, p.ids.Assign("other", "web")) // 200
	must.NoError(t, p.Migrate(context.Background(), dest))

	web, removed := int(p.ids.Of("new", "web")), int(p.ids.Of("new", "removed"))
	db := int(p.ids.Of("new", "db"))
	for _, id := range []int{web, db, removed} {
		must.Between(t, 201, id, 203)
	}
	for path, want := range map[string][2]int{
		"web/local/own":               {web, web},
		"web/local/dir":               {web, web},
		"web/local/link":              {web, web},
		"web/local/group":             {web, 33},
		"alloc/data/db":               {db, db},
		"alloc/data/removed":          {removed, removed},
		"alloc/data/older":            {nobody, nobody}, // no version that the servers sent has it
		"alloc/data/unknown":          {nobody, nobody},
		"alloc/data/other":            {nobody, nobody},
		"alloc/data/www":              {33, 33},
		"alloc/data/in the new range": {nobody, web},
	} {
		must.Eq(t, want, ownerOf(t, filepath.Join(dest.AllocDir, path)), must.Sprint(path))
	}
}

// Names of users of the old node are not in the archive.
func TestPrevAlloc_Snapshot_OwnerNames(t *testing.T) {
	ci.Parallel(t)
	ctestutil.RequireRoot(t)
	src := allocdir.NewAllocDir(testlog.HCLogger(t), t.TempDir(), "prev")
	must.NoError(t, src.Build())
	writeFor(t, filepath.Join(src.AllocDir, "alloc/data/file"), 0, 0)
	var archive bytes.Buffer
	must.NoError(t, src.Snapshot(&archive))
	tr := tar.NewReader(&archive)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return
		}
		must.NoError(t, err)
		must.Eq(t, "", hdr.Uname+hdr.Gname)
	}
}

// The archive comes from another node, so a name in it is worth no more than what it can be: a
// task of this job.
func TestPrevAlloc_ownerHere(t *testing.T) {
	ci.Parallel(t)
	p := &remotePrevAlloc{allocID: "new", ids: testIDs(t, 200, 201), prevTasks: []string{"old"},
		tasks: []*structs.Task{{Name: "web"}}}
	for _, tc := range []struct {
		id   int
		name string
		want int
	}{
		{id: 100, name: "norca-task:web", want: 200},
		{id: 0, name: "norca-task:web", want: 200},
		{id: 100, name: "norca-task:old", want: 201},
		{id: 0, name: "norca-task:", want: nobody},
		{id: 0, name: "norca-task:db", want: nobody},
		{id: 0, name: "norca-task:../web", want: nobody},
		{id: 0, name: "norca-task:" + strings.Repeat("x", 100_000), want: nobody},
		{id: 200, name: "www-data", want: nobody},
		{id: 200, want: nobody},
		{id: 33, name: "norca:200", want: 33},
		{id: 0, name: "root", want: 0},
	} {
		for _, group := range []bool{false, true} {
			got, err := p.ownerHere(tc.id, tc.name, group)
			must.NoError(t, err)
			must.Eq(t, tc.want, got, must.Sprint(tc.id, tc.name))
		}
	}

	// A file never gets an owner that is not in use for it
	p.allocID = "third"
	_, err := p.ownerHere(100, "norca-task:web", false)
	must.ErrorIs(t, err, dynamic.ErrPoolExhausted)
	p.ids = nil
	got, err := p.ownerHere(100, "norca-task:web", false)
	must.NoError(t, err)
	must.Eq(t, nobody, got)
}
