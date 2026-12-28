// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/hcl"
	"github.com/shoenig/test/must"
)

// The servers take the volume of the example files.
func TestVolumeInit_ExamplesAreValid(t *testing.T) {
	ci.Parallel(t)

	for name, src := range map[string]string{"hcl": defaultHclVolumeSpec, "json": defaultJsonVolumeSpec} {
		t.Run(name, func(t *testing.T) {
			root, err := hcl.ParseString(src)
			must.NoError(t, err)
			decoded, err := csiDecodeVolume(root)
			must.NoError(t, err)

			var vol structs.CSIVolume
			out, err := json.Marshal(decoded)
			must.NoError(t, err)
			must.NoError(t, json.Unmarshal(out, &vol))
			must.Len(t, 2, vol.RequestedCapabilities)
			must.NoError(t, vol.Validate())
		})
	}
}
