// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package boundedproc

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// testMemory is the memory of the children of the tests.
const testMemory = 256 << 20

// TestMain runs the test binary as a child when a test starts it so.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "limit":
			if err := Limit(testMemory); err != nil {
				panic(err)
			}

			takeMemory()
		case "watch":
			Watch(testMemory)
			takeMemory()
		case "stack":
			debugStack(0)
		}
	}

	os.Exit(m.Run())
}

func takeMemory() {
	for keep := [][]byte{}; ; {
		keep = append(keep, bytes.Repeat([]byte{1}, 1<<20))
	}
}

func debugStack(n int) int {
	if n == 0 {
		if err := Limit(testMemory); err != nil {
			panic(err)
		}
	}

	return debugStack(n+1) + 1
}

// A child that takes too much ends, and its error stream says why.
func TestChild(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	must.NoError(t, err)

	for mode, want := range map[string]error{"limit": ErrMemory, "watch": ErrMemory, "stack": ErrStack} {
		if mode == "limit" && !MemoryLimited {
			continue
		}

		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			stderr := &Stderr{}
			cmd := exec.CommandContext(t.Context(), exe, mode)
			cmd.Stderr = stderr
			must.Error(t, cmd.Run())

			kind, detail := Cause(stderr.String())
			must.ErrorIs(t, kind, want)
			must.StrHasPrefix(t, "fatal error: ", detail)
		})
	}
}

func TestMaxStack(t *testing.T) {
	t.Parallel()

	must.Eq(t, 128<<20, MaxStack(1<<30))
	must.Eq(t, 8<<20, MaxStack(1<<20))
	must.Eq(t, 256<<20, MaxStack(8<<30))
}

func TestStderr(t *testing.T) {
	t.Parallel()

	b := &Stderr{}
	n, err := io.Copy(b, strings.NewReader("the beginning"+strings.Repeat("x", 2*stderrHead)))
	must.NoError(t, err)
	must.Eq(t, int64(len("the beginning")+2*stderrHead), n)
	must.Eq(t, stderrHead, len(b.String()))
	must.StrHasPrefix(t, "the beginning", b.String())
}
