// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package client

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/testutil"
)

func writeEmpty(path string) error  { return os.WriteFile(path, nil, 0o600) }
func makePipe(path string) error    { return syscall.Mkfifo(path, 0o600) }
func makeDir(path string) error     { return os.Mkdir(path, 0o700) }
func makeLink(path string) error    { return os.Symlink("/etc/hostname", path) }
func makeDirLink(path string) error { return os.Symlink("/etc", path) }

// putOwned makes a file in the directory of the allocation and gives it to the user.
func putOwned(t *testing.T, allocs, path string, id int, put func(string) error) {
	t.Helper()
	path = filepath.Join(allocs, "ended", path)
	must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o777))
	must.NoError(t, put(path))
	must.NoError(t, os.Lchown(path, id, id))
}

// The files of an allocation tell its users when the client has no record of them.
func TestDynamicOwners(t *testing.T) {
	ci.Parallel(t)
	ctestutil.RequireRoot(t)
	type file struct {
		path string
		id   int
		make func(string) error
	}
	tasks := func(web, db dynamic.UGID) map[string]dynamic.UGID {
		m := map[string]dynamic.UGID{"web": web, "db": db}
		for name, id := range m {
			if id == 0 {
				delete(m, name)
			}
		}
		return m
	}
	for name, tc := range map[string]struct {
		files  []file
		tasks  map[string]dynamic.UGID
		others []dynamic.UGID
	}{
		"output of the task": {
			files: []file{{"alloc/logs/.web.stdout.fifo", 102, makePipe}, {"web/local/a", 103, writeEmpty}},
			tasks: tasks(102, 0), others: []dynamic.UGID{103},
		},
		"not a pipe": {
			files:  []file{{"alloc/logs/.web.stdout.fifo", 102, writeEmpty}},
			others: []dynamic.UGID{102},
		},
		"token":                 {files: []file{{"web/secrets/norca_token", 102, writeEmpty}}, tasks: tasks(102, 0)},
		"file of the task":      {files: []file{{"web/local/data", 102, writeEmpty}}, tasks: tasks(102, 0)},
		"directory of the task": {files: []file{{"web/tmp/cache", 102, makeDir}}, tasks: tasks(102, 0)},
		"link":                  {files: []file{{"web/local/link", 102, makeLink}}, tasks: tasks(102, 0)},
		"shared data":           {files: []file{{"alloc/data/db", 102, writeEmpty}}, others: []dynamic.UGID{102}},
		"one user for one task": {
			files: []file{{"alloc/logs/.web.stdout.fifo", 102, makePipe}, {"db/local/a", 102, writeEmpty}, {"db/tmp/b", 103, writeEmpty}},
			tasks: tasks(102, 103),
		},
		"other users":           {files: []file{{"web/local/data", 99, writeEmpty}, {"alloc/data/db", 104, writeEmpty}}},
		"directory is a link":   {files: []file{{"web/local", 102, makeDirLink}}},
		"directory is a pipe":   {files: []file{{"web/local", 102, makePipe}}},
		"file beside the tasks": {files: []file{{"file", 102, writeEmpty}}},
	} {
		t.Run(name, func(t *testing.T) {
			allocs := t.TempDir()
			must.NoError(t, os.MkdirAll(filepath.Join(allocs, "ended", "web"), 0o777))
			for _, f := range tc.files {
				putOwned(t, allocs, f.path, f.id, f.make)
			}
			got := dynamicOwners(allocs, "ended", func(id int) bool { return id >= 100 && id <= 103 })
			if tc.tasks == nil && tc.others == nil {
				must.Nil(t, got)
				return
			}
			must.MapEq(t, tc.tasks, got.Tasks)
			must.Eq(t, tc.others, got.Others)
		})
	}
}

// startWith starts a client on the directories and the state of the one before.
func startWith(t *testing.T, allocs string, db cstate.StateDB) (*Client, func()) {
	t.Helper()
	c, cleanup := TestClient(t, func(c *config.Config) {
		c.DevMode = false
		c.AllocDir = allocs
		c.DynamicUsers = dynamic.PoolConfig{Min: 100, Max: 105}
		c.StateDBFactory = func(hclog.Logger, string) (cstate.StateDB, error) { return db, nil }
	})
	return c, func() { _ = cleanup() }
}

