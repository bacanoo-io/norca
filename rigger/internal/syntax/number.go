// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package syntax

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// ErrDigits is the error of a number too long to write: the time to write
// one grows by the square of its digits. A literal is bounded as the text
// is read (MaxNumberDigits); this is the same bound for a number that was
// computed, or read from JSON.
var ErrDigits = fmt.Errorf("the number has more than %d digits, the limit of the engine", MaxNumberDigits)

// The binary exponents past which a number has more digits than the bound
// whatever its digits are: before the point from 2^3322, which is over
// 10^1000, and after it under 2^-3326, which is under 10^-1001 (a digit of
// ten is 3.3219 bits). Between them the text of the number is short.
const (
	maxWholeExp    = MaxNumberDigits * 3322 / 1000
	minFractionExp = -(MaxNumberDigits+1)*3322/1000 - 1
)

// NumberText writes a finite number in digits, without an exponent, or
// returns ErrDigits. The exponent is read first, which costs nothing: a
// number far over the bound is refused before any of it is written. The
// digits are counted as those of a literal are, so that a number written
// into a text the engine reads again is read there.
func NumberText(n *big.Float) (string, error) {
	if exp := n.MantExp(nil); exp > maxWholeExp || exp < minFractionExp {
		return "", ErrDigits
	}

	text := n.Text('f', -1)

	whole, fraction, _ := strings.Cut(strings.TrimPrefix(text, "-"), ".")
	if len(strings.TrimLeft(whole, "0"))+len(fraction) > MaxNumberDigits {
		return "", ErrDigits
	}

	return text, nil
}

// CheckNumber returns ErrDigits for a known number of v, unmarked, over the
// bound; nil for anything else, an infinite number too, which has no
// digits.
func CheckNumber(v cty.Value) error {
	v, _ = v.Unmark()
	if v.IsNull() || !v.IsKnown() || v.Type() != cty.Number {
		return nil
	}

	n := v.AsBigFloat()
	if n.IsInf() || digitsAtMost(n) <= MaxNumberDigits {
		return nil
	}

	_, err := NumberText(n)

	return err
}

// digitsAtMost is a bound of the digits NumberText counts for a finite n,
// read from its exponent and the bits of its mantissa, without writing it:
// an operator checks each result, and writing a number is most of the time
// of an arithmetic operator (review of fix/rigger-review-2026-12-01, A7).
// A number under 2^exp has at most exp*log10(2)+1 digits before the point;
// one of m bits of mantissa has at most m-exp bits after it, each of which
// is a decimal digit (2^-k is 5^k/10^k), and the shortest text has no more.
func digitsAtMost(n *big.Float) int {
	exp := n.MantExp(nil)

	whole := 0
	if exp > 0 {
		whole = exp*30103/100000 + 1
	}

	return whole + max(0, int(n.MinPrec())-exp)
}

// CheckNumbers returns ErrDigits for the first known number of v over the
// bound, at any depth.
func CheckNumbers(v cty.Value) error {
	return cty.Walk(v, func(_ cty.Path, v cty.Value) (bool, error) {
		return true, CheckNumber(v)
	})
}

// CheckStringNumbers returns ErrDigits for the first known string of v, at
// any depth, that is a number over the bound once converted: what a
// function that writes a string as a number (format with %d) would write.
func CheckStringNumbers(v cty.Value) error {
	return cty.Walk(v, func(_ cty.Path, v cty.Value) (bool, error) {
		v, _ = v.Unmark()
		if v.IsNull() || !v.IsKnown() || v.Type() != cty.String {
			return true, nil
		}

		n, err := cty.ParseNumberVal(v.AsString())
		if err != nil {
			return true, nil //nolint:nilerr // a string that is no number writes no digits
		}

		return true, CheckNumber(n)
	})
}

// checkedOps are the arithmetic operators of HCL, the minus before an
// operand too, each with a result of more digits than the bound as its
// error: an operator is where a number
// grows without a function (1e999 * 1e999), and a number is written
// wherever it becomes a string, in a template too.
var checkedOps = map[*hclsyntax.Operation]*hclsyntax.Operation{
	hclsyntax.OpAdd:      checkedOp(hclsyntax.OpAdd),
	hclsyntax.OpSubtract: checkedOp(hclsyntax.OpSubtract),
	hclsyntax.OpMultiply: checkedOp(hclsyntax.OpMultiply),
	hclsyntax.OpDivide:   checkedOp(hclsyntax.OpDivide),
	hclsyntax.OpModulo:   checkedOp(hclsyntax.OpModulo),
	// The minus before an operand makes a number of a string as well.
	hclsyntax.OpNegate: checkedOp(hclsyntax.OpNegate),
}

// checkedOp returns op with its result checked. Its parameters keep their
// types, which HCL converts the operands to, and let everything through:
// the function of op keeps its own rules for null, unknown and marked
// operands.
func checkedOp(op *hclsyntax.Operation) *hclsyntax.Operation {
	f := op.Impl

	params := f.Params()
	for i := range params {
		params[i].AllowNull, params[i].AllowUnknown, params[i].AllowDynamicType, params[i].AllowMarked = true, true, true, true
	}

	return &hclsyntax.Operation{
		Type: op.Type,
		Impl: function.New(&function.Spec{
			Description: f.Description(),
			Params:      params,
			Type:        f.ReturnTypeForValues,
			Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
				v, err := f.Call(args)
				if err != nil {
					return v, err
				}

				if err := CheckNumber(v); err != nil {
					return cty.NilVal, err
				}

				return v, nil
			},
		}),
	}
}
