// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stats

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/shoenig/test/must"
)

// The failure to count the cores is reported when the rest of the detection works.
func TestInit_CoreCountError(t *testing.T) {
	again := func() error {
		initErr, onceLer = nil, sync.Once{}
		return Init(0)
	}
	t.Cleanup(func() { _ = again() }) // runs after HOST_PROC is as before
	proc := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(proc, "cpuinfo"), nil, 0o600))
	t.Setenv("HOST_PROC", proc)
	must.ErrorContains(t, again(), "failed to detect number of CPU cores")
}
