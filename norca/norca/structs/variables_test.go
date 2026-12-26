// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/stretchr/testify/require"
)

func TestStructs_VariableDecrypted_Copy(t *testing.T) {
	ci.Parallel(t)
	n := time.Now()
	a := VariableMetadata{
		Namespace:   "a",
		Path:        "a/b/c",
		CreateIndex: 1,
		CreateTime:  n.UnixNano(),
		ModifyIndex: 2,
		ModifyTime:  n.Add(48 * time.Hour).UnixNano(),
	}
	sv := VariableDecrypted{
		VariableMetadata: a,
		Items: VariableItems{
			"foo": "bar",
			"k1":  "v1",
		},
	}
	sv2 := sv.Copy()
	require.True(t, sv.Equal(sv2), "sv and sv2 should be equal")
	sv2.Items["new"] = "new"
	require.False(t, sv.Equal(sv2), "sv and sv2 should not be equal")
}

func TestStructs_VariableDecrypted_Validate(t *testing.T) {
	ci.Parallel(t)

	sv := VariableDecrypted{
		VariableMetadata: VariableMetadata{Namespace: "a"},
		Items:            VariableItems{"foo": "bar"},
	}

	testCases := []struct {
		path string
		ok   bool
	}{
		{path: ""},
		{path: "nomad"},
		{path: "nomad/other"},
		{path: "a/b/c", ok: true},
		{path: "nomad/jobs", ok: true},
		{path: "nomadjobs", ok: true},
		{path: "nomad/jobs/whatever", ok: true},
		{path: "example/_-~/whatever", ok: true},
		{path: "example/@whatever"},
		{path: "example/what.ever"},
		{path: "nomad/job-templates"},
		{path: "nomad/job-templates/whatever", ok: true},
	}
	for _, tc := range testCases {
		tc := tc
		sv.Path = tc.path
		err := sv.Validate()
		if tc.ok {
			require.NoError(t, err, "should not get error for: %s", tc.path)
		} else {
			require.Error(t, err, "should get error for: %s", tc.path)
		}
	}
}

// The items are stored as JSON, which has no place for bytes that are not
// UTF-8: they would be replaced without an error.
func TestStructs_VariableDecrypted_Validate_Text(t *testing.T) {
	ci.Parallel(t)
	variable := func(k, v string) VariableDecrypted {
		return VariableDecrypted{
			VariableMetadata: VariableMetadata{Namespace: "a", Path: "app/db"},
			Items:            VariableItems{"ok": "v", k: v},
		}
	}

	for name, value := range map[string]string{
		"ascii":                 "5432",
		"unicode":               "p\u00e4ss \u4e16\u754c \U0001f511",
		"control characters":    "a\x00b\r\n\t\x7f",
		"replacement character": "a\ufffdb",
		"empty":                 "",
	} {
		require.NoError(t, variable("k", value).Validate(), name)
	}
	require.NoError(t, variable("kulcs \u0151", "v").Validate())

	for name, value := range map[string]string{
		"der":           "0\x82\xff\xfe\x00key",
		"latin 1":       "p\xe4ss",
		"cut character": "a\xe4\xb8",
	} {
		err := variable("keytab", value).Validate()
		require.ErrorContains(t, err, `item "keytab"`, name)
		require.ErrorContains(t, err, "base64", name)
		require.NotContains(t, err.Error(), value)
	}
	require.ErrorContains(t, variable("k\xff", "v").Validate(), `"k\xff"`)
}
