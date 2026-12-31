// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"errors"
	"fmt"
	"os"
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

// openHost says that this build has no hypervisor yet.
func openHost(*Config) (*Host, error) { return nil, errors.New("this build has no hypervisor for VMs") }
