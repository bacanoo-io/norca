// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

func TestContract(t *testing.T) {
	RunHypervisorTests(t, func(*testing.T) *Host {
		f := New()
		n := 0
		return &Host{
			Hypervisor: f,
			NewSpec: func(*testing.T) *virt.Spec {
				n++
				return newSpec(fmt.Sprintf("vm%d", n))
			},
			Timeout: 5 * time.Second,
			Hang: func(*testing.T) func() {
				var releases []func()
				for call := range f.known {
					releases = append(releases, f.Hang(call))
				}
				return func() {
					for _, release := range releases {
						release()
					}
				}
			},
			Lose: func(*testing.T) func() {
				f.Lose()
				return f.Return
			},
		}
	})
}

const alloc = "8f2c1a9e-5b7d-4c3e-9a10-6d4e2b8f7c55"

func newSpec(task string) *virt.Spec {
	return &virt.Spec{
		ID: virt.NewVMID(alloc, task),
		Owner: virt.Owner{
			NodeID: "node", Namespace: "default", JobID: "job", AllocID: alloc, Task: task, Start: alloc + "/" + task + "/1",
		},
		VCPUs:       2,
		CPU:         virt.CPU{Weight: 1000, Shared: []int{0, 1}},
		MemoryBytes: 512 * virt.MiB,
		LimitBytes:  1 * virt.GiB,
		Firmware:    virt.FirmwareUEFI,
		Disks:       []virt.Disk{{Name: "root", Path: "root.disk", Format: "qcow2"}},
		Cards:       []virt.Card{{Name: "main", Device: "card0", MAC: "02:00:00:00:00:02", MTU: 1500}},
		GuestAgent:  true,
		Options:     map[string]string{"machine": "fake-2.0"},
	}
}
