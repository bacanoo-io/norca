// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package syntax_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/syntax"
)

// CheckNumber takes a number without writing it when its exponent and its
// mantissa bound its digits (review of fix/rigger-review-2026-12-01, item
// A7); it refuses exactly what NumberText refuses, near the bound too.
func TestCheckNumber_AsNumberText(t *testing.T) {
	t.Parallel()

	texts := []string{
		"0", "1", "-1", "0.5", "123456789.987654321", "1e999", "-1e999", "1e1000", "1e-999", "1e-1000",
		"9.99e999", "1.5e-998", "1e-1001", "3e998",
	}

	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: numbers of a test, the same in each run
	for range 300 {
		texts = append(texts, fmt.Sprintf("%d.%de%d", rng.IntN(1000), rng.IntN(1_000_000), rng.IntN(2200)-1100))
	}

	quotients := [][2]string{{"1", "3"}, {"2", "7"}, {"1", "1e900"}, {"1e-500", "3"}, {"1e-700", "7"}}

	values := make([]cty.Value, 0, len(texts)+len(quotients))

	for _, text := range texts {
		v, err := cty.ParseNumberVal(text)
		if err != nil {
			t.Fatal(text, err)
		}

		values = append(values, v)
	}

	for _, q := range quotients {
		a, _ := cty.ParseNumberVal(q[0])
		b, _ := cty.ParseNumberVal(q[1])
		values = append(values, a.Divide(b))
	}

	for _, v := range values {
		_, want := syntax.NumberText(v.AsBigFloat())
		if got := syntax.CheckNumber(v); (got == nil) != (want == nil) {
			t.Errorf("CheckNumber(%s) = %v, NumberText refuses it: %v", v.AsBigFloat().Text('g', 10), got, want)
		}
	}
}
