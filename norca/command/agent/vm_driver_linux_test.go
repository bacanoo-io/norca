// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
)

// The vm driver is in the agent, and gets its settings from the file of the agent.
func TestAgent_VMDriverConfig(t *testing.T) {
	ci.Parallel(t)

	try := func(text string) error {
		file := filepath.Join(t.TempDir(), "agent.hcl")
		must.NoError(t, os.WriteFile(file, []byte(text), 0o600))
		c, err := ParseConfigFile(file)
		must.NoError(t, err)
		return (&Agent{config: c, logger: testlog.HCLogger(t)}).setupPlugins()
	}
	must.NoError(t, try(``))
	must.NoError(t, try(`plugin "vm" {}`))
	must.NoError(t, try(`
plugin "vm" {
  config {
    enabled = true
    pool "local" {
      path       = "/var/lib/norca-vms"
      reserved   = "5%"
      overcommit = 2
    }
    pool "fast" { path = "/srv/vms" }
    image_cache {
      pool     = "fast"
      max_size = "100GiB"
    }
  }
}`))
	must.ErrorContains(t, try(`plugin "vm" { config { enabled = true } }`), "a pool is needed")
	must.ErrorContains(t, try(`plugin "vm" { config { enable = true } }`), "enable")
	must.ErrorContains(t, try(`
plugin "vm" {
  config {
    enabled = true
    pool "local" { path = "/var/lib/norca-vms" }
    image_cache { pool = "fast" }
  }
}`), `there is no pool "fast"`)
}
