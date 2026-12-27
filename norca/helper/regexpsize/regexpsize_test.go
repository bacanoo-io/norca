// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package regexpsize

import (
	"testing"

	"github.com/shoenig/test/must"
)

func TestOf(t *testing.T) {
	for expr, want := range map[string]int64{
		"":             1,
		"abc":          3,
		"^abc$":        6,
		"[a-z]{3}":     6,
		"[a-z]{2,5}":   10,
		"a{3,}":        6,
		"(a{100}){10}": 2020,
		"a|b|cd":       5,
	} {
		size, _, err := Of(expr)
		must.NoError(t, err)
		must.Between(t, want/2, size, want*2, must.Sprint(expr))
	}

	_, classes, err := Of(`\pL`)
	must.NoError(t, err)
	must.Greater(t, 100, classes)

	_, _, err = Of("(")
	must.Error(t, err)
}
