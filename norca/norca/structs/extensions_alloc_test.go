// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"bytes"
	"testing"
	"time"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// What is not for the API is in none of its answers, with the generated codec of the release builds
// (-tags codegen_generated) too.
func TestAllocation_JSON_HidesInternalFields(t *testing.T) {
	ci.Parallel(t)
	a := &Allocation{
		ID:               "a",
		AllocModifyIndex: 7,
		PlaceGone:        true,
		ClientStop:       &ClientStopTimes{After: time.Minute},
		SignedIdentities: map[string]string{"web": "token"},
	}
	for name, v := range map[string]any{
		"pointer":  a,
		"value":    *a,
		"list":     []*Allocation{a},
		"in a map": map[string]any{"Allocation": a},
	} {
		t.Run(name, func(t *testing.T) {
			for _, handle := range []*codec.JsonHandle{JsonHandleWithExtensions, JsonHandlePretty} {
				var out bytes.Buffer
				must.NoError(t, codec.NewEncoder(&out, handle).Encode(v))
				must.StrContains(t, out.String(), `"AllocModifyIndex"`)
				must.StrContains(t, out.String(), `"ID"`)
				for _, field := range []string{"PlaceGone", "ClientStop", "SignedIdentities", "token"} {
					must.StrNotContains(t, out.String(), field)
				}
			}
		})
	}

	var out bytes.Buffer
	must.NoError(t, codec.NewEncoder(&out, JsonHandleWithExtensions).Encode((*Allocation)(nil)))
	must.Eq(t, "null", out.String())
}
