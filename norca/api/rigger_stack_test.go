// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"testing"

	"github.com/shoenig/test/must"
)

// The hash of the values of a stack: the same values give the same hash,
// JSON however it is spaced; HCL and JSON of the same values differ, and
// so do other values; no values have a hash too.
func TestRiggerValuesHash(t *testing.T) {
	t.Parallel()

	none := RiggerValuesHash("", nil)
	must.StrHasPrefix(t, "sha256:", none)
	must.Eq(t, none, RiggerValuesHash("", json.RawMessage{}))

	hcl := RiggerValuesHash("size = 2\n", nil)
	must.Eq(t, hcl, RiggerValuesHash("size = 2\n", json.RawMessage(`{"ignored": true}`)), must.Sprint("the values file comes first"))
	must.NotEq(t, hcl, RiggerValuesHash("size = 3\n", nil))
	must.NotEq(t, none, hcl)

	compact := RiggerValuesHash("", json.RawMessage(`{"size":2}`))
	must.Eq(t, compact, RiggerValuesHash("", json.RawMessage("{\n  \"size\": 2\n}")))
	must.NotEq(t, compact, RiggerValuesHash("", json.RawMessage(`{"size":3}`)))
	must.NotEq(t, compact, hcl)
	must.NotEq(t, RiggerValuesHash("{\"size\":2}", nil), compact, must.Sprint("the same text as HCL and as JSON differs"))
}
