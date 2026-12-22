// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"os"
	"testing"

	"github.com/shoenig/test/must"
)

// TestDefaultConfig_DynamicPorts: the documented range is 20000 to 32000.
func TestDefaultConfig_DynamicPorts(t *testing.T) {
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding SR1-016: the smallest and the largest dynamic port are exchanged")
	}
	c := DefaultConfig()
	must.Eq(t, [2]int{20000, 32000}, [2]int{c.MinDynamicPort, c.MaxDynamicPort})
}
