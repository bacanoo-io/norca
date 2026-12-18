// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package cgutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// oomTree is a fake /proc and cgroup root for the OOM kill count.
type oomTree struct {
	proc, cgroup string
}

func newOOMTree(t *testing.T) oomTree {
	dir := t.TempDir()
	return oomTree{proc: filepath.Join(dir, "proc"), cgroup: filepath.Join(dir, "cgroup")}
}

func (o oomTree) write(t *testing.T, path, content string) {
	t.Helper()
	must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func (o oomTree) procCgroup(t *testing.T, pid, content string) {
	o.write(t, filepath.Join(o.proc, pid, "cgroup"), content)
}

func TestOOMKills_V2(t *testing.T) {
	ci.Parallel(t)

	tree := newOOMTree(t)
	scope := "/nomad.slice/a1.web.scope"
	tree.procCgroup(t, "self", "0::/system.slice/norca.service\n")
	tree.procCgroup(t, "42", "0::"+scope+"\n")
	events := filepath.Join(tree.cgroup, scope, "memory.events")

	// a restart reuses the scope: two kills of the earlier run are counted
	tree.write(t, events, "low 0\nhigh 0\nmax 4\noom 2\noom_kill 2\n")
	o := watchOOMKills(tree.proc, tree.cgroup, true, 42)
	must.NotNil(t, o)
	must.False(t, o.Killed())

	tree.write(t, events, "low 0\nhigh 0\nmax 9\noom 3\noom_kill 3\n")
	must.True(t, o.Killed())
}

func TestOOMKills_V1(t *testing.T) {
	ci.Parallel(t)

	tree := newOOMTree(t)
	tree.procCgroup(t, "self", "12:memory:/system.slice/norca.service\n11:freezer:/\n")
	tree.procCgroup(t, "42", "12:memory:/nomad/a1-web\n11:freezer:/nomad/a1-web\n")
	control := filepath.Join(tree.cgroup, "memory", "nomad", "a1-web", "memory.oom_control")

	tree.write(t, control, "oom_kill_disable 0\nunder_oom 0\noom_kill 0\n")
	o := watchOOMKills(tree.proc, tree.cgroup, false, 42)
	must.NotNil(t, o)
	must.False(t, o.Killed())

	tree.write(t, control, "oom_kill_disable 0\nunder_oom 0\noom_kill 1\n")
	must.True(t, o.Killed())
}

func TestOOMKills_NoCgroupOfItsOwn(t *testing.T) {
	ci.Parallel(t)

	tree := newOOMTree(t)
	// v1 raw_exec: only a freezer cgroup, the memory cgroup of the agent
	tree.procCgroup(t, "self", "12:memory:/system.slice/norca.service\n11:freezer:/\n")
	tree.procCgroup(t, "42", "12:memory:/system.slice/norca.service\n11:freezer:/nomad/x\n")
	tree.write(t, filepath.Join(tree.cgroup, "memory", "system.slice", "norca.service", "memory.oom_control"), "oom_kill 7\n")

	o := watchOOMKills(tree.proc, tree.cgroup, false, 42)
	must.Nil(t, o)
	must.False(t, o.Killed())

	// a process that is gone, or a cgroup without the count
	must.Nil(t, watchOOMKills(tree.proc, tree.cgroup, false, 43))
	tree.procCgroup(t, "44", "0::/nomad.slice/b.scope\n")
	tree.procCgroup(t, "self", "0::/\n")
	must.Nil(t, watchOOMKills(tree.proc, tree.cgroup, true, 44))
}
