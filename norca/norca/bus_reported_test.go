// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestReportTakenTime(t *testing.T) {
	ci.Parallel(t)

	stored := time.Unix(1_700_000_000, 0)
	tests := []struct {
		name string
		at   time.Time
		want time.Time
	}{
		{"the clock of the server is behind: the time of the stream", stored.Add(-30 * time.Second), stored},
		{"the clock of the stream is behind: the time of the server", stored.Add(30 * time.Second), stored.Add(30 * time.Second)},
		{"the same", stored, stored},
		{"no time of the server stays none", time.Time{}, time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.want, reportTakenTime(tt.at, stored))
		})
	}
}
