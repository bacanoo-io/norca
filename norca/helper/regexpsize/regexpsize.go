// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package regexpsize tells how large a regular expression becomes, without
// compiling it. A short one can compile to millions of instructions. The time
// of a match grows with the length of the text times the size.
package regexpsize

import (
	"errors"
	"regexp/syntax"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxReadWork is the largest ReadWork of an expression that is parsed.
const MaxReadWork = 10_000

// ErrTooMuchToRead is returned for an expression that would take the parser too
// long.
var ErrTooMuchToRead = errors.New("the pattern is too complex to read: it is too long, or has too many character classes such as \\p{L} " +
	"or, when it ignores case, too many large ranges of characters")

// ReadWork returns the work of parsing an expression, from its text alone: five
// plain characters are 1. It may be too high for a text that only looks like a
// class or a range, but not too low.
func ReadWork(expr string) int64 {
	work := int64(len(expr))/5 +
		30*int64(strings.Count(expr, `\p`)+strings.Count(expr, `\P`)) +
		// The parser looks for the end of the name in all that follows.
		5*int64(strings.Count(expr, "[:"))
	if !ignoresCase(expr) {
		return work
	}
	work *= 2
	// Each character of a range is looked up for its other cases.
	for _, rest, ok := strings.Cut(expr, "-"); ok; _, rest, ok = strings.Cut(rest, "-") {
		work += rangeEnd(rest) / 100
	}
	return work
}

// ignoresCase reports whether a group of flags in the expression has an i.
func ignoresCase(expr string) bool {
	for _, rest, ok := strings.Cut(expr, "(?"); ok; _, rest, ok = strings.Cut(rest, "(?") {
		flags := rest[:len(rest)-len(strings.TrimLeft(rest, "imsU-"))]
		if strings.Contains(flags, "i") {
			return true
		}
	}
	return false
}

// rangeEnd returns the character that ends the range whose "-" is before rest,
// or one behind it. No character after the last one with two cases counts.
func rangeEnd(rest string) int64 {
	const last = 0x1ffff
	r, _ := utf8.DecodeRuneInString(rest)
	if r != '\\' {
		return min(int64(r), last)
	}
	hex, ok := strings.CutPrefix(rest, `\x{`)
	if !ok {
		return 0x1ff // the largest of the other escapes, \777
	}
	hex, _, _ = strings.Cut(hex, "}")
	n, err := strconv.ParseInt(hex, 16, 64)
	if err != nil {
		return last
	}
	return min(n, last)
}

// Of returns about how many instructions an expression compiles to, and the
// size of its character classes, which repeated instructions share. An
// expression above MaxReadWork is not parsed.
func Of(expr string) (size, classes int64, err error) {
	if ReadWork(expr) > MaxReadWork {
		return 0, 0, ErrTooMuchToRead
	}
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
