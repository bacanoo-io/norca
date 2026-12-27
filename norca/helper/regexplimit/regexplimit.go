// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package regexplimit has the limits for the regular expressions that a server
// compiles for others: those of jobs, of the filters of requests and of the
// selectors of ACL binding rules. The size is found out before an expression is
// compiled, because a short one can need much time and memory. For the same
// reason it has the limits for the filters and selectors themselves.
package regexplimit

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/regexpsize"
	"github.com/hashicorp/go-bexpr"
	"github.com/hashicorp/go-bexpr/grammar"
)

const (
	// MaxSize is the largest size of one expression, see Size.
	MaxSize = 10_000

	// MaxTotal is the largest size of all expressions of one job, filter or
	// selector together.
	MaxTotal = 100_000

	// maxTotalRead is the largest work of parsing them, see CheckRead.
	maxTotalRead = 10 * regexpsize.MaxReadWork

	// MaxFilterLength is the largest length of a filter or selector in bytes.
	MaxFilterLength = 100_000

	// maxFilterDepth is how deep parentheses may be nested. A filter with more
	// would not pass maxFilterSteps either, so nothing else is refused here;
	// but it is known before the parser starts.
	maxFilterDepth = 6

	// maxFilterSteps is the work of the parser, in expressions of its grammar.
	// A filter with a thousand IDs joined with "or" stays below it.
	maxFilterSteps = 1_000_000
)

var (
	errTotalRead     = errors.New("the patterns together are too complex to read: use fewer or shorter ones, or fewer character classes")
	errFilterComplex = errors.New("the filter is too complex: use fewer terms or fewer nested parentheses")
)

// Size returns the size of an expression: about the number of the instructions
// and of the parts of character classes that it compiles to. An expression that
// does not compile, or is larger than MaxSize, is an error.
func Size(expr string) (int64, error) {
	size, classes, err := regexpsize.Of(expr)
	if err != nil {
		return 0, err
	}
	if size += classes; size > MaxSize {
		return 0, fmt.Errorf("the pattern %s is too large: its size is %d, and the limit is %d", shorten(expr), size, MaxSize)
	}
	return size, nil
}

// Compile compiles an expression that Size accepts.
func Compile(expr string) (*regexp.Regexp, error) {
	if _, err := Size(expr); err != nil {
		return nil, err
	}
	return regexp.Compile(expr)
}

// CheckRead checks the work of parsing all expressions of a job, filter or
// selector together, from their texts alone. One that is refused by itself is
// not parsed and does not count: Size has the error for it.
func CheckRead(exprs []string) error {
	var work int64
	for _, expr := range exprs {
		if w := regexpsize.ReadWork(expr); w <= regexpsize.MaxReadWork {
			work += w
		}
	}
	if work > maxTotalRead {
		return errTotalRead
	}
	return nil
}

// CheckTotal checks the size of all expressions of a job, filter or selector
// together.
func CheckTotal(size int64) error {
	if size > MaxTotal {
		return fmt.Errorf("the patterns are too large: their size together is %d, and the limit is %d", size, MaxTotal)
	}
	return nil
}

// NewFilter reads a filter or selector within the limits. The expressions in it
// are checked here, because go-bexpr compiles them without a limit when it
// evaluates the filter.
func NewFilter(expr string) (*bexpr.Evaluator, error) {
	if len(expr) > MaxFilterLength {
		return nil, fmt.Errorf("the filter is too long: it has %d bytes, and the limit is %d", len(expr), MaxFilterLength)
	}
	if filterDepth(expr) > maxFilterDepth {
		return nil, fmt.Errorf("the parentheses of the filter are nested deeper than %d", maxFilterDepth)
	}
	filter, err := bexpr.CreateEvaluator(expr, bexpr.WithMaxExpressions(maxFilterSteps))
	if err != nil {
		// The parser has no type for this error.
		if strings.Contains(err.Error(), "max number of expres") {
			return nil, errFilterComplex
		}
		return nil, err
	}
	if !strings.Contains(expr, "matches") {
		return filter, nil
	}

	// The evaluator does not give out what it has parsed.
	parsed, err := grammar.Parse("", []byte(expr), grammar.MaxExpressions(maxFilterSteps))
	if err != nil {
		return nil, err
	}
	patterns, err := filterPatterns(nil, parsed)
	if err != nil {
		return nil, err
	}
	if err := CheckRead(patterns); err != nil {
		return nil, err
	}
	var total int64
	for _, pattern := range patterns {
		size, err := Size(pattern)
		if err != nil {
			return nil, err
		}
		total += size
	}
	if err := CheckTotal(total); err != nil {
		return nil, err
	}
	return filter, nil
}

// filterDepth returns how deep the parentheses of a filter are nested, without
// those in quoted texts. A quote always ends at the next one of its kind.
func filterDepth(expr string) int {
	var quote byte
	depth, deepest := 0, 0
	for i := range len(expr) {
		switch c := expr[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '`':
			quote = c
		case c == '(':
			depth++
			deepest = max(deepest, depth)
		case c == ')':
			depth--
		}
	}
	return deepest
}

// filterPatterns appends the regular expressions of a parsed filter to patterns.
func filterPatterns(patterns []string, parsed any) ([]string, error) {
	switch e := parsed.(type) {
	case *grammar.MatchExpression:
		if e.Operator == grammar.MatchMatches || e.Operator == grammar.MatchNotMatches {
			patterns = append(patterns, e.Value.Raw)
		}
		return patterns, nil
	case *grammar.UnaryExpression:
		return filterPatterns(patterns, e.Operand)
	case *grammar.CollectionExpression:
		return filterPatterns(patterns, e.Inner)
	case *grammar.BinaryExpression:
		patterns, err := filterPatterns(patterns, e.Left)
		if err != nil {
			return nil, err
		}
		return filterPatterns(patterns, e.Right)
	default:
		return nil, fmt.Errorf("unknown part of a filter: %T", parsed)
	}
}

// shorten quotes an expression for an error, a long one only in part.
func shorten(expr string) string {
	const letters = 60
	n := 0
	for i := range expr {
		if n == letters {
			return fmt.Sprintf("%q...", expr[:i])
		}
		n++
	}
	return fmt.Sprintf("%q", expr)
}
