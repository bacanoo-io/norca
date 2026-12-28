// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package subproc

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestLog(t *testing.T) {
	ci.Parallel(t)

	long := strings.Repeat("x", 70_000)
	for _, tc := range []struct {
		name, in string
		lines    []string
	}{
		{name: "nothing"},
		{name: "last line without an end", in: "a\nb", lines: []string{"a", "b"}},
		{name: "Windows line ends", in: "a\r\nb\r\n", lines: []string{"a", "b"}},
		{name: "a long line", in: "first\n" + long + "\nlast\n", lines: []string{"first", long, "last"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged []string
			got := Log(strings.NewReader(tc.in), func(_ string, args ...any) {
				must.Eq(t, "OUTPUT", args[0].(string))
				logged = append(logged, args[1].(string))
			})
			must.Eq(t, tc.lines, logged)
			must.Eq(t, strings.Join(tc.lines, "\n"), got)
		})
	}
}

// An error of the reader ends the output and is logged.
func TestLog_ReadError(t *testing.T) {
	ci.Parallel(t)

	broken := errors.New("broken")
	var logged []any
	got := Log(io.MultiReader(strings.NewReader("a\n"), iotest.ErrReader(broken)), func(_ string, args ...any) {
		logged = append(logged, args[1])
	})
	must.Eq(t, "a", got)
	must.Len(t, 2, logged)
	must.Eq(t, "a", logged[0].(string))
	must.ErrorIs(t, logged[1].(error), broken)
}
