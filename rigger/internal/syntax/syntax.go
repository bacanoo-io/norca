// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package syntax parses HCL that others wrote, within bounds. The parser
// and the evaluation of HCL recurse as deep as the text makes them, and a
// stack overflow ends the process of the host: no recover catches one. The
// bounds are checked on the tokens, whose scanner does not recurse.
package syntax

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/bacanoo-io/norca/rigger/internal/indexmark"
	"github.com/bacanoo-io/norca/rigger/internal/runtimeval"
)

// The bounds of one text.
const (
	// MaxDepth bounds the nesting of brackets, blocks and templates.
	MaxDepth = 256
	// MaxOperators bounds what deepens an expression, or the value it
	// gives, without nesting: operators, and the closing brackets of
	// indexes, tuples, objects and blocks. It is a bound on the whole text,
	// so no rule of where an expression ends has to be copied from the
	// parser.
	MaxOperators = 20000
	// MaxNumberDigits bounds the digits of a number literal as it is written
	// without its exponent: those before the point, without zeros in front,
	// and those after it. 1e999 has 1000, and so has 1e-1000. A
	// number is kept with 512 bits, about 154 digits, so the bound is far
	// from any number that is kept exactly; what it stops is the writing of
	// the number, which takes time by the square of its digits and is
	// done where no time limit is looked at (9 seconds for 1e4000000).
	MaxNumberDigits = 1000
)

// Summary is the summary of the diagnostic of a text over a bound.
const Summary = "Text too complex"

// SummaryConstant is the summary of the diagnostic of a for expression
// where a constant is read.
const SummaryConstant = "Not a constant"

var (
	errDepth     = fmt.Errorf("it is nested more than %d deep, the limit of the engine", MaxDepth)
	errOperators = fmt.Errorf("it has more than %d operators and brackets, the limit of the engine", MaxOperators)
	errNumber    = fmt.Errorf("it has a number of more than %d digits, the limit of the engine", MaxNumberDigits)
)

// ParseConfig is hclsyntax.ParseConfig within the bounds. A text over one
// gives no file. The tree is guarded (guard), and its expressions are
// prepared for an evaluation within bounds (instrument).
func ParseConfig(src []byte, filename string) (*hcl.File, hcl.Diagnostics) {
	return ParseConfigWithin(src, filename, nil)
}

// ParseConfigWithin is ParseConfig that gives take the number of the tokens
// of the text before it is parsed (Tokens): what the syntax of the text
// keeps grows with them, 85 bytes for each token of a list of numbers.
// When take returns an error, the text is not parsed. A nil take takes
// every text.
func ParseConfigWithin(src []byte, filename string, take func(tokens int) hcl.Diagnostics) (*hcl.File, hcl.Diagnostics) {
	return parseConfig(src, filename, take, true)
}

// parseConfig parses a file within the bounds; its comparisons refuse a
// runtime value when guardComparisons is set.
func parseConfig(
	src []byte, filename string, take func(tokens int) hcl.Diagnostics, guardComparisons bool,
) (*hcl.File, hcl.Diagnostics) {
	tokens, _ := hclsyntax.LexConfig(src, filename, hcl.InitialPos) // the parser reports what does not scan
	if diags := check(tokens); diags.HasErrors() {
		return nil, diags
	}

	if take != nil {
		if diags := take(Tokens(tokens)); diags.HasErrors() {
			return nil, diags
		}
	}

	file, diags := hclsyntax.ParseConfig(src, filename, hcl.InitialPos)
	if body, ok := hclBody(file); ok {
		if guardComparisons {
			runtimeval.GuardComparisons(body)
		}

		indexmark.Rewrite(body)
		instrument(body)
	}

	return file, diags
}

// ParseTestConfig is ParseConfig for a file of tests, whose comparisons
// read a runtime value: an assertion reads what a module rendered, where a
// runtime value is a placeholder, a known string. The rest of guard and
// instrument hold.
func ParseTestConfig(src []byte, filename string) (*hcl.File, hcl.Diagnostics) {
	return parseConfig(src, filename, nil, false)
}

