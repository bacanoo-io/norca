// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca"
)

// The process of the evaluations of a server is the hidden command
// rigger-evaluate of the norca binary.
func TestRiggerEvaluateCommand(t *testing.T) {
	ci.Parallel(t)

	factory, ok := Commands(&Meta{Ui: cli.NewMockUi()}, cli.NewMockUi())[norca.RiggerChildCommand]
	must.True(t, ok, must.Sprint("rigger-evaluate is a command of norca"))

	cmd, err := factory()
	must.NoError(t, err)
	must.StrContains(t, cmd.Help(), "norca rigger-evaluate -memory <bytes>")
	must.StrContains(t, cmd.Synopsis(), "server")

	// A command line without the memory is refused before the command sets
	// a limit of its process (which would be this test's).
	must.Eq(t, 1, cmd.Run(nil))
	must.Eq(t, 1, cmd.Run([]string{"-memory", "0"}))
	must.Eq(t, 1, cmd.Run([]string{"-memory", "5", "extra"}))
}
