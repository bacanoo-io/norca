// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/allocwatcher"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/client/lib/cpustats"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/catalog"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// dynamicNode is what the allocations of a client share, and what is left of it when it ends:
// the state and the directories.
type dynamicNode struct {
	t        *testing.T
	db       cstate.StateDB
	allocDir string
	ids      *dynamic.IDs
	cpusets  cgutil.CpusetManager // none if nil
	exec2    drivers.DriverPlugin // the drivers of the tests if nil
}

func newDynamicNode(t *testing.T) *dynamicNode {
	ctestutil.RequireRoot(t)
	n := &dynamicNode{t: t, db: cstate.NewMemDB(hclog.NewNullLogger()), allocDir: t.TempDir()}
	must.NoError(t, os.Chmod(filepath.Dir(n.allocDir), 0o755)) // the users of the tasks go through it
	n.restart()
	return n
}

// restart gives the node the dynamic users that the next client finds.
func (n *dynamicNode) restart() {
	n.t.Helper()
	n.ids = dynamic.NewIDs(dynamic.PoolConfig{Min: 80_000, Max: 80_009}, n.db, "boot", testlog.HCLogger(n.t))
	records, err := n.db.GetDynamicUsers()
	must.NoError(n.t, err)
	n.ids.Load(records)
}

// stickyAlloc returns an allocation with the tasks, which name no user, and a disk whose data
// goes to the next allocation.
func stickyAlloc(tasks ...string) *structs.Allocation {
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.EphemeralDisk = &structs.EphemeralDisk{SizeMB: 10, Sticky: true}
	tg.Services, tg.Networks, alloc.AllocatedResources.Shared.Networks = nil, nil, nil
	web := tg.Tasks[0]
	web.Services, web.User = nil, ""
	web.Driver, web.Config = "mock_driver", map[string]any{"run_for": "1h"}
	web.Identity = &structs.WorkloadIdentity{File: true}
	web.RestartPolicy = &structs.RestartPolicy{Mode: structs.RestartPolicyModeFail}
	tg.Tasks, alloc.SignedIdentities = nil, make(map[string]string)
	resources := alloc.AllocatedResources.Tasks["web"]
	resources.Networks = nil
	alloc.AllocatedResources.Tasks = make(map[string]*structs.AllocatedTaskResources)
	for _, name := range tasks {
		task := web.Copy()
		task.Name = name
		tg.Tasks = append(tg.Tasks, task)
		alloc.AllocatedResources.Tasks[name] = resources.Copy()
		alloc.SignedIdentities[name] = "token"
	}
	return alloc
}

// successor returns an allocation that replaces prev on the node, with the same job.
func successor(prev *structs.Allocation) *structs.Allocation {
	alloc := prev.Copy()
	alloc.ID, alloc.PreviousAllocation = uuid.Generate(), prev.ID
	alloc.DesiredStatus, alloc.ClientStatus = structs.AllocDesiredStatusRun, structs.AllocClientStatusPending
	return alloc
}

// runner returns the runner of the allocation, which takes over the data of prev, if any.
func (n *dynamicNode) runner(alloc *structs.Allocation, prev *allocRunner) *allocRunner {
	n.t.Helper()
	conf, cleanup := testAllocRunnerConfig(n.t, alloc)
	n.t.Cleanup(cleanup)
	conf.ClientConfig.AllocDir, conf.ClientConfig.DynamicIDs, conf.StateDB = n.allocDir, n.ids, n.db
	conf.ClientConfig.APIListenerRegistrar = closingRegistrar{}
	if n.cpusets != nil {
		conf.CpusetManager = n.cpusets
	}
	if n.exec2 != nil {
		conf.DriverManager = &oneDriver{Manager: conf.DriverManager, driver: n.exec2}
	}
	conf.DriverManager = &lookingDrivers{Manager: conf.DriverManager, caps: func(c *drivers.Capabilities) { c.DynamicWorkloadUsers = true }}
	if prev != nil {
		conf.PrevAllocWatcher, conf.PrevAllocMigrator = allocwatcher.NewAllocWatcher(allocwatcher.Config{
			Alloc: alloc, PreviousRunner: prev, Config: conf.ClientConfig, Logger: conf.Logger,
		})
	}
	ar, err := NewAllocRunner(conf)
	must.NoError(n.t, err)
	n.t.Cleanup(func() {
		if n.t.Failed() {
			n.t.Log("events of ", alloc.ID, ": ", events(ar))
		}
		destroy(ar)
	})
	return ar.(*allocRunner)
}

// oneDriver gives the driver for all tasks.
type oneDriver struct {
	drivermanager.Manager
	driver drivers.DriverPlugin
}

