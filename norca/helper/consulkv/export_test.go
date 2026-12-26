// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package consulkv

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// TestExport_NotUTF8: a Consul key may hold any bytes. JSON has only text, so
// a key that is no text is kept a second time in the export, in the form the
// bucket has it.
func TestExport_NotUTF8(t *testing.T) {
	in := &Export{Bucket: "consul-kv", Entries: []*Entry{
		{Namespace: "default", Path: "consul/kv", Key: "app/db", Value: []byte("1"), Revision: 1},
		{Namespace: "default", Path: "consul/kv", Key: "app/\xfe", Value: []byte("2"), Revision: 2},
		{Namespace: "default", Path: "consul/kv", Key: "app/\xff", Value: []byte("3"), Revision: 3},
		{Namespace: "n.s", Path: "team\xff/kv", Key: "//a=b", Value: []byte("4"), Revision: 4},
	}}
	b, err := Encode(in)
	must.NoError(t, err)
	must.Eq(t, 3, strings.Count(string(b), "BusKey"), must.Sprint("only a key that is no text has it"))
	must.Eq(t, "app/\xfe", in.Entries[1].Key)
	must.Eq(t, "", in.Entries[1].BusKey)

	out, err := Decode(bytes.NewReader(b))
	must.NoError(t, err)
	must.Eq(t, in.Entries, out.Entries)
	must.Eq(t, "3", string(out.Entry("default", "consul/kv", "app/\xff").Value))
}

func TestExport_InvalidBusKey(t *testing.T) {
	_, err := Decode(strings.NewReader(`{"Version":1,"Entries":[{"Key":"a","BusKey":"default.a"}]}`))
	must.ErrorContains(t, err, "invalid Consul KV export")
}
