// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package logging

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
)

// Random lines in random writes, with files of 1 to 200 bytes, or around the 32 kB in which the
// writer looks for the end of a line. Nothing is lost, no file is too large, and a line that ends
// in the same write is not cut between two files.
func TestFileRotator_Random(t *testing.T) {
	for seed := range int64(1500) {
		r := rand.New(rand.NewSource(seed))
		size, longest, total := 1+r.Intn(200), 0, 4000
		if seed%3 == 0 {
			size, total = lineScanLimit-20+r.Intn(3000), 150000
		}
		longest = min(size-1, 1000) // without the newline
		dir := t.TempDir()
		fr, err := NewFileRotator(dir, "out", 1000000, int64(size), testlog.HCLogger(t))
		must.NoError(t, err)
		var all []byte
		for len(all) < total {
			var p []byte
			for range 1 + r.Intn(4) {
				p = append(append(p, bytes.Repeat([]byte("x"), r.Intn(longest+1))...), '\n')
			}
			all = append(all, p...)
			n, err := fr.Write(p)
			must.NoError(t, err)
			must.Eq(t, len(p), n)
		}
		must.NoError(t, fr.Close())
		var got []byte
		for i := range fr.logFileIdx + 1 {
			b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("out.%d", i)))
			must.NoError(t, err)
			must.LessEq(t, size, len(b), must.Sprintf("seed %d file %d", seed, i))
			if len(b) > 0 {
				must.Eq(t, byte('\n'), b[len(b)-1], must.Sprintf("seed %d file %d of %d ends in a line", seed, i, size))
			}
			got = append(got, b...)
		}
		must.True(t, bytes.Equal(all, got), must.Sprintf("seed %d: %d bytes of %d", seed, len(got), len(all)))
	}
}