func (m *oneDriver) Dispense(string) (drivers.DriverPlugin, error) { return m.driver, nil }

// events returns what happened to the task web.
func events(ar interfaces.AllocRunner) (text string) {
	for _, event := range ar.AllocState().TaskStates["web"].Events {
		text += event.Type + ": " + event.DisplayMessage + event.Message + "\n"
	}
	return text
}

// closingRegistrar closes the sockets of the tasks when the client ends, as the HTTP server does.
type closingRegistrar struct{}

func (closingRegistrar) Serve(ctx context.Context, ln net.Listener) error {
	<-ctx.Done()
	return ln.Close()
}

// start runs the allocation until its tasks run.
func (n *dynamicNode) start(alloc *structs.Allocation, prev *allocRunner) *allocRunner {
	n.t.Helper()
	must.NoError(n.t, n.db.PutAllocation(alloc))
	ar := n.runner(alloc, prev)
	go ar.Run()
	WaitForClientState(n.t, ar, structs.AllocClientStatusRunning)
	return ar
}

// stop ends the tasks of the allocation, as the servers do for one that is replaced.
func (n *dynamicNode) stop(ar *allocRunner) {
	n.t.Helper()
	update := ar.Alloc().Copy()
	update.DesiredStatus = structs.AllocDesiredStatusStop
	update.AllocModifyIndex++
	ar.Update(update)
	<-ar.EndedCh()
}

func (n *dynamicNode) path(ar *allocRunner, path string) string {
	return filepath.Join(n.allocDir, ar.id, path)
}

// write makes a file that only its owner, the user of the task, can read.
func (n *dynamicNode) write(ar *allocRunner, path, task string) {
	n.t.Helper()
	id := int(n.ids.Of(ar.id, task))
	must.Positive(n.t, id)
	must.NoError(n.t, os.WriteFile(n.path(ar, path), []byte(task), 0o600))
	must.NoError(n.t, os.Chown(n.path(ar, path), id, id))
}

// ownedBy checks that the file is there and belongs to the user of the task.
func (n *dynamicNode) ownedBy(ar *allocRunner, path, task string) {
	n.t.Helper()
	fi, err := os.Lstat(n.path(ar, path))
	must.NoError(n.t, err)
	must.Eq(n.t, uint32(n.ids.Of(ar.id, task)), fi.Sys().(*syscall.Stat_t).Uid, must.Sprint(path))
}

// The successor takes over the users with the data, also those of tasks that its version does
// not have, or runs with a named user. The version before finds all its files again.
func TestAllocRunner_DynamicUsers_Sticky(t *testing.T) {
	ci.Parallel(t)
	n := newDynamicNode(t)
	first := n.start(stickyAlloc("web", "db", "cron"), nil)
	n.ownedBy(first, "web/secrets/norca_token", "web")
	n.write(first, "web/local/cache", "web")
	n.write(first, "alloc/data/db", "db")
	n.write(first, "alloc/data/cron", "cron")
	web, db, cron := n.ids.Of(first.id, "web"), n.ids.Of(first.id, "db"), n.ids.Of(first.id, "cron")
	must.NotEq(t, web, db)
	n.stop(first)
	must.Eq(t, web, n.ids.Of(first.id, "web"), must.Sprint("the end of the tasks does not free the user"))

	changed := successor(stickyAlloc("db", "web", "added"))
	changed.PreviousAllocation = first.id
	changed.Job.TaskGroups[0].Tasks[0].User = "nobody"
	second := n.start(changed, first)
	must.Eq(t, web, n.ids.Of(second.id, "web"))
	n.ownedBy(second, "web/local/cache", "web")
	n.ownedBy(second, "web/secrets/norca_token", "web")
	must.SliceNotContains(t, []dynamic.UGID{0, web, db, cron}, n.ids.Of(second.id, "added"))
	n.stop(second)

	rollback := successor(first.Alloc())
	rollback.PreviousAllocation = second.id
	third := n.start(rollback, second)
	n.ownedBy(third, "web/local/cache", "web")
	n.ownedBy(third, "alloc/data/db", "db")
	n.ownedBy(third, "alloc/data/cron", "cron")
	must.Eq(t, db, n.ids.Of(third.id, "db"))

	// The users are free with the last directory that has files of them
	destroy(first)
	destroy(second)
	n.ownedBy(third, "alloc/data/db", "db")
	destroy(third)
	records, err := n.db.GetDynamicUsers()
	must.NoError(t, err)
	must.MapEmpty(t, records)
}

