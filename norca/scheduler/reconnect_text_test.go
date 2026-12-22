// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"os"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// The web UI knows by this text that the replacement of an allocation was stopped because
// the client of the allocation came back: the list of allocations does not say it otherwise.
func TestAllocReconnected_TextInUI(t *testing.T) {
	ci.Parallel(t)

	model, err := os.ReadFile("../ui/app/models/allocation.js")
	must.NoError(t, err)
	must.StrContains(t, string(model), "'"+allocReconnected+"'")
}
