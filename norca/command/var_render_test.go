// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/mitchellh/colorstring"
	"github.com/shoenig/test/must"
)

type testVarUI struct{ ui *cli.MockUi }

func (u testVarUI) GetConcurrentUI() cli.ConcurrentUi { return cli.ConcurrentUi{Ui: u.ui} }
func (u testVarUI) Colorize() *colorstring.Colorize {
	return &colorstring.Colorize{Colors: colorstring.DefaultColors, Disable: true}
}

// TestVar_renderSVAsUiTable_Times asserts that the create time row shows the
// create time and the modify time row the modify time.
func TestVar_renderSVAsUiTable_Times(t *testing.T) {
	ci.Parallel(t)

	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	modified := created.Add(48 * time.Hour)
	sv := testVariable()
	sv.CreateTime = created.UnixNano()
	sv.ModifyTime = modified.UnixNano()

	ui := cli.NewMockUi()
	renderSVAsUiTable(sv, testVarUI{ui: ui})
	out := ui.OutputWriter.String()

	var createLine, modifyLine string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "Create Time"):
			createLine = line
		case strings.HasPrefix(line, "Modify Time"):
			modifyLine = line
		}
	}
	must.StrContains(t, createLine, formatUnixNanoTime(sv.CreateTime))
	must.StrContains(t, modifyLine, formatUnixNanoTime(sv.ModifyTime))
}

// TestVar_KVBuilder_Backslash asserts that a value of a lone backslash is
// taken as is, and that a backslash only escapes a leading @.
func TestVar_KVBuilder_Backslash(t *testing.T) {
	ci.Parallel(t)

	b := &KVBuilder{}
	must.NoError(t, b.Add(`a=\`, `b=\@file`, `c=\x`))
	m := b.Map()
	must.Eq(t, `\`, m["a"].(string))
	must.Eq(t, "@file", m["b"].(string))
	must.Eq(t, `\x`, m["c"].(string))
}
