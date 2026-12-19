// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// TestVar_variableMetaRows covers the rows above the items: each time row
// shows its own timestamp, and the modify time row only when it differs.
func TestVar_variableMetaRows(t *testing.T) {
	ci.Parallel(t)

	created := time.Date(2026, 3, 14, 9, 26, 53, 0, time.UTC).UnixNano()
	later := time.Date(2026, 3, 16, 9, 26, 53, 0, time.UTC).UnixNano()

	cases := []struct {
		name   string
		create int64
		modify int64
		want   []string
	}{
		{
			name:   "never modified",
			create: created,
			modify: created,
			want: []string{
				"Namespace|prod",
				"Path|app/db",
				"Create Time|" + formatUnixNanoTime(created),
				"Check Index|42",
			},
		},
		{
			name:   "modified later",
			create: created,
			modify: later,
			want: []string{
				"Namespace|prod",
				"Path|app/db",
				"Create Time|" + formatUnixNanoTime(created),
				"Modify Time|" + formatUnixNanoTime(later),
				"Check Index|42",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sv := &api.Variable{
				Namespace:   "prod",
				Path:        "app/db",
				CreateTime:  tc.create,
				ModifyTime:  tc.modify,
				ModifyIndex: 42,
			}
			must.Eq(t, tc.want, variableMetaRows(sv))
		})
	}
}

// TestVar_cutEscapedAt covers the escape of a leading @ in an item value.
func TestVar_cutEscapedAt(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		in     string
		want   string
		escape bool
	}{
		{in: `\@home`, want: "@home", escape: true},
		{in: `\@`, want: "@", escape: true},
		{in: `\`, want: `\`},
		{in: `\x`, want: `\x`},
		{in: `@home`, want: "@home"},
		{in: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, escape := cutEscapedAt(tc.in)
			must.Eq(t, tc.want, got)
			must.Eq(t, tc.escape, escape)
		})
	}

	// Through the builder: a lone backslash stays a value, an escaped @ is
	// not read as a file.
	b := &KVBuilder{}
	must.NoError(t, b.Add(`plain=\`, `mail=\@ops`))
	items := b.Map()
	must.Eq(t, `\`, items["plain"].(string))
	must.Eq(t, "@ops", items["mail"].(string))
}
