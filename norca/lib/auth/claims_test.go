// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package auth

import (
	"encoding/json"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func TestSelectorData(t *testing.T) {
	cases := []struct {
		Name        string
		Mapping     map[string]string
		ListMapping map[string]string
		Data        map[string]interface{}
		Expected    *structs.ACLAuthClaims
	}{
		{
			"no mappings",
			nil,
			nil,
			map[string]interface{}{"iss": "https://hashicorp.com"},
			&structs.ACLAuthClaims{
				Value: map[string]string{},
				List:  map[string][]string{},
			},
		},

		{
			"key",
			map[string]string{"iss": "issuer"},
			nil,
			map[string]interface{}{"iss": "https://hashicorp.com"},
			&structs.ACLAuthClaims{
				Value: map[string]string{"issuer": "https://hashicorp.com"},
				List:  map[string][]string{},
			},
		},

		{
			"key doesn't exist",
			map[string]string{"iss": "issuer"},
			nil,
			map[string]interface{}{"nope": "https://hashicorp.com"},
			&structs.ACLAuthClaims{
				Value: map[string]string{},
				List:  map[string][]string{},
			},
		},

		{
			"list",
			nil,
			map[string]string{"groups": "g"},
			map[string]interface{}{
				"groups": []interface{}{
					"A", 42, false,
				},
			},
			&structs.ACLAuthClaims{
				Value: map[string]string{},
				List: map[string][]string{
					"g": {"A", "42", "false"},
				},
			},
		},
	}

	for _, tt := range cases {
		t.Run(tt.Name, func(t *testing.T) {

			am := &structs.ACLAuthMethod{
				Config: &structs.ACLAuthMethodConfig{
					ClaimMappings:     tt.Mapping,
					ListClaimMappings: tt.ListMapping,
				},
			}

			// Get real selector data
			actual, err := SelectorData(am, tt.Data, nil)
			must.NoError(t, err)
			must.Eq(t, actual, tt.Expected)
		})
	}
}

// The numbers in claims keep their digits: the ID of a user may have more of
// them than a floating point number has room for.
func TestSelectorData_Numbers(t *testing.T) {
	am := &structs.ACLAuthMethod{Config: &structs.ACLAuthMethodConfig{
		ClaimMappings:     map[string]string{"/user/id": "id"},
		ListClaimMappings: map[string]string{"/user/id": "ids"},
	}}
	for number, want := range map[string]string{
		"0":                    "0",
		"42":                   "42",
		"-42":                  "-42",
		"42.0":                 "42",
		"9007199254740992":     "9007199254740992",
		"9007199254740993":     "9007199254740993",
		"9007199254740993.00":  "9007199254740993",
		"18446744073709551615": "18446744073709551615",
		"0.9":                  "0.9",
		"1.90":                 "1.90",
		"-0.5":                 "-0.5",
	} {
		var claims Claims
		must.NoError(t, json.Unmarshal([]byte(`{"user":{"id":`+number+`}}`), &claims))
		got, err := SelectorData(am, claims, nil)
		must.NoError(t, err)
		must.Eq(t, want, got.Value["id"], must.Sprint(number))
		must.Eq(t, []string{want}, got.List["ids"], must.Sprint(number))
	}
}

func TestStringifyClaimValue_GoNumbers(t *testing.T) {
	for want, v := range map[string]any{
		"1.9":                  1.9,
		"0.5":                  float32(0.5),
		"100":                  float64(100),
		"-7":                   int64(-7),
		"18446744073709551615": ^uint64(0),
	} {
		got, ok := stringifyClaimValue(v)
		must.True(t, ok)
		must.Eq(t, want, got)
	}
}
