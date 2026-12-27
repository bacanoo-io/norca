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
	large := `"(?:abcdefghi){1000}"` // as large as one may be

	for expr, want := range map[string]bool{
		`Name == "db-1"`:            true,
		`"matches" in Tags`:         true,
		`Name matches "^db-[0-9]$"`: true,
		`Name not matches "^db"`:    false,
		// More than 10000 letters, but no pattern.
		`Name != ` + quote(MaxSize+1) + ` and Name matches "db"`:                  true,
		`Name matches ` + quote(MaxSize):                                          false,
		strings.TrimPrefix(strings.Repeat(" or Name matches "+large, 10), " or "): false,
	} {
		filter, err := NewFilter(expr)
		must.NoError(t, err)
		got, err := filter.Evaluate(db)
		must.NoError(t, err)
		must.Eq(t, want, got)
	}

	tooLarge := quote(MaxSize + 1)
	for name, expr := range map[string]string{
		"matches":     `Name matches ` + tooLarge,
		"not matches": `Name not matches ` + tooLarge,
		"not":         `not (Name matches ` + tooLarge + `)`,
		"left":        `Name matches ` + tooLarge + ` and Name == "a"`,
		"right":       `Name == "a" or Name matches ` + tooLarge,
		"any":         `any Tags as t { t matches ` + tooLarge + ` }`,
		"all":         `all Tags as t { t matches ` + tooLarge + ` }`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewFilter(expr)
			must.ErrorContains(t, err, "10001")
			must.ErrorContains(t, err, "10000")
		})
	}

	t.Run("together", func(t *testing.T) {
		_, err := NewFilter(strings.Repeat(`Name matches `+large+` or `, 10) + `Name matches "a"`)
		must.ErrorContains(t, err, "100001")
		must.ErrorContains(t, err, "100000")
	})
	t.Run("together, to read", func(t *testing.T) {
		// Each is allowed, and the sizes together are too.
		classes := `Name matches "` + strings.Repeat(`\\p{Han}`, 300) + `"`
		_, err := NewFilter(classes)
		must.NoError(t, err)
		_, err = NewFilter(strings.Repeat(classes+" or ", 11) + classes)
		must.ErrorContains(t, err, "too complex to read")
	})
	t.Run("does not compile", func(t *testing.T) {
		_, err := NewFilter(`Name matches "a("`)
		must.ErrorContains(t, err, "missing closing )")
	})
	t.Run("empty number", func(t *testing.T) {
		filter, err := NewFilter(`Count is empty`)
		must.NoError(t, err)
		_, err = filter.Evaluate(struct{ Count int }{3})
		must.ErrorContains(t, err, "Count")
	})
	t.Run("no filter", func(t *testing.T) {
		_, err := NewFilter(`Name matches`)
		must.ErrorContains(t, err, "no match found")
	})
}

// ids is a filter for objects with one of n IDs.
func ids(n int, term string) string {
	terms := make([]string, n)
	for i := range terms {
		terms[i] = fmt.Sprintf(term, fmt.Sprintf("0f1e2d3c-1234-5678-9abc-%012d", i))
	}
	return strings.Join(terms, " or ")
}

func TestNewFilter_Complexity(t *testing.T) {
	type item struct{ ID, Name string }
	last := item{ID: "0f1e2d3c-1234-5678-9abc-000000000199", Name: "a"}
	nested := func(n int, expr string) string {
		return strings.Repeat("(", n) + expr + strings.Repeat(")", n)
	}

	for name, expr := range map[string]string{
		"1000 IDs":              ids(1000, `ID == "%s"`),
		"200 IDs in a group":    `Name == "a" and (` + ids(200, `ID == "%s"`) + `)`,
		"200 groups":            ids(200, `(ID == "%s" and Name == "a")`),
		"200 IDs in a pattern":  `ID matches "^(` + strings.ReplaceAll(ids(200, `%s`), " or ", "|") + `)$"`,
		"groups in groups":      `((Name == "a" or Name == "b") and (ID != "" or not (Name == "c" and (ID == "d" or ID == "e")))) or Name == "f"`,
		"100 pairs":             nested(100, `Name == "a"`),
		"1000 IDs in 100 pairs": nested(100, ids(1000, `ID == "%s"`)),
		"2000 IDs":              ids(2000, `ID == "%s"`),
		"parentheses in a text": `Name != "` + strings.Repeat("(", 100) + `" and Name != ` + "`" + strings.Repeat(`(")`, 100) + "`",
	} {
		t.Run(name, func(t *testing.T) {
			filter, err := NewFilter(expr)
			must.NoError(t, err)
			got, err := filter.Evaluate(last)
			must.NoError(t, err)
			must.True(t, got)
		})
	}

	for name, tc := range map[string]struct{ expr, err string }{
		"nested":              {nested(101, `Name == "a"`), "nested deeper than 100"},
		"nested after a text": {`Name == "(" and ` + nested(101, `Name == "a"`), "nested deeper than 100"},
		"deep":                {nested(MaxFilterLength/4, `Name == "a"`), "nested deeper than 100"},
		"too many terms":      {strings.Repeat("ID == 1 or ", 9000) + "ID == 1", "too complex"},
		"too many patterns":   {strings.Repeat("ID matches a or ", 6000) + "ID matches a", "too complex"},
		"collections":         {strings.Repeat("any a as b{", 9000) + `Name == "a"`, "too complex"},
		"long":                {`Name == "` + strings.Repeat("a", MaxFilterLength) + `"`, "too long"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewFilter(tc.expr)
			must.ErrorContains(t, err, tc.err)
			must.Less(t, 300, len(err.Error()))
		})
	}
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
