// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
)

var testAllocs atomic.Int64

// testSpec returns a VM that a fake host can start.
func testSpec(t testing.TB) *virt.Spec {
	disk := filepath.Join(t.TempDir(), "root.raw")
	must.NoError(t, writeFile(disk, "content"))
	alloc := fmt.Sprintf("00000000-0000-4000-8000-%012d", testAllocs.Add(1))
	return &virt.Spec{
		ID:    virt.NewVMID(alloc, "web"),
		Owner: virt.Owner{NodeID: "node-1", Namespace: "default", JobID: "job", AllocID: alloc, Task: "web", Start: alloc + "/web/1"},
		VCPUs: 2, CPU: virt.CPU{Weight: 100}, MemoryBytes: 256 << 20, LimitBytes: 512 << 20,
		Firmware: virt.FirmwareUEFI,
		Disks:    []virt.Disk{{Name: "root", Path: disk, Format: formatRaw}},
	}
}

// testRunDir is shorter than t.TempDir, because the path of a socket has a limit.
func testRunDir(t testing.TB) string {
	dir, err := os.MkdirTemp("", "vm")
	must.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "run")
}

// TestContract_FakeHost runs the contract against a host in memory, so that it
// also runs where no VM can start. The same tests with a real host are in
// hypervisor_host_test.go.
func TestContract_FakeHost(t *testing.T) {
	virttest.RunHypervisorTests(t, func(t testing.TB) *virttest.Host {
		f := newFakeHost(t)
		runDir := testRunDir(t)
		return &virttest.Host{
			Hypervisor: f.hypervisor(runDir),
			NewSpec:    testSpec,
			NewAgentSpec: func(t testing.TB) *virt.Spec {
				spec := testSpec(t)
				spec.GuestAgent = true
				return spec
			},
			NewBrokenSpec: func(t testing.TB) *virt.Spec {
				spec := testSpec(t)
				spec.Disks[0].Path += ".missing"
				return spec
			},
			Timeout: 5 * time.Second,
			Alive:   func(_ testing.TB, id virt.VMID) bool { return f.alive(string(id)) },
			Hang:    func(testing.TB) func() { return f.hang(all) },
			Lose: func(testing.TB) func() {
				f.stop()
				return f.daemon.start
			},
			Reboot: func(testing.TB) { f.reboot(runDir) },
			Skip:   map[string]string{"console_ends_with_the_vm": "its guests have no console"},
		}
	})
}
