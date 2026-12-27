// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package regexplimit

import (
	"fmt"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// hosts is a list of host names of 15 letters.
func hosts(n int) string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("worker-%03d.east", i)
	}
	return "^(" + strings.Join(names, "|") + ")$"
}

func TestCompile(t *testing.T) {
	for _, expr := range []string{
		"", "^gpu-", `^v?1\.(2[0-9]|3[0-5])\.\d+$`, `(?i)[\p{L}\p{N}_-]{1,63}`,
		hosts(100),
		strings.Repeat("a", MaxSize),
	} {
		size, err := Size(expr)
		must.NoError(t, err)
		must.Between(t, 1, size, MaxSize)
		re, err := Compile(expr)
		must.NoError(t, err)
		must.Eq(t, expr, re.String())
	}

	for _, expr := range []string{strings.Repeat("a", MaxSize+1), strings.Repeat("é", MaxSize+1)} {
		_, err := Size(expr)
		must.ErrorContains(t, err, `"`+expr[:20])
		must.ErrorContains(t, err, "10001")
		must.ErrorContains(t, err, "10000")
		must.Less(t, 300, len(err.Error()))
		re, compileErr := Compile(expr)
		must.Eq(t, err, compileErr)
		must.Nil(t, re)
	}

	re, err := Compile("a(")
	must.ErrorContains(t, err, "missing closing )")
	must.Nil(t, re)
}

func TestNewFilter(t *testing.T) {
	type item struct {
		Name string
		Tags []string
	}
	db := item{Name: "db-1", Tags: []string{"matches"}}
	quote := func(size int) string { return fmt.Sprintf("%q", strings.Repeat("a", size)) }

	for expr, want := range map[string]bool{
		`Name == "db-1"`:            true,
		`"matches" in Tags`:         true,
		`Name matches "^db-[0-9]$"`: true,
		`Name not matches "^db"`:    false,
		// More than 100000 letters, but no pattern.
		`Name != ` + quote(MaxTotal+1) + ` and Name matches "db"`:                          true,
		`Name matches ` + quote(MaxSize):                                                   false,
		strings.TrimPrefix(strings.Repeat(" or Name matches "+quote(MaxSize), 10), " or "): false,
	} {
		filter, err := NewFilter(expr)
		must.NoError(t, err)
		got, err := filter.Evaluate(db)
		must.NoError(t, err)
		must.Eq(t, want, got)
	}

	large := quote(MaxSize + 1)
	for name, expr := range map[string]string{
		"matches":     `Name matches ` + large,
		"not matches": `Name not matches ` + large,
		"not":         `not (Name matches ` + large + `)`,
		"left":        `Name matches ` + large + ` and Name == "a"`,
		"right":       `Name == "a" or Name matches ` + large,
		"any":         `any Tags as t { t matches ` + large + ` }`,
		"all":         `all Tags as t { t matches ` + large + ` }`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewFilter(expr)
			must.ErrorContains(t, err, "10001")
			must.ErrorContains(t, err, "10000")
		})
	}

	t.Run("together", func(t *testing.T) {
		_, err := NewFilter(strings.Repeat(`Name matches `+quote(MaxSize)+` or `, 10) + `Name matches "a"`)
		must.ErrorContains(t, err, "100001")
		must.ErrorContains(t, err, "100000")
	})
	t.Run("does not compile", func(t *testing.T) {
		_, err := NewFilter(`Name matches "a("`)
		must.ErrorContains(t, err, "missing closing )")
	})
	t.Run("no filter", func(t *testing.T) {
		_, err := NewFilter(`Name matches`)
		must.ErrorContains(t, err, "no match found")
	})
}

func BenchmarkCompile(b *testing.B) {
	for name, expr := range map[string]string{
		"hosts-100": hosts(100),
		"hosts-600": hosts(600),
		"letters":   strings.Repeat("a", MaxSize),
		"repeat":    "(?:abcdefghi){1000}",
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Compile(expr); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
