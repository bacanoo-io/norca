// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package cgutil

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// holdTest is a manager with a cgroup parent of its own, and what it logs.
type holdTest struct {
	t      *testing.T
	parent string // the absolute path
	m      CpusetManager
	log    *bytes.Buffer
}

func newHoldTest(t *testing.T) *holdTest {
	testutil.CgroupsCompatibleV2(t)
	testutil.MinimumCores(t, 2)

	name := "norcatest-" + uuid.Short()
	h := &holdTest{t: t, parent: filepath.Join(CgroupRoot, name), log: new(bytes.Buffer)}
	t.Cleanup(func() {
		must.Wait(t, waitFor(func() error { return removeTree(h.parent) }))
	})
	h.m = h.newManager()
	return h
}

func (h *holdTest) newManager() CpusetManager {
	logger := hclog.New(&hclog.LoggerOptions{Output: h.log, Level: hclog.Info})
	m, err := newCpusetManagerV2(filepath.Base(h.parent), systemCores, nil, logger)
	must.NoError(h.t, err)
	return m
}

// addTask gives the manager an allocation with one task and sets limits as a driver does. It
// returns the allocation and the cgroup of its task.
func (h *holdTest) addTask() (*structs.Allocation, string) {
	alloc := mock.Alloc()
	h.m.AddAlloc(alloc)
	dir := filepath.Join(h.parent, makeScope(makeID(alloc.ID, "web")))
	h.write(filepath.Join(dir, "memory.max"), "67108864")
	h.write(filepath.Join(dir, "cpu.weight"), "50")
	h.write(filepath.Join(dir, "pids.max"), "77")
	return alloc, dir
}

// run starts a process in the cgroup.
func (h *holdTest) run(dir string) {
	cmd := exec.Command("sleep", "1000")
	must.NoError(h.t, cmd.Start())
	h.t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	h.write(filepath.Join(dir, "cgroup.procs"), strconv.Itoa(cmd.Process.Pid))
}

func (h *holdTest) write(file, value string) {
	h.t.Helper()
	must.NoError(h.t, os.WriteFile(file, []byte(value), 0o644))
}

func (h *holdTest) read(file string) string {
	h.t.Helper()
	b, err := os.ReadFile(file)
	must.NoError(h.t, err)
	return strings.TrimSpace(string(b))
}

func (h *holdTest) limitsAre(dir, memory, weight, pids string) {
	h.t.Helper()
	must.Eq(h.t, memory, h.read(filepath.Join(dir, "memory.max")))
	must.Eq(h.t, weight, h.read(filepath.Join(dir, "cpu.weight")))
	must.Eq(h.t, pids, h.read(filepath.Join(dir, "pids.max")))
}

// turnOff does what systemd does with a slice when its last unit ends: it turns off each
// controller that no unit needs, and goes on when one cannot be turned off.
func (h *holdTest) turnOff() {
	for _, controller := range taskControllers {
		_ = os.WriteFile(filepath.Join(h.parent, "cgroup.subtree_control"), []byte("-"+controller), 0o644)
	}
}

// turnOn is the start of the next unit.
func (h *holdTest) turnOn() {
	for _, controller := range taskControllers {
		h.write(filepath.Join(h.parent, "cgroup.subtree_control"), "+"+controller)
	}
}

// waitFor calls f until it returns no error.
func waitFor(f func() error) *wait.Constraint {
	return wait.InitialSuccess(wait.ErrorFunc(f), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond))
}

// removeTree removes a cgroup and those below it.
func removeTree(dir string) error {
	children, err := filepath.Glob(filepath.Join(dir, "*", "cgroup.procs"))
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := removeTree(filepath.Dir(child)); err != nil {
			return err
		}
	}
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func TestCpusetManager_V2_LimitsStay(t *testing.T) {
	h := newHoldTest(t)
	_, dir := h.addTask()

	h.turnOff()
	h.turnOn()
	h.limitsAre(dir, "67108864", "50", "77")
	must.Eq(t, "0-1", h.read(filepath.Join(dir, "cpuset.cpus")))
	must.Eq(t, "", h.log.String())
}

// The limits also stay without an agent, and the next agent takes over what it finds.
func TestCpusetManager_V2_LimitsStay_NewAgent(t *testing.T) {
	h := newHoldTest(t)
	alloc, dir := h.addTask()
	h.run(dir)

	h.m = h.newManager()
	h.turnOff()
	h.turnOn()
	h.m.AddAlloc(alloc)
	h.limitsAre(dir, "67108864", "50", "77")

	// With the hold in place nothing was lost, so no cgroup of a task is read.
	h.write(filepath.Join(dir, "cpuset.cpus"), "0")
	h.m.AddAlloc(mock.Alloc())
	must.Eq(t, "", h.log.String())
}

