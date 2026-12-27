// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package regexpsize tells how large a regular expression becomes, without
// compiling it. A short one can compile to millions of instructions. The time
// of a match grows with the length of the text times the size.
package regexpsize

import "regexp/syntax"

// Of returns about how many instructions an expression compiles to, and the
// size of its character classes, which repeated instructions share.
func Of(expr string) (size, classes int64, err error) {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return 0, 0, err
	}
	size, classes = of(re)
	return size, classes, nil
}

func of(re *syntax.Regexp) (size, classes int64) {
	for _, sub := range re.Sub {
		s, c := of(sub)
		size += s
		classes += c
	}
	switch re.Op {
	case syntax.OpLiteral:
		size = int64(len(re.Rune))
	case syntax.OpCharClass:
		size, classes = 1, int64(len(re.Rune))/4
	case syntax.OpRepeat:
		// x{2,5} is xx(x(x(x)?)?)?, and x{2,} is xx+.
		n := max(re.Min, 1)
		if re.Max > re.Min {
			n = re.Max
		}
		size = int64(n) * (size + 1)
	default:
		size++
	}
	return size, classes
}

// CompileWork returns the work of compiling an expression, and MatchWork that
// of matching a text of n bytes. A unit takes at most about a microsecond.
func CompileWork(size, classes int64) int64 { return 4 * (size + classes) }

// MatchWork returns the work of matching a text of n bytes, see CompileWork.
func MatchWork(size int64, n int) int64 { return 1 + int64(n)*(size+8)/128 }
