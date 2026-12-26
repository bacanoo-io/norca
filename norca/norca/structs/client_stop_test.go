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

// The times of the client go to the other servers and to the client, and are in no answer of the API.
func TestAllocation_ClientStop_Codec(t *testing.T) {
	ci.Parallel(t)
	a := &Allocation{ID: "a", AllocModifyIndex: 7, ClientStop: &ClientStopTimes{After: time.Minute, Stop: 5 * time.Second}}
	buf, err := Encode(AllocUpdateRequestType, &AllocUpdateRequest{Alloc: []*Allocation{a}})
	must.NoError(t, err)
	var got AllocUpdateRequest
	must.NoError(t, Decode(buf[1:], &got))
	must.Eq(t, a.ClientStop, got.Alloc[0].ClientStop)
	must.Eq(t, a.ClientStop, a.Copy().ClientStop)

	var out bytes.Buffer
	must.NoError(t, codec.NewEncoder(&out, JsonHandleWithExtensions).Encode(a))
	must.StrContains(t, out.String(), `"AllocModifyIndex"`)
	must.StrNotContains(t, out.String(), "ClientStop")
}
