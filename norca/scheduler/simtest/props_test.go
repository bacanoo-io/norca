// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// failures counts what a helper reports, instead of failing the test.
type failures struct {
	testing.TB
	n int
}

func (f *failures) Helper()               {}
func (f *failures) Errorf(string, ...any) { f.n++ }

// TestProperties gives each helper something right and something wrong.
func TestProperties(t *testing.T) {
	set := map[int]bool{1: true, 2: true, 3: true}
	firstOf := func() string {
		for k := range set {
			return fmt.Sprint(k)
		}
		return ""
	}
	join := func(items []string) string { return strings.Join(items, " ") }
	sum := func(remove bool) func(testing.TB) {
		return func(tb testing.TB) {
			total := 0
			Conserved(tb, 1, []int{5, 7, 9}, func() string { return fmt.Sprint(total) }, func(v int) func() {
				total += v
				return func() {
					if remove || v != 7 {
						total -= v
					}
				}
			})
		}
	}
	type counter struct{ seen int }
	keep := func(reset bool) func(testing.TB) {
		return func(tb testing.TB) {
			NoLeftover(tb, func() *counter { return &counter{} }, []int{1, 2, 3}, func(c *counter, v int) string {
				if reset {
					c.seen = 0
				}
				c.seen = max(c.seen, v)
				return fmt.Sprint(c.seen)
			})
		}
	}
	for _, c := range []struct {
		name         string
		right, wrong func(testing.TB)
	}{
		{"P1", func(tb testing.TB) { Deterministic(tb, func() string { return fmt.Sprint(len(set)) }) },
			func(tb testing.TB) { Deterministic(tb, firstOf) }},
		{"P2", func(tb testing.TB) {
			OrderFree(tb, 1, []string{"a", "b", "c"}, func(s []string) string { slices.Sort(s); return join(s) })
		}, func(tb testing.TB) { OrderFree(tb, 1, []string{"a", "b", "c"}, join) }},
		{"P3", sum(true), sum(false)},
		{"P3 parts", func(tb testing.TB) { SumOfParts(tb, map[string]int64{"a": 1, "b": 0}, map[string]int64{"a": 1}) },
			func(tb testing.TB) { SumOfParts(tb, map[string]int64{"a": 1}, map[string]int64{"a": 2}) }},
		{"P3 no parts", func(tb testing.TB) { SumOfParts(tb, nil, map[string]int64{"a": 0}) },
			func(tb testing.TB) { SumOfParts(tb, map[string]int64{"a": 1}, nil) }},
		{"P4", func(tb testing.TB) { Finite(tb, "score", 1, -1, 1) }, func(tb testing.TB) { Finite(tb, "score", 1.1, -1, 1) }},
		{"P4 NaN", func(tb testing.TB) { Finite(tb, "score", -1, -1, 1) }, func(tb testing.TB) { Finite(tb, "score", math.NaN(), -1, 1) }},
		{"P5", func(tb testing.TB) { a, b := uint8(2), uint8(1); NoWrap(tb, "a-b", a-b, Pos(a), Neg(b)) },
			func(tb testing.TB) { a, b := uint8(1), uint8(2); NoWrap(tb, "a-b", a-b, Pos(a), Neg(b)) }},
		{"P5 int64", func(tb testing.TB) { a := int64(math.MinInt64); NoWrap(tb, "a", a, Pos(a)) },
			func(tb testing.TB) { a := int64(math.MaxInt64); NoWrap(tb, "a+1", a+1, Pos(a), Pos(1)) }},
		{"P6", func(tb testing.TB) { Monotone(tb, []int{1, 1, 2}, func(v int) float64 { return float64(v) }) },
			func(tb testing.TB) { Monotone(tb, []int{1, 2, 3}, func(v int) float64 { return float64(-v) }) }},
		{"P6 NaN", func(tb testing.TB) { Monotone(tb, []int{0}, func(int) float64 { return 0 }) },
			func(tb testing.TB) { Monotone(tb, []int{0}, func(int) float64 { return math.NaN() }) }},
		{"P10", keep(true), keep(false)},
	} {
		t.Run(c.name, func(t *testing.T) {
			right, wrong := &failures{TB: t}, &failures{TB: t}
			c.right(right)
			must.Zero(t, right.n)
			c.wrong(wrong)
			must.Positive(t, wrong.n)
		})
	}
}