// guard changes what the language does, once, on a tree a module or a stack
// is evaluated from: its comparisons refuse a runtime value
// (runtimeval.GuardComparisons), and an index keeps the marks of its key
// (indexmark.Rewrite). ParseExpression does not guard its tree: it parses
// the show_if of a form, which the form reads.
func guard(n hclsyntax.Node) {
	runtimeval.GuardComparisons(n)
	indexmark.Rewrite(n)
}

// hclBody returns the body of the native syntax of a parsed file.
func hclBody(file *hcl.File) (*hclsyntax.Body, bool) {
	if file == nil {
		return nil, false
	}

	body, ok := file.Body.(*hclsyntax.Body)

	return body, ok
}

// ParseExpression is hclsyntax.ParseExpression within the bounds.
func ParseExpression(src []byte, filename string) (hclsyntax.Expression, hcl.Diagnostics) {
	tokens, _ := hclsyntax.LexExpression(src, filename, hcl.InitialPos) // the parser reports what does not scan
	if diags := check(tokens); diags.HasErrors() {
		return nil, diags
	}

	expr, diags := hclsyntax.ParseExpression(src, filename, hcl.InitialPos)
	if expr != nil {
		instrument(expr)
	}

	return expr, diags
}

// ParseTemplate is hclsyntax.ParseTemplate within the bounds. The tree is
// guarded (guard) and prepared for an evaluation within bounds
// (instrument).
func ParseTemplate(src []byte, filename string) (hclsyntax.Expression, hcl.Diagnostics) {
	tokens, _ := hclsyntax.LexTemplate(src, filename, hcl.InitialPos) // the parser reports what does not scan
	if diags := check(tokens); diags.HasErrors() {
		return nil, diags
	}

	expr, diags := hclsyntax.ParseTemplate(src, filename, hcl.InitialPos)
	if expr != nil {
		guard(expr)
		instrument(expr)
	}

	return expr, diags
}

// closerOf returns the token that closes what t opens.
func closerOf(t hclsyntax.TokenType) (hclsyntax.TokenType, bool) {
	switch t { //nolint:exhaustive // only the tokens that open
	case hclsyntax.TokenOParen:
		return hclsyntax.TokenCParen, true
	case hclsyntax.TokenOBrack:
		return hclsyntax.TokenCBrack, true
	case hclsyntax.TokenOBrace:
		return hclsyntax.TokenCBrace, true
	case hclsyntax.TokenOQuote:
		return hclsyntax.TokenCQuote, true
	case hclsyntax.TokenOHeredoc:
		return hclsyntax.TokenCHeredoc, true
	case hclsyntax.TokenTemplateInterp, hclsyntax.TokenTemplateControl:
		return hclsyntax.TokenTemplateSeqEnd, true
	default:
		return hclsyntax.TokenNil, false
	}
}

// deepens reports a token that counts against MaxOperators.
func deepens(t hclsyntax.TokenType) bool {
	switch t { //nolint:exhaustive // only the tokens that deepen
	case hclsyntax.TokenQuestion, hclsyntax.TokenBang, hclsyntax.TokenMinus, hclsyntax.TokenPlus,
		hclsyntax.TokenStar, hclsyntax.TokenSlash, hclsyntax.TokenPercent,
		hclsyntax.TokenEqualOp, hclsyntax.TokenNotEqual, hclsyntax.TokenAnd, hclsyntax.TokenOr,
		hclsyntax.TokenGreaterThan, hclsyntax.TokenGreaterThanEq, hclsyntax.TokenLessThan, hclsyntax.TokenLessThanEq,
		hclsyntax.TokenTemplateControl, hclsyntax.TokenCBrack, hclsyntax.TokenCBrace:
		return true
	default:
		return false
	}
}

// Tokens is the number of the tokens of a text that its syntax keeps: all
// but the line breaks, the comments and the end.
func Tokens(tokens hclsyntax.Tokens) int {
	n := 0

	for _, t := range tokens {
		switch t.Type { //nolint:exhaustive // only the tokens the syntax does not keep
		case hclsyntax.TokenNewline, hclsyntax.TokenComment, hclsyntax.TokenEOF:
		default:
			n++
		}
	}

	return n
}

