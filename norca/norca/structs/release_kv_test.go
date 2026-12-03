// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// A key of the Consul KV is named "<path>/<key>" in its namespace; its
// reference records the path, the backend asked for and whether it is
// created only, which the name does not tell.
func TestReleaseResource_RefOfKVEntry(t *testing.T) {
	res := &ReleaseResource{Type: ReleaseResourceKVEntry, KVEntry: &ReleaseKVEntry{
		Namespace: "prod", Path: "/apps/kv/", Key: "web/config.json", Value: []byte("v"), CreateOnly: true,
	}}
	ref := res.Ref()
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceKVEntry, Namespace: "prod", Name: "apps/kv/web/config.json",
		KVEntry: &ReleaseKVEntryRef{Path: "apps/kv", Backend: ReleaseKVBackendAuto, CreateOnly: true}}, ref)
	must.Eq(t, "web/config.json", ref.KVEntryKey())
	must.Eq(t, "kv-entry/prod/apps/kv/web/config.json", ref.Key())

	def := &ReleaseResource{Type: ReleaseResourceKVEntry, KVEntry: &ReleaseKVEntry{Key: "a", Backend: ReleaseKVBackendBus}}
	must.Eq(t, &ReleaseKVEntryRef{Path: "consul/kv", Backend: ReleaseKVBackendBus}, def.Ref().KVEntry)
	must.Eq(t, "consul/kv/a", def.Ref().Name)

	// The order: right after the Variables.
	must.Eq(t, ReleaseResourceTypeOrder(ReleaseResourceVariable)+1, ReleaseResourceTypeOrder(ReleaseResourceKVEntry))
	must.Eq(t, ReleaseResourceTypeOrder(ReleaseResourceKVEntry)+1, ReleaseResourceTypeOrder(ReleaseResourceVolume))
}

func TestReleaseResource_CopyKVEntry(t *testing.T) {
	res := &ReleaseResource{Type: ReleaseResourceKVEntry, KVEntry: &ReleaseKVEntry{Key: "a", Value: []byte("v")}}
	cp := res.Copy()
	cp.KVEntry.Value[0] = 'x'
	cp.KVEntry.Key = "b"
	must.Eq(t, "v", string(res.KVEntry.Value))
	must.Eq(t, "a", res.KVEntry.Key)
}

// The checks of a key that do not depend on the backend; none of their
// messages holds the value.
func TestReleaseKVEntry_Validate(t *testing.T) {
	cases := []struct {
		name  string
		entry ReleaseKVEntry
		err   string
	}{
		{"plain", ReleaseKVEntry{Key: "app/config.json"}, ""},
		{"all characters", ReleaseKVEntry{Key: "A-z_0.9/x/"}, ""},
		{"explicit backends", ReleaseKVEntry{Key: "a", Backend: ReleaseKVBackendVariables, Flags: 3}, ""},
		{"path", ReleaseKVEntry{Key: "a", Path: "apps/kv~1"}, ""},
		{"no key", ReleaseKVEntry{}, "needs a key"},
		{"leading slash", ReleaseKVEntry{Key: "/a"}, "starts with a slash"},
		{"dot dot", ReleaseKVEntry{Key: "a/../b"}, `".." segment`},
		{"dot dot alone", ReleaseKVEntry{Key: ".."}, `".." segment`},
		{"space", ReleaseKVEntry{Key: "a b"}, "may hold letters"},
		{"colon", ReleaseKVEntry{Key: "a:b"}, "may hold letters"},
		{"bad path", ReleaseKVEntry{Key: "a", Path: "a.b"}, "must be a Variables path"},
		{"long path", ReleaseKVEntry{Key: "a", Path: strings.Repeat("p", 65)}, "must be a Variables path"},
		{"nats", ReleaseKVEntry{Key: "a", Backend: "nats"}, "not an external NATS"},
		{"disabled", ReleaseKVEntry{Key: "a", Backend: "disabled"}, "backend disabled"},
		{"unknown backend", ReleaseKVEntry{Key: "a", Backend: "consul"}, `unknown backend "consul"`},
		{"bus flags", ReleaseKVEntry{Key: "a", Backend: ReleaseKVBackendBus, Flags: 1}, "does not keep"},
		{"too large", ReleaseKVEntry{Key: "a", Value: []byte("SECRET" + strings.Repeat("x", ReleaseKVMaxBusValue))}, "at most 524288"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := &ReleaseResource{Type: ReleaseResourceKVEntry, KVEntry: &tc.entry}
			err := res.Validate()
			if tc.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.err)
			must.StrNotContains(t, err.Error(), "SECRET")
		})
	}

	// Exactly one payload.
	both := &ReleaseResource{Type: ReleaseResourceKVEntry, KVEntry: &ReleaseKVEntry{Key: "a"}, Variable: &VariableDecrypted{}}
	must.ErrorContains(t, both.Validate(), "exactly one payload")
	none := &ReleaseResource{Type: ReleaseResourceKVEntry}
	must.ErrorContains(t, none.Validate(), "exactly one payload")
}
