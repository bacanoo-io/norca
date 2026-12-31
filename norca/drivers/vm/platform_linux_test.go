// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// TestMakeRunDir: the user of the VMs passes each directory on the way to a seed disk, also
// if the agent has a umask that lets nobody in.
func TestMakeRunDir(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	top := t.TempDir()
	mode := func(path string) os.FileMode {
		info, err := os.Stat(filepath.Join(top, path))
		must.NoError(t, err)
		return info.Mode().Perm()
	}
	must.NoError(t, makeRunDir(filepath.Join(top, "norca/vm")))
	must.Eq(t, 0o711, mode("norca"))
	must.Eq(t, 0o711, mode("norca/vm"))

	// Only the last one is certain to belong to the driver.
	must.NoError(t, os.Chmod(filepath.Join(top, "norca"), 0o755))
	must.NoError(t, os.Chmod(filepath.Join(top, "norca/vm"), 0o700))
	must.NoError(t, makeRunDir(filepath.Join(top, "norca/vm")))
	must.Eq(t, 0o755, mode("norca"))
	must.Eq(t, 0o711, mode("norca/vm"))

	must.NoError(t, os.WriteFile(filepath.Join(top, "file"), nil, 0o600))
	must.Error(t, makeRunDir(filepath.Join(top, "file")))
	must.Error(t, makeRunDir(filepath.Join(top, "file/vm")))
}

// TestOpenHost_NoDaemon: the host is open before its daemon answers, and says what is
// missing.
func TestOpenHost_NoDaemon(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "none")
	host, err := openHost(&Config{NodeID: "node", Socket: socket}, hclog.NewNullLogger())
	must.NoError(t, err)
	defer host.Close()
	_, err = host.Hypervisor.Capabilities(t.Context())
	must.ErrorContains(t, err, socket)
	_, err = host.Hypervisor.(virt.OtherNodes).ListOthers(t.Context())
	must.ErrorContains(t, err, socket)
	_, err = host.Group(t.Context())
	must.ErrorContains(t, err, socket)
}
