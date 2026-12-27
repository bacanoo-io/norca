// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package regexpsize

import (
	"fmt"
	"strings"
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

// TestOf_ReadWork: what takes the parser long is refused before it is parsed.
func TestOf_ReadWork(t *testing.T) {
	list := func(n int, name string) string {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf(name, i)
		}
		return "^(" + strings.Join(names, "|") + ")$"
	}

	for name, expr := range map[string]string{
		"hosts":                list(1000, "worker-%03d.east-1.example.com"),
		"hosts, any case":      `(?i)` + list(500, "worker-%03d.east-1.example.com"),
		"host patterns":        `(?i)` + list(200, "web%d-[a-z0-9]+[.](east|west)-[1-9]"),
		"UUIDs":                list(1000, "0f1e2d3c-1234-5678-9abc-%012d"),
		"a UUID":               `(?i)^[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}$`,
		"a version":            `^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`,
		"a DNS name":           `(?i)^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,}$`,
		"words, any case":      `(?i)\b(error|warning|fatal)\b`,
		"letters and numbers":  `[\p{L}\p{N}_-]+`,
		"50 names of letters":  `(?i)` + list(50, `[\p{L}\p{N}_-]{1,63}-%d`),
		"letters of a country": `(?i)^[a-zà-öø-ÿа-яё一-龥][[:alnum:]]*$`,
		"10000 letters":        strings.Repeat("a", 10_000),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Of(expr)
			must.NoError(t, err)
			must.LessEq(t, MaxReadWork, ReadWork(expr))
		})
	}

	for name, expr := range map[string]string{
		"classes":                 strings.Repeat(`\pL`, 400),
		"negated classes":         strings.Repeat(`\PL`, 400),
		"named classes in a list": `[` + strings.Repeat(`\p{Lu}`, 400) + `]`,
		"classes, any case":       `(?i)` + strings.Repeat(`\pL`, 200),
		"ranges, any case":        `(?i)` + strings.Repeat(`[a-\x{1ffff}]`, 20),
		"ranges of runes":         `(?i)[` + strings.Repeat("!-\U0001ffff", 20) + `]`,
		"flags in a group":        `(?s-m:a)(?mi:` + strings.Repeat(`[a-\x{1ffff}]`, 20) + `)`,
		"names of classes":        `[` + strings.Repeat(`[:`, 4000) + `]`,
		"length":                  strings.Repeat("a", 60_000),
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			_, _, err := Of(expr)
			must.ErrorIs(t, err, ErrTooMuchToRead)
		})
	}

	// Ranges take the parser long only when the case is ignored.
	_, _, err := Of(strings.Repeat(`[a-\x{1ffff}]`, 1000))
	must.NoError(t, err)
}