// The end of an allocation leaves the group that holds the controllers.
func TestCpusetManager_V2_LimitsStay_AfterRemove(t *testing.T) {
	h := newHoldTest(t)
	ended, _ := h.addTask()
	_, dir := h.addTask()

	h.m.RemoveAlloc(ended.ID)
	h.turnOff()
	h.turnOn()
	h.limitsAre(dir, "67108864", "50", "77")
}

// When something removed the group that holds the controllers, each change of the
// allocations and each start of a task makes it again.
func TestCpusetManager_V2_HoldsAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(h *holdTest, alloc *structs.Allocation)
	}{
		{name: "allocation added", do: func(h *holdTest, _ *structs.Allocation) { h.m.AddAlloc(mock.Alloc()) }},
		{name: "allocation removed", do: func(h *holdTest, _ *structs.Allocation) { h.m.RemoveAlloc(uuid.Generate()) }},
		{name: "task started", do: func(h *holdTest, alloc *structs.Allocation) {
			ctx, cancel := context.WithTimeout(h.t.Context(), 10*time.Second)
			defer cancel()
			_, err := h.m.CgroupPathFor(alloc.ID, "web")(ctx)
			must.NoError(h.t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHoldTest(t)
			alloc, dir := h.addTask()
			h.run(dir)
			must.NoError(t, os.Remove(filepath.Join(h.parent, controllerHold)))

			tc.do(h, alloc)
			h.turnOff()
			h.turnOn()
			h.limitsAre(dir, "67108864", "50", "77")
			must.Eq(t, "", h.log.String()) // nothing was lost meanwhile
		})
	}
}

// When the controllers were off for a while, the log names the running tasks that lost
// their limits, once.
func TestCpusetManager_V2_LostLimitsLogged(t *testing.T) {
	h := newHoldTest(t)
	running, dir := h.addTask()
	h.run(dir)
	waiting, _ := h.addTask() // no process: its limits are still to be set

	must.NoError(t, os.Remove(filepath.Join(h.parent, controllerHold)))
	h.turnOff()
	h.turnOn()
	h.limitsAre(dir, "max", "100", "max")

	h.m.AddAlloc(mock.Alloc())
	must.StrContains(t, h.log.String(), "[WARN]")
	must.StrContains(t, h.log.String(), running.ID)
	must.StrNotContains(t, h.log.String(), waiting.ID)

	h.log.Reset()
	h.m.AddAlloc(mock.Alloc())
	must.Eq(t, "", h.log.String())
}

// Without the controllers in the cgroup of a task its files are missing.
func TestCpusetManager_V2_LostLimitsLogged_StillOff(t *testing.T) {
	h := newHoldTest(t)
	running, dir := h.addTask()
	h.run(dir)
	must.NoError(t, os.Remove(filepath.Join(h.parent, controllerHold)))
	h.turnOff()

	h.m.RemoveAlloc(uuid.Generate())
	must.StrContains(t, h.log.String(), running.ID)
	h.turnOff()
	must.Eq(t, "0-1", h.read(filepath.Join(dir, "cpuset.cpus")))
}

// A parent that is a cgroup with processes cannot have controllers for its children. The
// log says so once, and not at each allocation, and names the tasks without limits.
func TestCpusetManager_V2_HoldFails(t *testing.T) {
	h := newHoldTest(t)
	running, dir := h.addTask()
	h.run(dir)
	must.NoError(t, os.Remove(filepath.Join(h.parent, controllerHold)))
	control := filepath.Join(h.parent, "cgroup.subtree_control")
	for controller := range strings.FieldsSeq(h.read(control)) {
		h.write(control, "-"+controller)
	}
	h.run(h.parent)

	h.m.RemoveAlloc(uuid.Generate())
	h.m.RemoveAlloc(uuid.Generate())
	log := h.log.String()
	must.Eq(t, 1, strings.Count(log, "cannot keep the cgroup controllers on"))
	must.StrContains(t, log, h.parent)
	must.Eq(t, 1, strings.Count(log, "lost their limits"))
	must.StrContains(t, log, running.ID)
}

func TestMemoryLimitGone(t *testing.T) {
	testutil.CgroupsCompatibleV2(t)

	for _, tc := range []struct {
		name  string
		files map[string]string
		exp   bool
	}{
		{name: "limit", files: map[string]string{"cgroup.procs": "", "memory.max": "67108864\n"}},
		{name: "no limit", files: map[string]string{"cgroup.procs": "", "memory.max": "max\n"}, exp: true},
		{name: "no memory controller", files: map[string]string{"cgroup.procs": ""}, exp: true},
		{name: "no cgroup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				must.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
			}
			must.Eq(t, tc.exp, MemoryLimitGone(dir))
		})
	}
	must.False(t, MemoryLimitGone(""))
}