// A client finds out which users are in use before a task starts.
func TestClient_RestoreDynamicUsers(t *testing.T) {
	ci.Parallel(t)
	ctestutil.RequireRoot(t)
	allocs := t.TempDir()
	db := cstate.NewMemDB(hclog.NewNullLogger())
	putOwned(t, allocs, "web/local/data", 102, writeEmpty)
	must.NoError(t, os.MkdirAll(filepath.Join(allocs, "saved", "web"), 0o777))
	must.NoError(t, db.PutDynamicUsers("saved", &dynamic.Record{Tasks: map[string]dynamic.UGID{"web": 100}}))
	must.NoError(t, db.PutDynamicUsers("directory is gone", &dynamic.Record{Tasks: map[string]dynamic.UGID{"web": 101}}))

	c, stop := startWith(t, allocs, db)
	ids := c.GetConfig().DynamicIDs
	must.Eq(t, 100, ids.Of("saved", "web"))
	must.Eq(t, 102, ids.Of("ended", "web"))
	must.NoError(t, ids.Assign("new", "a", "b", "c", "d"))
	must.Eq(t, []dynamic.UGID{103, 104, 105, 101},
		[]dynamic.UGID{ids.Of("new", "a"), ids.Of("new", "b"), ids.Of("new", "c"), ids.Of("new", "d")})
	records, err := db.GetDynamicUsers()
	must.NoError(t, err)
	must.MapContainsKeys(t, records, []string{"ended", "saved", "new"})
	must.MapLen(t, 3, records)
	stop()

	// What was learned from the files is saved: the task may remove them
	must.NoError(t, os.Remove(filepath.Join(allocs, "ended", "web/local/data")))
	c, stop = startWith(t, allocs, db)
	defer stop()
	must.Eq(t, 102, c.GetConfig().DynamicIDs.Of("ended", "web"))
}

// A client that does not know which users are in use must not run tasks.
func TestClient_RestoreDynamicUsers_Unreadable(t *testing.T) {
	ci.Parallel(t)
	c := &Client{config: &config.Config{AllocDir: t.TempDir()}, stateDB: new(cstate.ErrDB)}
	must.Error(t, c.restoreDynamicUsers())
}

// anonymousDrivers gives drivers that run a task without a user as a dynamic user.
type anonymousDrivers struct{ drivermanager.Manager }

func (m anonymousDrivers) Dispense(name string) (drivers.DriverPlugin, error) {
	d, err := m.Manager.Dispense(name)
	return anonymousDriver{d}, err
}

type anonymousDriver struct{ drivers.DriverPlugin }

func (d anonymousDriver) Capabilities() (*drivers.Capabilities, error) {
	caps, err := d.DriverPlugin.Capabilities()
	if err != nil {
		return nil, err
	}
	caps = pointer.Copy(caps)
	caps.DynamicWorkloadUsers = true
	return caps, nil
}

// The data of an allocation goes to another node with a drain. There its files belong to the
// user that its task has there.
func TestClient_DynamicUsers_OtherNode(t *testing.T) {
	ci.Parallel(t)
	ctestutil.RequireRoot(t)
	srv, addr, cleanup := testServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, srv.RPC)
	start := func(minID dynamic.UGID) *Client {
		c, stop := TestClient(t, func(c *config.Config) {
			c.Servers = []string{addr}
			c.DynamicUsers = dynamic.PoolConfig{Min: minID, Max: minID + 99}
			c.AllocRunnerFactory = func(conf *config.AllocRunnerConfig) (interfaces.AllocRunner, error) {
				conf.DriverManager = anonymousDrivers{conf.DriverManager}
				return allocrunner.NewAllocRunner(conf)
			}
		})
		t.Cleanup(func() { _ = stop() })
		testutil.WaitForClient(t, srv.RPC, c.NodeID(), "global")
		return c
	}
	old := start(80_000)

	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Count, tg.Networks, tg.Services, job.Constraints = 1, nil, nil, nil
	tg.EphemeralDisk = &structs.EphemeralDisk{SizeMB: 150, Migrate: true}
	task := tg.Tasks[0]
	task.User, task.Services, task.Resources.Networks, task.Constraints = "", nil, nil, nil
	task.Driver, task.Config = "mock_driver", map[string]any{"run_for": "10m"}
	first := testutil.WaitForRunning(t, srv.RPC, job)[0]
	owner := int(old.GetConfig().DynamicIDs.Of(first.ID, task.Name))
	must.Between(t, 80_000, owner, 80_099)
	for _, dir := range []string{"alloc/data", task.Name + "/local"} {
		path := filepath.Join(old.GetConfig().AllocDir, first.ID, dir, "file")
		must.NoError(t, os.WriteFile(path, []byte("kept"), 0o600))
		must.NoError(t, os.Chown(path, owner, owner))
	}

	next := start(90_000)
	var resp structs.NodeDrainUpdateResponse
	must.NoError(t, srv.RPC("Node.UpdateDrain", &structs.NodeUpdateDrainRequest{
		NodeID:        old.NodeID(),
		DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Minute}},
		WriteRequest:  structs.WriteRequest{Region: "global"},
	}, &resp))
	var second interfaces.AllocRunner
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		for _, ar := range next.getAllocRunners() {
			second = ar
			return ar.AllocState().ClientStatus == structs.AllocClientStatusRunning
		}
		return false
	}), wait.Timeout(time.Minute), wait.Gap(50*time.Millisecond)))
	owner = int(next.GetConfig().DynamicIDs.Of(second.Alloc().ID, task.Name))
	must.Between(t, 90_000, owner, 90_099)
	for _, dir := range []string{"alloc/data", task.Name + "/local"} {
		path := filepath.Join(next.GetConfig().AllocDir, second.Alloc().ID, dir, "file")
		data, err := os.ReadFile(path)
		must.NoError(t, err)
		must.Eq(t, "kept", string(data))
		fi, err := os.Lstat(path)
		must.NoError(t, err)
		must.Eq(t, uint32(owner), fi.Sys().(*syscall.Stat_t).Uid)
	}
}
