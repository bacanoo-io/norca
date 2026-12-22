// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestRequestedDevice_NoCount is the finding SR0-009: a job may ask for 0 of a
// device, and no node ever satisfies it. Take the skip away with the fix.
func TestRequestedDevice_NoCount(t *testing.T) {
	t.Skip("SR0-009 is open: the validation accepts a device with a count of 0")
	must.Error(t, (&structs.RequestedDevice{Name: "gpu"}).Validate())
}
