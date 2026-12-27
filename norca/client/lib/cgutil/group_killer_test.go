// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package cgutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/opencontainers/cgroups"
	"github.com/shoenig/test/must"
)

// Every process of the group is killed, but the executor. It needs nothing of the host than
// the parent of the group: init.scope is there with systemd only.
func TestGroupKiller_V2(t *testing.T) {
	ci.Parallel(t)
	if !UseV2 || syscall.Geteuid() != 0 {
		t.Skip("needs root and cgroups v2")
	}
	parent := filepath.Join("/", "test-"+uuid.Short())
	group := filepath.Join(parent, "a.web.scope")
	must.NoError(t, os.MkdirAll(filepath.Join(CgroupRoot, group), 0o755))

	start := func() (*exec.Cmd, <-chan error) {
		cmd := exec.Command("sleep", "60")
		must.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		must.NoError(t, os.WriteFile(filepath.Join(CgroupRoot, group, "cgroup.procs"),
			[]byte(strconv.Itoa(cmd.Process.Pid)), 0o644))
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		return cmd, ended
	}
	executor, executorEnded := start()
	_, first := start()
	_, second := start()

	// the group is killed a second time when the task is destroyed after its stop
	killer := NewGroupKiller(testlog.HCLogger(t), executor.Process.Pid)
	for range 2 {
		must.NoError(t, killer.KillGroup(&cgroups.Cgroup{Path: group}))
	}
	for _, ended := range []<-chan error{first, second} {
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Fatal("a process of the group still runs")
		}
	}
	select {
	case err := <-executorEnded:
		t.Fatalf("the executor ended: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	must.NoError(t, executor.Process.Kill())
	<-executorEnded

	// the group is empty, so the manager of the cpusets can remove it
	must.NoError(t, cgroups.RemovePath(filepath.Join(CgroupRoot, parent)))
}
