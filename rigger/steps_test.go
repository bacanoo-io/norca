// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/hashicorp/hcl/v2"

	rigger "github.com/bacanoo-io/norca/rigger"
)

// localsFile is the file of the locals of a module.
const localsFile = "locals.hcl"

// stepsEngine is an engine with the limits of steps and of time given.
func stepsEngine(t *testing.T, steps int, d time.Duration) *rigger.Engine {
	t.Helper()

	limits := rigger.DefaultLimits()
	limits.Steps, limits.Duration = steps, d

	e, err := rigger.New(rigger.WithLimits(limits), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// evaluateFiles loads a module of the files given and evaluates it.
func evaluateFiles(t *testing.T, e *rigger.Engine, files fstest.MapFS) hcl.Diagnostics {
	t.Helper()

	files[metadataFile] = &fstest.MapFile{Data: []byte("module {\n  name    = \"m\"\n  version = \"0.1.0\"\n}\n")}

	m, diags := e.LoadModule(t.Context(), files)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	_, diags = e.Evaluate(t.Context(), m, rigger.Install{Release: "m", Namespace: testNamespace, Region: "eu"})

	return diags
}

// An evaluation counts its steps: each function call, each item a function
// returns or a for expression iterates over; a call that makes a large
// value from small arguments is counted by what it makes, before it makes
// it. Past the limit of the engine the evaluation stops, also where try()
// catches the error (review 2026-11-28 R5).
func TestEvaluate_Steps(t *testing.T) {
	t.Parallel()

	const overSteps = "more than 1000 steps"

	tests := []struct {
		name     string
		local    string
		expected string
	}{
		{name: "within the limit", local: "[for a in range(10) : [for b in range(10) : a + b]]"},
		{name: "nested for expressions", local: "[for a in range(100) : [for b in range(100) : a + b]]", expected: overSteps},
		{name: "a for expression over a literal", local: "[for a in [1, 2, 3] : [for b in range(1000) : b]]", expected: overSteps},
		{name: "a splat", local: "[for a in range(600) : {v = a}][*].v", expected: overSteps},
		{name: "setproduct", local: "length(setproduct(range(100), range(100), range(100)))", expected: overSteps},
		{name: "the padding of format", local: `format("%999999999s", "")`, expected: overSteps},
		{name: "the padding of formatlist", local: `formatlist("%.999999999f", [1])`, expected: overSteps},
		{name: "indent", local: "indent(999999999, \"a\\nb\")", expected: overSteps},
		{name: "the items a function returns", local: "concat(range(600), range(600))", expected: overSteps},
		{name: "caught by try", local: "try([for a in range(1000) : [for b in range(2) : b]], 0)", expected: overSteps},
		{name: "in a template", local: "templatefile(\"files/t\", {})", expected: overSteps},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			diags := evaluateFiles(t, stepsEngine(t, 1000, time.Minute), fstest.MapFS{
				localsFile: {Data: []byte("locals {\n  x = " + tt.local + "\n}\n")},
				"files/t":  {Data: []byte("%{for a in range(1000)}%{for b in range(2)}${b}%{endfor}%{endfor}")},
			})

			switch {
			case tt.expected == "" && diags.HasErrors():
				t.Errorf("Evaluate() = %v", diags)
			case tt.expected != "" && !strings.Contains(diags.Error(), tt.expected):
				t.Errorf("Evaluate() = %.300q, want %q", diags.Error(), tt.expected)
			}
		})
	}
}

// The time of an evaluation is looked at with each step, inside one
// expression too: the expression of the review took 21 seconds against a
// limit of 50 milliseconds.
func TestEvaluate_TimeInsideAnExpression(t *testing.T) {
	t.Parallel()

	e := stepsEngine(t, 1<<40, 50*time.Millisecond)
	start := time.Now()

	diags := evaluateFiles(t, e, fstest.MapFS{
		localsFile: {Data: []byte("locals {\n  big = length(flatten([for a in range(1024) : [for b in range(1024) : a + b]]))\n}\n")},
	})

	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("Evaluate() took %s against a limit of 50ms", took)
	}

	if !strings.Contains(diags.Error(), "deadline exceeded") {
		t.Errorf("Evaluate() = %.300q, want the evaluation stopped by its time", diags.Error())
	}
}

// operators is a sum of n terms of a, an expression of operators only.
func operators(n int) string {
	return strings.Repeat("a + ", n-1) + "a"
}

