// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"path/filepath"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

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