// signOfNumber reports the minus at i that is the sign of the number
// literal after it: one that follows no operand. A file of values with
// many negative numbers is no deeper for them, and JSON takes them.
func signOfNumber(tokens hclsyntax.Tokens, i int) bool {
	if tokens[i].Type != hclsyntax.TokenMinus || i+1 >= len(tokens) || tokens[i+1].Type != hclsyntax.TokenNumberLit {
		return false
	}

	if i == 0 {
		return true
	}

	switch tokens[i-1].Type { //nolint:exhaustive // only the tokens that end an operand
	case hclsyntax.TokenNumberLit, hclsyntax.TokenIdent, hclsyntax.TokenCParen, hclsyntax.TokenCBrack,
		hclsyntax.TokenCBrace, hclsyntax.TokenCQuote, hclsyntax.TokenCHeredoc:
		return false
	default:
		return true
	}
}

// check reports the first token over a bound. A closer that does not match
// closes nothing: the parser may still be inside what is open.
func check(tokens hclsyntax.Tokens) hcl.Diagnostics {
	open := make([]hclsyntax.TokenType, 0, MaxDepth)

	var operators int

	for i, t := range tokens {
		if t.Type == hclsyntax.TokenNumberLit && overDigits(t.Bytes) {
			return tooComplex(errNumber, t.Range)
		}

		if deepens(t.Type) && !signOfNumber(tokens, i) {
			operators++
			if operators > MaxOperators {
				return tooComplex(errOperators, t.Range)
			}
		}

		if closer, ok := closerOf(t.Type); ok {
			if len(open) == MaxDepth {
				return tooComplex(errDepth, t.Range)
			}

			open = append(open, closer)
		} else if len(open) > 0 && open[len(open)-1] == t.Type {
			open = open[:len(open)-1]
		}
	}

	return nil
}

// overDigits reports a number literal that has more than MaxNumberDigits
// digits when it is written without its exponent: its digits before the
// point and after it, once the exponent has moved the point. The literal is
// digits, then a point and digits, then e or E, a sign and digits, each
// part after the first only when written; what the scanner gives as a
// number and is not one is left to the parser.
func overDigits(lit []byte) bool {
	mantissa, exponent := lit, []byte(nil)
	if i := bytes.IndexAny(lit, "eE"); i >= 0 {
		mantissa, exponent = lit[:i], lit[i+1:]
	}

	whole, fraction, _ := bytes.Cut(mantissa, []byte("."))

	// Zeros before the first digit are no digits of the number: 0.5.
	whole = bytes.TrimLeft(whole, "0")

	exp := 0

	if len(exponent) > 0 {
		digits := bytes.TrimLeft(bytes.TrimLeft(exponent, "+-"), "0")

		// More digits than the bound has: over it, whatever they are.
		if len(digits) > len(strconv.Itoa(MaxNumberDigits)) {
			return true
		}

		// The scanner gives digits here; none left after the zeros is 0.
		exp, _ = strconv.Atoi(string(digits))
		if exponent[0] == '-' {
			exp = -exp
		}
	}

	return max(len(whole)+exp, 0)+max(len(fraction)-exp, 0) > MaxNumberDigits
}

func tooComplex(err error, rng hcl.Range) hcl.Diagnostics {
	return hcl.Diagnostics{{
		Severity: hcl.DiagError, Summary: Summary,
		Detail: "The text can't be read: " + err.Error() + ".", Subject: rng.Ptr(),
	}}
}

// ErrJSON is the error of JSON over the bound.
var ErrJSON = errors.New("the JSON can't be read")

// CheckJSON refuses JSON nested deeper than MaxDepth: the decoder of cty
// recurses with it, without a bound of its own.
func CheckJSON(src []byte) error {
	var (
		depth             int
		inString, escaped bool
	)

	for _, c := range src {
		switch {
		case escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case inString:
		case c == '[' || c == '{':
			depth++
			if depth > MaxDepth {
				return fmt.Errorf("%w: %w", ErrJSON, errDepth)
			}
		case (c == ']' || c == '}') && depth > 0:
			depth--
		}
	}

	return nil
}
