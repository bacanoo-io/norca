// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// A junction leads to another directory, as a symbolic link does, and needs no
// rights.
func TestCollect_RefusesJunctions(t *testing.T) {
	ci.Parallel(t)
	dir, host := taskDir(t, map[string]string{"local/a": "a"})
	out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dir, "local", "link"), filepath.Dir(host)).CombinedOutput()
	must.NoError(t, err, must.Sprint(string(out)))
	_, err = Collect(dir)
	must.ErrorContains(t, err, `"local/link" is a`)
	must.StrNotContains(t, err.Error(), hostSecret)
}
