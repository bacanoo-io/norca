// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestService_Validate_ConsulRegistration(t *testing.T) {
	ci.Parallel(t)

	pairs := func(n int, more ...string) map[string]string {
		meta := make(map[string]string)
		for i := range n {
			meta[fmt.Sprintf("k%d", i)] = "v"
		}
		for _, key := range more {
			meta[key] = "v"
		}
		return meta
	}
	key, value := strings.Repeat("k", 128), strings.Repeat("v", 512)

	for _, tc := range []struct {
		name, address string
		meta          map[string]string
		err           string // without the field
	}{
		{name: "nothing"},
		{name: "taken", address: "10.0.0.1", meta: map[string]string{"Team_1-a": "any: värde", key: value, "empty": ""}},
		{name: "most pairs", meta: pairs(63)},
		{name: "most pairs with that of the client", meta: pairs(63, "external-source")},
		{name: "interpolated", address: "${attr.x}", meta: map[string]string{"a.${node.class}": value + "${attr.x}"}},
		{name: "host name", address: "example.com"},

		{name: "any address", address: "0.0.0.0", err: "address 0.0.0.0 is no address"},
		{name: "any address, IPv6", address: "::", err: "address :: is no address"},
		{name: "any address, brackets", address: "[::]", err: "address [::] is no address"},
		{name: "dot in a key", meta: map[string]string{"a.b": "1"}, err: `has the key "a.b"`},
		{name: "empty key", meta: map[string]string{"": "1"}, err: `has the key ""`},
		{name: "letter outside ASCII", meta: map[string]string{"é": "1"}, err: `has the key "é"`},
		{name: "long key", meta: map[string]string{key + "k": "1"}, err: `has the key "` + key + `k" with 129 characters`},
		{name: "long value", meta: map[string]string{"a": value + "v"}, err: "has a value with 513 characters"},
		{name: "too many pairs", meta: pairs(64), err: "has too many keys"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, field := range []string{"meta", "canary_meta"} {
				service := &Service{Name: "web", Provider: ServiceProviderConsul, Address: tc.address}
				if field == "meta" {
					service.Meta = tc.meta
				} else {
					service.CanaryMeta = tc.meta
				}
				err := service.Validate()
				switch {
				case tc.err == "":
					must.NoError(t, err)
				case tc.meta == nil:
					must.ErrorContains(t, err, "Service web invalid: "+tc.err)
				default:
					must.ErrorContains(t, err, "Service web invalid: "+field+" "+tc.err)
				}

				// these are the rules of Consul only
				service.Provider = ServiceProviderNomad
				must.NoError(t, service.Validate())
			}
		})
	}
}
