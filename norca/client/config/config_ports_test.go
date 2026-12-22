// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"testing"

	"github.com/shoenig/test/must"
)

// TestDefaultConfig_DynamicPorts: the documented range is 20000 to 32000.
func TestDefaultConfig_DynamicPorts(t *testing.T) {
	c := DefaultConfig()
	must.Eq(t, [2]int{20000, 32000}, [2]int{c.MinDynamicPort, c.MaxDynamicPort})
}
