// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/drivers/vm/hostnet"
	"github.com/bacanoo-io/norca/norca/drivers/vm/qemu"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// makeRunDir makes the directory that has a directory for each allocation. The user of the
// VMs passes it on the way to a seed disk, and nobody but root can list it.
func makeRunDir(dir string) error {
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return err
	}
	return os.Chmod(dir, 0o711) // whatever the umask is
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

// daemon is a hypervisor that needs a daemon on the host.
type daemon interface {
	virt.Hypervisor
	Group(ctx context.Context) (int, error)
	Close()
}

// openHost does not wait for the daemon, see Host.
func openHost(c *Config, log hclog.Logger) (*Host, error) {
	hypervisor, err := newHypervisor(c, filepath.Join(runDir, "qemu"), log)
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

// newHypervisor says that this build has no hypervisor yet.
func newHypervisor(*Config, string, hclog.Logger) (daemon, error) {
	return nil, errors.New("this build has no hypervisor for VMs")
}
