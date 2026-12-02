// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// chainLength is the number of locals of a chain in the tests of its time:
// about what one file of locals within the limit of a file (1 MiB) holds.
const chainLength = 30000

// chainBound is the time a chain of chainLength locals may take: far above
// what it takes when each local costs the same (well under a second), far
// below what it took when each local cost as much as all the locals before
// it (a minute). The race detector slows both down several times: with
// -race the chain took 11 s on a busy machine, so the bound is wider there.
const chainBound = 10 * time.Second * raceSlowdown

// localChain is a locals block of n locals, each reading the one before:
// a0 = "x", a1 = local.a0, and so on.
func localChain(n int) string {
	var b strings.Builder

	b.WriteString("locals {\n  a0 = \"x\"\n")

	for i := 1; i < n; i++ {
		fmt.Fprintf(&b, "  a%d = local.a%d\n", i, i-1)
	}

	b.WriteString("}\n")

	return b.String()
}

// A value is evaluated after the values it reads, however it names them:
// as an attribute, as an index with the name, or the whole root, which
// reads every other value of it. The locals of the tests are named so that
// the order of the names is not the order of the references.
func TestEvaluate_ValueReferences(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		locals   string
		output   string // the output local.a as JSON
		expected string // in the diagnostics
	}{
		{name: "an attribute", locals: "z = 1\n  a = local.z", output: "1"},
		{name: "an index with the name", locals: "z = 1\n  a = local[\"z\"]", output: "1"},
		{name: "an index with the name, then an attribute", locals: "z = { n = 1 }\n  a = local[\"z\"].n", output: "1"},
		{name: "the whole root", locals: "z = 1\n  y = 2\n  a = keys(local)", output: `["y","z"]`},
		{name: "a name that is computed", locals: "z = 1\n  y = \"z\"\n  a = local[local.y]", output: "1"},
		{name: "a for expression over the root", locals: "z = 1\n  y = 2\n  a = [for k, v in local : \"${k}=${v}\"]", output: `["y=2","z=1"]`},
		{
			name: "two values that read the whole root", locals: "a = keys(local)\n  b = keys(local)",
			expected: "Values refer to each other; The locals and modules form a cycle: local.a → local.b → local.a.",
		},
		{
			name: "a value that reads one that reads the whole root", locals: "a = keys(local)\n  b = local.a",
			expected: "Values refer to each other; The locals and modules form a cycle: local.a → local.b → local.a.",
		},
		{name: "a value that is not there", locals: "a = local[\"z\"]", expected: "Invalid index"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res, diags := evaluate(t, module(map[string]string{
				localsHCL:  "locals {\n  " + tt.locals + "\n}\n",
				outputsHCL: "output \"a\" {\n  value = local.a\n}\n",
			}), ``)

			if tt.expected != "" {
				if !strings.Contains(diags.Error(), tt.expected) {
					t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if got := string(res.Outputs[0].Value); got != tt.output {
				t.Errorf("local.a = %s, want %s", got, tt.output)
			}
		})
	}
}

// The time of the locals of a module grows with their number, not with its
// square: a chain of 30,000 locals, one file of locals within the limit of
// a file, takes far less than the time of an evaluation (30 s). Building
// local.* anew with each local took a minute for it.
func TestEvaluate_LocalChain(t *testing.T) {
	t.Parallel()

	start := time.Now()

	res, diags := evaluate(t, module(map[string]string{
		localsHCL:  localChain(chainLength),
		outputsHCL: fmt.Sprintf("output \"a\" {\n  value = local.a%d\n}\n", chainLength-1),
	}), ``)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	took := time.Since(start)
	t.Logf("%d locals took %s", chainLength, took)

	if got := string(res.Outputs[0].Value); got != `"x"` {
		t.Errorf("the last local = %s, want \"x\"", got)
	}

	if took > chainBound {
		t.Errorf("%d locals took %s, more than %s", chainLength, took, chainBound)
	}
}