// overTenThousand is the error of an evaluation past 10,000 steps.
const overTenThousand = "more than 10000 steps"

// The body of a for expression is counted with its items: each item
// takes a step for each node of the body, before the iteration. A body of
// operators only took no step of its own, and 100,000 items of 2000
// operators each ran three minutes (review of fix/rigger-review-2026-12-01,
// item A4).
func TestEvaluate_StepsOfTheBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		local    string
		expected string
	}{
		{name: "a small body", local: "[for a in range(100) : a + 1]"},
		{name: "a body of operators", local: "[for a in range(1000) : " + operators(20) + "]", expected: overTenThousand},
		{name: "a condition of operators", local: "[for a in range(1000) : a if " + operators(20) + " > 0]", expected: overTenThousand},
		{name: "a key of operators", local: "{ for a in range(1000) : " + operators(20) + " => a... }", expected: overTenThousand},
		{name: "in a template", local: "\"%{for a in range(1000)}${" + operators(20) + "}%{endfor}\"", expected: overTenThousand},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			diags := evaluateFiles(t, stepsEngine(t, 10000, time.Minute), fstest.MapFS{
				localsFile: {Data: []byte("locals {\n  x = " + tt.local + "\n}\n")},
			})

			switch {
			case tt.expected == "" && diags.HasErrors():
				t.Errorf("Evaluate() = %v", diags)
			case tt.expected != "" && !strings.Contains(diags.Error(), tt.expected):
				t.Errorf("Evaluate() = %.300q, want %q", diags.Error(), tt.expected)
			}
		})
	}
}

// The time is looked at with each item of a for expression, whose body may
// take no step: with steps hardly bounded, the evaluation stops at its
// time (review of fix/rigger-review-2026-12-01, item A4).
func TestEvaluate_TimeInsideTheBodyOfAFor(t *testing.T) {
	t.Parallel()

	e := stepsEngine(t, 1<<40, 500*time.Millisecond)
	start := time.Now()

	diags := evaluateFiles(t, e, fstest.MapFS{
		localsFile: {Data: []byte("locals {\n  items = setproduct(range(1000), range(100))\n" +
			"  big   = length([for p in local.items : " + strings.ReplaceAll(operators(200), "a", "p[0]") + "])\n}\n")},
	})

	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("Evaluate() took %s against a limit of 500ms", took)
	}

	if !strings.Contains(diags.Error(), "deadline exceeded") {
		t.Errorf("Evaluate() = %.300q, want the evaluation stopped by its time", diags.Error())
	}
}

// sharedLocals are locals whose last is a value of 2^n strings made of n
// lists of two, each holding the one before it twice: cheap to make, and
// as large as its items to walk.
func sharedLocals(n int) string {
	var b strings.Builder

	b.WriteString("locals {\n  l0 = [\"a\"]\n")

	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "  l%d = [local.l%d, local.l%d]\n", i, i-1, i-1)
	}

	b.WriteString("}\n")

	return b.String()
}

// A function takes a step for each value its arguments hold, at any depth:
// what it and the checks around it walk; so does an operand of == and !=,
// which the guard of runtime values walks. A value that shares its parts is
// cheap to make and costs its size to walk: contains() of 2^20 strings
// took ten seconds and 2^22 more than the time limit, in a few steps
// (review of fix/rigger-review-2026-12-01, item A7).
func TestEvaluate_StepsOfLargeArguments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		levels   int
		output   string
		expected string
	}{
		{name: "a small value", levels: 5, output: `contains(local.l5, "x")`},
		{name: "a large value", levels: 20, output: `contains(local.l20, "x")`, expected: "more than 100000 steps"},
		{name: "a comparison of small values", levels: 5, output: "local.l5 == local.l5"},
		{name: "a comparison of large values", levels: 20, output: "local.l20 == local.l20", expected: "more than 100000 steps"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			start := time.Now()
			diags := evaluateFiles(t, stepsEngine(t, 100000, time.Minute), fstest.MapFS{
				localsFile:  {Data: []byte(sharedLocals(tt.levels))},
				outputsFile: {Data: []byte("output \"x\" {\n  value = " + tt.output + "\n}\n")},
			})

			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("Evaluate() took %s", took)
			}

			switch {
			case tt.expected == "" && diags.HasErrors():
				t.Errorf("Evaluate() = %v", diags)
			case tt.expected != "" && !strings.Contains(diags.Error(), tt.expected):
				t.Errorf("Evaluate() = %.300q, want %q", diags.Error(), tt.expected)
			}
		})
	}
}

