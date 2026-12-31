// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"testing"

	"github.com/shoenig/test/must"
)

func TestSizeInHeader(t *testing.T) {
	parallel(t)
	good := qcow2Image(3*GiB, "")
	for _, tc := range []struct {
		name   string
		head   []byte
		format string
		length int64
		size   int64
		text   string
	}{
		{"qcow2", good, "qcow2", 100, 3 * GiB, ""},
		{"qcow2 without a length", good, "qcow2", -1, 3 * GiB, ""},
		{"raw", []byte("boot"), "raw", 512, 512, ""},
		{"raw without a length", []byte("boot"), "raw", -1, 0, ""},
		{"raw that is qcow2", good, "raw", 100, 0, "is qcow2, but its source says raw"},
		{"a page", []byte("<html>"), "qcow2", 100, 0, "not a qcow2 image"},
		{"the start is missing", good[:20], "qcow2", 100, 0, "not a qcow2 image"},
		{"nothing", nil, "qcow2", 0, 0, "is empty"},
		{"a size below zero", qcow2Image(-1, ""), "qcow2", 100, 0, "size"},
		{"no size", qcow2Image(0, ""), "qcow2", 100, 0, "size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size, err := sizeInHeader(tc.head, tc.format, tc.length)
			must.Eq(t, tc.size, size)
			if tc.text == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.text)
			}
		})
	}
}
