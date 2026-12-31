// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/drivers/vm/hostnet"
	"github.com/bacanoo-io/norca/norca/drivers/vm/qemu"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// makeRunDir makes the directory that has a directory for each allocation. The user of the
// VMs passes it on the way to a seed disk, and nobody but root can list it. The directories
// above it get the same rights if they are made here, whatever the umask is.
func makeRunDir(dir string) error {
	above := filepath.Dir(dir)
	if _, err := os.Stat(above); errors.Is(err, fs.ErrNotExist) {
		if err := makeRunDir(above); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return err
	}
	return os.Chmod(dir, 0o711)
}

// giveToGroup lets the group of the VMs read a file of the agent, when all is in it.
func giveToGroup(file *os.File, group int) error {
	if group < 0 {
		return nil
	}
	if err := file.Chown(-1, group); err != nil {
		return fmt.Errorf("the group of the VMs: %w", err)
	}
	return file.Chmod(0o640)
}

// runDir is in the memory of the host, like the VMs.
const runDir = "/run/norca/vm"

// runningVMs is for a driver that is off. It only reads files of the host.
func runningVMs() ([]virt.VMID, error) { return qemu.Running(filepath.Join(runDir, "qemu")) }

// openHost does not wait for the daemon, see Host.
func openHost(c *Config, log hclog.Logger) (*Host, error) {
	hypervisor, err := qemu.New(qemu.Config{Socket: c.Socket, NodeID: c.NodeID, RunDir: filepath.Join(runDir, "qemu")}, log)
	if err != nil {
		return nil, err
	}
	return &Host{
		Hypervisor: hypervisor,
		Disks:      qemu.NewImages("qemu-img"),
		Network:    hostnet.New(log, filepath.Join(runDir, "network")),
		RunDir:     runDir,
		Group:      hypervisor.Group,
		Close:      hypervisor.Close,
	}, nil
}