// Without the data the successor gets a user of its own, and no other allocation gets one that
// files of an ended allocation belong to.
func TestAllocRunner_DynamicUsers_NotSticky(t *testing.T) {
	ci.Parallel(t)
	n := newDynamicNode(t)
	alloc := stickyAlloc("web")
	alloc.Job.TaskGroups[0].EphemeralDisk.Sticky = false
	first := n.start(alloc, nil)
	n.stop(first)
	second := n.start(successor(alloc), first)
	must.NotEq(t, n.ids.Of(first.id, "web"), n.ids.Of(second.id, "web"))
}

// notMigrated returns the message of the event that says why the data did not come.
func notMigrated(ar *allocRunner) string {
	for _, event := range ar.AllocState().TaskStates["web"].Events {
		if event.Type == structs.TaskPreviousDataNotMigrated {
			return event.Message
		}
	}
	return ""
}

// Only one allocation gets the data and the users.
func TestAllocRunner_DynamicUsers_SecondSuccessor(t *testing.T) {
	ci.Parallel(t)
	n := newDynamicNode(t)
	first := n.start(stickyAlloc("web"), nil)
	n.write(first, "web/local/cache", "web")
	n.stop(first)
	second := n.start(successor(first.Alloc()), first)
	third := n.start(successor(first.Alloc()), first)
	must.NotEq(t, n.ids.Of(second.id, "web"), n.ids.Of(third.id, "web"))
	must.StrContains(t, notMigrated(third), second.id)
	must.FileNotExists(t, n.path(third, "web/local/cache"))
	n.ownedBy(second, "web/local/cache", "web")
}

// A process that could not be stopped may still write the data, so it stays, and its user with
// it.
func TestAllocRunner_DynamicUsers_ProcessesLeft(t *testing.T) {
	ci.Parallel(t)
	n := newDynamicNode(t)
	first := n.start(stickyAlloc("web"), nil)
	n.write(first, "web/local/cache", "web")
	n.ids.MarkLeft(first.id)
	n.stop(first)
	second := n.start(successor(first.Alloc()), first)
	must.NotEq(t, n.ids.Of(first.id, "web"), n.ids.Of(second.id, "web"))
	must.StrContains(t, notMigrated(second), "could not be stopped")
	must.FileNotExists(t, n.path(second, "web/local/cache"))
	must.FileExists(t, n.path(first, "web/local/cache"))
}

// Without a free user the allocation fails, and says why.
func TestAllocRunner_DynamicUsers_NoneFree(t *testing.T) {
	ci.Parallel(t)
	n := newDynamicNode(t)
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		must.NoError(t, n.ids.Assign("other", name))
	}
	ar := n.runner(stickyAlloc("web"), nil)
	go ar.Run()
	WaitForClientState(t, ar, structs.AllocClientStatusFailed)
	must.StrContains(t, events(ar), "80000-80009")
}

// lastWrites stops to save when the client has ended.
type lastWrites struct {
	cstate.StateDB
	writes int // left before the end
}

var errEnded = errors.New("the client has ended")

func (s *lastWrites) PutDynamicUsers(allocID string, r *dynamic.Record) error {
	if s.writes == 0 {
		return errEnded
	}
	s.writes--
	return s.StateDB.PutDynamicUsers(allocID, r)
}

