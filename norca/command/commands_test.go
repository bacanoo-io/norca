// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"maps"
	"slices"
	"testing"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

// TestCommands_Flags runs every command with -h. The flags are all defined
// before they are parsed, so a flag that is defined twice, such as one of a
// command with the name of a general flag, panics here.
func TestCommands_Flags(t *testing.T) {
	// operator client-state has no flags: it takes -h for the data dir and
	// creates it.
	t.Chdir(t.TempDir())

	ui := cli.NewMockUi()
	commands := Commands(&Meta{Ui: ui}, ui)
	must.MapNotEmpty(t, commands)

	for _, name := range slices.Sorted(maps.Keys(commands)) {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("norca %s -h panics: %v", name, r)
				}
			}()
			cmd, err := commands[name]()
			must.NoError(t, err)
			cmd.Run([]string{"-h"})
		})
	}
}
