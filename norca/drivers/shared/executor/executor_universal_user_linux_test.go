// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"os/exec"
	"os/user"
	"strconv"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// A command has the groups of its user, and no other: not that of root either.
func TestSetCmdUser_Groups(t *testing.T) {
	ci.Parallel(t)
	nobody, err := user.Lookup("nobody")
	must.NoError(t, err)
	ids, err := nobody.GroupIds()
	must.NoError(t, err)
	var exp []uint32
	for _, id := range ids {
		n, err := strconv.ParseUint(id, 10, 32)
		must.NoError(t, err)
		exp = append(exp, uint32(n))
	}

	cmd := exec.Command("true")
	must.NoError(t, setCmdUser(cmd, "nobody"))
	must.Eq(t, exp, cmd.SysProcAttr.Credential.Groups)
}