// The client can end at each step of a takeover. The servers send the successor again, as no
// task of it had started, and it gets the same users and all data.
func TestAllocRunner_DynamicUsers_ClientEnds(t *testing.T) {
	ci.Parallel(t)
	const saveOld, saveNew = 1, 2
	for _, step := range []struct {
		name   string
		writes int
		move   []string // what is moved then
		assign bool
		gone   bool // the old allocation is collected before the client starts again
	}{
		{name: "nothing is saved"},
		{name: "the old allocation is saved", writes: saveOld},
		{name: "both are saved", writes: saveNew},
		{name: "the shared data is moved", writes: saveNew, move: []string{"alloc/data"}},
		{name: "all data is moved", writes: saveNew, move: []string{"alloc/data", "web/local"}},
		{name: "a new task has a user", writes: saveNew, move: []string{"alloc/data", "web/local"}, assign: true},
		{name: "the old allocation is collected", writes: saveNew, move: []string{"alloc/data", "web/local"}, gone: true},
	} {
		t.Run(step.name, func(t *testing.T) {
			ci.Parallel(t)
			n := newDynamicNode(t)
			first := n.start(stickyAlloc("web"), nil)
			n.write(first, "web/local/cache", "web")
			n.write(first, "alloc/data/db", "web")
			web := n.ids.Of(first.id, "web")
			n.stop(first)

			alloc := successor(stickyAlloc("web", "added"))
			alloc.PreviousAllocation = first.id
			if step.writes > 0 {
				ending := &lastWrites{StateDB: n.db, writes: step.writes}
				ids := dynamic.NewIDs(dynamic.PoolConfig{Min: 80_000, Max: 80_009}, ending, "boot", testlog.HCLogger(t))
				records, err := n.db.GetDynamicUsers()
				must.NoError(t, err)
				ids.Load(records)
				err = ids.Take(first.id, alloc.ID)
				must.Eq(t, step.writes < saveNew, errors.Is(err, errEnded))
				must.NoError(t, allocdir.NewAllocDir(testlog.HCLogger(t), n.allocDir, alloc.ID).Build())
				for _, dir := range step.move {
					to := filepath.Join(n.allocDir, alloc.ID, dir)
					must.NoError(t, os.MkdirAll(filepath.Dir(to), 0o777))
					_ = os.Remove(to)
					must.NoError(t, os.Rename(n.path(first, dir), to))
				}
				if step.assign {
					ending.writes = 1
					must.NoError(t, ids.Assign(alloc.ID, "web", "added"))
				}
			}

			n.restart()
			must.Eq(t, web, n.ids.Of(first.id, "web"))
			restored := n.runner(first.Alloc(), nil)
			must.NoError(t, restored.Restore())
			go restored.Run()
			if step.gone {
				destroy(restored)
				restored = nil
			}
			second := n.start(alloc, restored)
			must.Eq(t, web, n.ids.Of(second.id, "web"))
			n.ownedBy(second, "web/local/cache", "web")
			n.ownedBy(second, "alloc/data/db", "web")
			n.ownedBy(second, "web/secrets/norca_token", "web")

			// It ends once more, now with a running task
			added := n.ids.Of(second.id, "added")
			second.Shutdown()
			<-second.ShutdownCh()
			n.restart()
			again := n.runner(second.Alloc(), nil)
			must.NoError(t, again.Restore())
			go again.Run()
			time.Sleep(50 * time.Millisecond)
			must.Eq(t, web, n.ids.Of(second.id, "web"))
			must.Eq(t, added, n.ids.Of(second.id, "added"))
		})
	}
}

// An update of a real task without a user, with files that only their owner can read.
func TestAllocRunner_DynamicUsers_Exec2(t *testing.T) {
	ci.Parallel(t)
	if !cgutil.UseV2 {
		t.Skip("exec2 needs cgroups v2")
	}
	n := newDynamicNode(t)
	cores, err := cgutil.GetCPUsFromCgroup("/")
	must.NoError(t, err)
	n.cpusets, err = cgutil.InitCPUSetManager("", cores, nil, testlog.HCLogger(t))
	must.NoError(t, err)
	n.cpusets.Init()
	plugin, err := catalog.TestPluginLoader(t).Dispense("exec2", base.PluginTypeDriver, &base.AgentConfig{
		Driver: &base.ClientDriverConfig{Compute: cpustats.Compute{TotalCompute: 4_000, NumCores: 2}},
	}, testlog.HCLogger(t))
	must.NoError(t, err)
	n.exec2 = plugin.Plugin().(drivers.DriverPlugin)
	version := func(script string) *structs.Allocation {
		alloc := stickyAlloc("web")
		task := alloc.Job.TaskGroups[0].Tasks[0]
		task.Driver, task.Config = "exec2", map[string]any{"command": "/bin/sh", "args": []string{"-c", script}}
		return alloc
	}
	read := func(ar *allocRunner, path, want string) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			data, err := os.ReadFile(n.path(ar, path))
			if err == nil && string(data) != want {
				err = fmt.Errorf("%s has %q", path, data)
			}
			return err
		}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
	}

	first := n.start(version(`umask 077; echo first > "$NORCA_ALLOC_DIR/data/own"; echo first > "$NORCA_TASK_DIR/own"; exec sleep 1h`), nil)
	read(first, "web/local/own", "first\n")
	fi, err := os.Stat(n.path(first, "web/local/own"))
	must.NoError(t, err)
	must.Eq(t, 0o600, fi.Mode().Perm())
	n.ownedBy(first, "web/local/own", "web")
	n.ownedBy(first, "web/secrets/norca_token", "web")
	n.ownedBy(first, "web/secrets/api.sock", "web")
	n.stop(first)

	next := version(`umask 077; for f in "$NORCA_ALLOC_DIR/data/own" "$NORCA_TASK_DIR/own"; do cat "$f" && echo second >> "$f"; done; cat "$NORCA_SECRETS_DIR/norca_token"; exec sleep 1h`)
	next.PreviousAllocation = first.id
	second := n.start(next, first)
	read(second, "web/local/own", "first\nsecond\n")
	read(second, "alloc/data/own", "first\nsecond\n")
	must.Eq(t, n.ids.Of(first.id, "web"), n.ids.Of(second.id, "web"))
}
