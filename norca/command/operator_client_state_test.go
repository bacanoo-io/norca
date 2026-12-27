// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestOperatorClientStateCommand(t *testing.T) {
	ci.Parallel(t)
	ui := cli.NewMockUi()
	cmd := &OperatorClientStateCommand{Meta: Meta{Ui: ui}}

	failedCode := cmd.Run([]string{"some", "bad", "args"})
	require.Equal(t, 1, failedCode)
	if out := ui.ErrorWriter.String(); !strings.Contains(out, commandErrorText(cmd)) {
		t.Fatalf("expected help output, got: %s", out)
	}
	ui.ErrorWriter.Reset()

	dir := t.TempDir()
	code := cmd.Run([]string{dir})

	require.Equal(t, 0, code)
	require.Contains(t, ui.OutputWriter.String(), "{}")
}

// The users of ended allocations are shown too, as they are the owners of files on the node.
func TestOperatorClientStateCommand_DynamicUsers(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	db, err := state.NewBadgerStateDB(testlog.HCLogger(t), dir)
	must.NoError(t, err)
	must.NoError(t, db.PutDynamicUsers("ended", &dynamic.Record{Tasks: map[string]dynamic.UGID{"web": 80001}}))
	must.NoError(t, db.Close())

	ui := cli.NewMockUi()
	cmd := &OperatorClientStateCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{dir}))
	var out struct {
		DynamicUsers map[string]dynamic.Record
	}
	must.NoError(t, json.Unmarshal(ui.OutputWriter.Bytes(), &out))
	must.Eq(t, 80001, out.DynamicUsers["ended"].Tasks["web"])
}
