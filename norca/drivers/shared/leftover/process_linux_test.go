// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package leftover

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

func TestParseStat(t *testing.T) {
	ci.Parallel(t)
	const rest = " 1 40 42 0 -1 4194304 90 0 0 0 0 0 0 0 20 0 1 0 123456 2551808 171"
	p, ended, err := parseStat(42, "42 (a) S (b)) S"+rest)
	must.NoError(t, err)
	must.False(t, ended)
	must.Eq(t, status{process: process{pid: 42, started: 123456}, ppid: 1, sid: 42}, p)

	_, ended, err = parseStat(42, "42 (sh) Z"+rest)
	must.NoError(t, err)
	must.True(t, ended)

	_, _, err = parseStat(42, "42 (sh) S 1 40")
	must.Error(t, err)
}

// The path with cgroups v1, or of a cgroup with another name, is not one of the task alone.
func TestTaskCgroup(t *testing.T) {
	ci.Parallel(t)
	start := &drivers.TaskStart{AllocID: "a1", Name: "web", CgroupPath: "/sys/fs/cgroup/norca.slice/a1.web.scope"}
	if cgutil.UseV2 {
		must.Eq(t, start.CgroupPath, TaskCgroup(start))
	} else {
		must.Eq(t, "", TaskCgroup(start))
	}
	for _, path := range []string{"", "/sys/fs/cgroup/norca.slice", "/sys/fs/cgroup/cpuset/nomad/shared", "/sys/fs/cgroup/norca.slice/a2.web.scope"} {
		must.Eq(t, "", TaskCgroup(&drivers.TaskStart{AllocID: "a1", Name: "web", CgroupPath: path}))
	}
}

// Processes that lead to no owner any more are found by the cgroup of the task.
func TestSearch_Stop_Cgroup(t *testing.T) {
	ci.Parallel(t)
	testutil.CgroupsCompatibleV2(t)
	testutil.RequireCgroupsWritable(t)
	dir := filepath.Join(cgutil.CgroupRoot, "testing.slice", cgutil.CgroupScope(uuid.Generate(), "web"))
	must.NoError(t, os.MkdirAll(dir, 0o755))
	t.Cleanup(func() { _ = os.Remove(dir) })

	search := Search{Cgroup: dir, SignalAll: true}
	found, err := search.Stop(context.Background(), testlog.HCLogger(t), time.Second, "")
	must.NoError(t, err)
	must.False(t, found)

	var pids []int
	for range 3 {
		cmd := exec.Command("sleep", "1000")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		must.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		must.NoError(t, os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644))
		pids = append(pids, cmd.Process.Pid)
	}
	must.Len(t, 3, stillThere(t, pids))
	found, err = search.Stop(context.Background(), testlog.HCLogger(t), 0, "")
	must.NoError(t, err)
	must.True(t, found)
	must.SliceEmpty(t, stillThere(t, pids))
	must.DirExists(t, dir) // the next start of the task needs it
}
