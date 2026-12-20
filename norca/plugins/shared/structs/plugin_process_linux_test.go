// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package structs

import "testing"

// statTail holds the fields 3 to 21 of a /proc/<pid>/stat line, the start
// time 88213 (field 22) and a few fields after it.
const statTail = " S 1 4100 4100 0 -1 4194560 812 0 0 0 3 1 0 0 20 0 9 0 88213 1502208 2900 18446744073709551615\n"

func TestParseProcStatStart(t *testing.T) {
	// The command name may hold spaces and parentheses: only the last ')'
	// ends it.
	for _, line := range []string{
		"4100 (norca)" + statTail,
		"4100 (a b) (c))" + statTail,
	} {
		start, err := parseProcStatStart([]byte(line))
		if err != nil || start != 88213 {
			t.Errorf("parseProcStatStart(%q) = %d, %v; want 88213", line, start, err)
		}
	}

	// A line cut short, one without the parenthesised command name, and one
	// whose start time is not a number.
	for _, line := range []string{
		"4100 (norca) S 1 4100",
		"4100 norca S",
		"4100 (norca) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 x 1\n",
	} {
		if start, err := parseProcStatStart([]byte(line)); err == nil {
			t.Errorf("parseProcStatStart(%q) = %d, want an error", line, start)
		}
	}
}