// The rules of the variables are bounded as the evaluation is.
func TestCheckValues_Steps(t *testing.T) {
	t.Parallel()

	e := stepsEngine(t, 1000, time.Minute)

	m, diags := e.LoadModule(t.Context(), fstest.MapFS{
		metadataFile: {Data: []byte("module {\n  name    = \"m\"\n  version = \"0.1.0\"\n}\n")},
		variablesFile: {Data: []byte("variable \"n\" {\n  default = 1000\n}\n\nrule \"r\" {\n" +
			"  condition     = length([for a in range(var.n) : [for b in range(2) : b]]) > 0\n  error_message = \"x\"\n}\n")},
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if diags := e.CheckValues(t.Context(), m, nil); !strings.Contains(diags.Error(), "more than 1000 steps") {
		t.Errorf("CheckValues() = %.300q, want the steps over the limit", diags.Error())
	}
}

// The rules of the variables of a module and of a stack and the trust
// blocks of a stack are bounded by the time of an evaluation too (review
// of fix/rigger-review-2026-12-01, item A5: they ran without it).
func TestTimeOfRulesAndTrust(t *testing.T) {
	t.Parallel()

	// A list of 100,000 items, and a condition of 100 operators over each.
	slow := "[for p in setproduct(range(1000), range(100)) : p[0] if " + strings.ReplaceAll(operators(100), "a", "p[0]") + " < 0]"
	rule := "rule \"r\" {\n  condition     = length(" + slow + ") == 0\n  error_message = \"x\"\n}\n"
	metadata := []byte("module {\n  name    = \"m\"\n  version = \"0.1.0\"\n}\n")

	tests := []struct {
		name string
		run  func(t *testing.T, e *rigger.Engine) hcl.Diagnostics
	}{
		{name: "the rules of a module", run: func(t *testing.T, e *rigger.Engine) hcl.Diagnostics {
			t.Helper()

			m, diags := e.LoadModule(t.Context(), fstest.MapFS{
				metadataFile:  {Data: metadata},
				variablesFile: {Data: []byte(rule)},
			})
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			return e.CheckValues(t.Context(), m, nil)
		}},
		{name: "the rules of a stack", run: func(t *testing.T, e *rigger.Engine) hcl.Diagnostics {
			t.Helper()

			files := stackFiles(twoReleases)
			files["s/variables.hcl"] = &fstest.MapFile{Data: []byte("variable \"size\" {\n  default = 1\n}\n\n" + rule)}

			s, diags := e.LoadStack(t.Context(), files, "s")
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			return e.ValidateStack(t.Context(), s, nil)
		}},
		{name: "the trust blocks of a stack", run: func(t *testing.T, e *rigger.Engine) hcl.Diagnostics {
			t.Helper()

			stack := strings.Replace(twoReleases, "rigger {\n", "rigger {\n  trust {\n    public_keys = "+slow+"\n  }\n\n", 1)
			if stack == twoReleases {
				t.Fatal("no rigger block to add the trust to")
			}

			_, diags := e.LoadStack(t.Context(), stackFiles(stack), "s")

			return diags
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			start := time.Now()
			diags := tt.run(t, stepsEngine(t, 1<<40, 300*time.Millisecond))

			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("took %s against a limit of 300ms", took)
			}

			if !strings.Contains(diags.Error(), "deadline exceeded") {
				t.Errorf("diagnostics = %.300q, want the evaluation stopped by its time", diags.Error())
			}
		})
	}
}

// The error of the steps past the limit names the setting of the host that
// raises it.
func TestEvaluate_StepsNameTheSetting(t *testing.T) {
	t.Parallel()

	limits := rigger.DefaultLimits()
	limits.Steps, limits.Settings.Steps = 10, "steps of the test"

	e, err := rigger.New(rigger.WithLimits(limits), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	diags := evaluateFiles(t, e, fstest.MapFS{localsFile: {Data: []byte("locals {\n  x = [for a in range(20) : a]\n}\n")}})

	if expected := "more than 10 steps, the limit of the engine (the setting steps of the test)"; !strings.Contains(diags.Error(), expected) {
		t.Errorf("Evaluate() = %.300q, want %q", diags.Error(), expected)
	}
}
