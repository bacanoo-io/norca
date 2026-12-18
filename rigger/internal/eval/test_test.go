// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
)

// testModule is a module for the tests of the test runner.
var testModule = map[string]string{
	variablesHCL: `variable "n" {
  type    = number
  default = 2

  validation {
    max = 5
  }
}

variable "token" {
  type      = string
  default   = "t"
  sensitive = true
}
`,
	appNorca: `job "app" {
  group "app" {
    count = var.n

    task "app" {
      config {
        args = var.n > 3 ? ["big"] : null
      }
    }

    dynamic "volume" {
      for_each = []
      content {}
    }
  }
}
`,
	"w.norca.hcl": "job \"w\" {\n  count = var.n\n  id    = \"w${count.index}\"\n}\n",
	xVar:          "variable \"x\" {\n  for_each = toset([\"a\", \"b\"])\n  path     = \"p/${each.key}\"\n\n  items {\n    token = var.token\n  }\n}\n",
	outputsHCL:    "output \"names\" {\n  value = distinct([\"a\", \"b\", \"a\"])\n}\n",
}

func TestRunTest(t *testing.T) {
	t.Parallel()

	m := load(t, module(testModule))

	tests := []struct {
		name     string
		src      string
		failures string
	}{
		{name: "asserts that hold", src: `test "t" {
  release = "r"

  assert {
    condition     = resource.job.app.group.app.count == 2 && resource.job.app.group.app.task.app.config.args == null
    error_message = "count and a null attribute"
  }

  assert {
    condition     = length(resource.job.app.group.app.volume) == 0 && length(resource.policy) == 0
    error_message = "an empty dynamic block and a type without resources"
  }

  assert {
    condition     = resource.job.w[1].id == "w1" && resource.variable.x.b.path == "p/b"
    error_message = "count is a list, for_each an object"
  }

  assert {
    condition     = issensitive(resource.variable.x.a.items.token) && output.names == ["a", "b"] && rigger.release == "r"
    error_message = "marks, outputs as literals, facts"
  }
}
`},
		{name: "a failed assert", src: `test "t" {
  values = { n = 4 }

  assert {
    condition     = resource.job.app.group.app.task.app.config.args == null
    error_message = "no arguments"
  }
}
`, failures: "test.riggertest.hcl:5,21-76: no arguments"},
		{name: "an assert that does not evaluate", src: `test "t" {
  assert {
    condition     = resource.job.nothing.id == "x"
    error_message = "x"
  }
}
`, failures: "the condition could not be evaluated"},
		{name: "an expected error", src: `test "t" {
  values       = { n = 9 }
  expect_error = "var.n is 9, more than 5"
}
`},
		{name: "an expected error that does not come", src: `test "t" {
  expect_error = "anything"
}
`, failures: `expected an error containing "anything"; the module evaluated`},
		{name: "another error than expected", src: `test "t" {
  values       = { n = 9 }
  expect_error = "anything"
}
`, failures: `expected an error containing "anything"; got other errors`},
		{name: "values that are not an object", src: `test "t" {
  values = ["n"]
}
`, failures: "the module did not evaluate"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			parsed, diags := eval.ParseTests("test.riggertest.hcl", []byte(tt.src))
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			out := eval.RunTest(t.Context(), m, parsed[0], eval.Config{FileBytes: 1 << 20, Resources: 20, Jobs: eval.GenericJobs})
			got := strings.Join(out.Failures, "; ")

			if tt.failures == "" && !out.Passed() {
				t.Fatalf("failures = %q (%v)", got, out.Diagnostics)
			}

			if !strings.Contains(got, tt.failures) {
				t.Errorf("failures = %q, want them to contain %q", got, tt.failures)
			}
		})
	}
}

// The values a test reads are literals whatever their shape: the items of a
// list of lists have tuples of different lengths, the values of a map of
// objects different attributes.
func TestRunTest_NestedCollections(t *testing.T) {
	t.Parallel()

	m := load(t, module(map[string]string{
		variablesHCL: `variable "x" {
  type    = list(list(string))
  default = [["a"], ["b", "c"]]
}

variable "m" {
  type    = map(set(number))
  default = { one = [1], two = [1, 2] }
}

variable "o" {
  type    = list(map(string))
  default = [{ a = "1" }, { b = "2", c = "3" }]
}
`,
		outputsHCL: "output \"x\" {\n  value = var.x\n}\n",
	}))

	parsed, diags := eval.ParseTests("test.riggertest.hcl", []byte(`test "t" {
  assert {
    condition     = var.x == [["a"], ["b", "c"]] && output.x == [["a"], ["b", "c"]]
    error_message = "a list of lists"
  }

  assert {
    condition     = var.m == { one = [1], two = [1, 2] }
    error_message = "a map of sets"
  }

  assert {
    condition     = var.o == [{ a = "1" }, { b = "2", c = "3" }]
    error_message = "a list of maps"
  }
}
`))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	out := eval.RunTest(t.Context(), m, parsed[0], eval.Config{FileBytes: 1 << 20, Resources: 20, Jobs: eval.GenericJobs})
	if !out.Passed() {
		t.Errorf("failures = %q (%v)", strings.Join(out.Failures, "; "), out.Diagnostics)
	}
}

// An evaluation may fail with several errors: expect_error is held by any
// of them, whichever comes first.
func TestRunTest_ExpectErrorOfSeveral(t *testing.T) {
	t.Parallel()

	m := load(t, module(map[string]string{
		variablesHCL: "variable \"x\" {\n  type    = string\n  default = \"aaa\"\n\n  validation {\n    min_length = 3\n    pattern    = \"^a+$\"\n  }\n}\n",
	}))

	tests := []struct {
		name     string
		expected string
		failures string
	}{
		{name: "the first error", expected: "var.x is \\\"b\\\", which does not match ^a+$"},
		{name: "the second error", expected: "var.x has 1 characters, fewer than 3"},
		{name: "its summary", expected: "Invalid value"},
		{name: "none of them", expected: "more than", failures: `expected an error containing "more than"; got other errors`},
		{
			// Not a text that only the join of two errors holds.
			name: "the end of one error and the start of the next", expected: "^a+$.; ",
			failures: `expected an error containing "^a+$.; "; got other errors`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			parsed, diags := eval.ParseTests("test.riggertest.hcl", []byte(
				"test \"t\" {\n  values       = { x = \"b\" }\n  expect_error = \""+tt.expected+"\"\n}\n"))
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			out := eval.RunTest(t.Context(), m, parsed[0], eval.Config{FileBytes: 1 << 20, Resources: 20, Jobs: eval.GenericJobs})

			if got := strings.Join(out.Failures, "; "); got != tt.failures {
				t.Errorf("failures = %q (%v), want %q", got, out.Diagnostics, tt.failures)
			}

			if tt.failures != "" && len(out.Diagnostics) != 2 {
				t.Errorf("diagnostics = %v, want the two errors of the evaluation", out.Diagnostics)
			}
		})
	}
}

// The error message of a failed assertion is evaluated with its condition,
// so it can name what the module rendered.
func TestRunTest_AssertMessageNamesValues(t *testing.T) {
	t.Parallel()

	m := load(t, module(map[string]string{
		variablesHCL: "variable \"x\" {\n  type    = string\n  default = \"a\"\n}\n",
		localsHCL:    "locals {\n  y = \"${var.x}-y\"\n}\n",
		outputsHCL:   "output \"y\" {\n  value = local.y\n}\n",
	}))

	parsed, diags := eval.ParseTests("test.riggertest.hcl", []byte(
		"test \"t\" {\n  assert {\n    condition     = output.y == \"b-y\"\n    error_message = \"y is ${output.y}, from x = ${var.x}\"\n  }\n}\n"))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	out := eval.RunTest(t.Context(), m, parsed[0], eval.Config{FileBytes: 1 << 20, Resources: 20, Jobs: eval.GenericJobs})

	want := "test.riggertest.hcl:3,21-38: y is a-y, from x = a"
	if got := strings.Join(out.Failures, "; "); got != want {
		t.Errorf("failures = %q (%v), want %q", got, out.Diagnostics, want)
	}
}

// An assertion reads what the module rendered, where a runtime value is a
// placeholder, a known string: it compares it and looks for an item beside
// it, which the module itself may not (review of fix/rigger-review-2026-12-01,
// item A1: the registry modules loadbalancer-operator and norca-acme failed
// their tests).
func TestRunTest_AssertsReadRuntimeValues(t *testing.T) {
	t.Parallel()

	const job = `job "app" {
  group "app" {
    task "app" {
      config {
        args = ["-metrics", runtime_env("NORCA_ADDR_metrics"), "-port", ":${runtime_env("NORCA_PORT_http")}", "-leader-election"]
      }
    }
  }
}
`

	tests := []struct {
		name     string
		locals   string
		src      string
		failures string
	}{
		{name: "asserts over a rendered placeholder", src: `test "t" {
  assert {
    condition = [
      for i, arg in resource.job.app.group.app.task.app.config.args :
      resource.job.app.group.app.task.app.config.args[i + 1] if arg == "-port"
    ] == [":${runtime_env("NORCA_PORT_http")}"]
    error_message = "the item after -port"
  }

  assert {
    condition     = contains(resource.job.app.group.app.task.app.config.args, "-leader-election")
    error_message = "contains"
  }

  assert {
    condition     = resource.job.app.group.app.task.app.config.args[1] != "x" && length(resource.job.app.group.app.task.app.config.args[1]) > 0
    error_message = "a placeholder is a known string"
  }
}
`},
		{
			// The module itself still may not read one.
			name: "a module that reads a runtime value", locals: "locals {\n  a = runtime_env(\"X\") == \"a\"\n}\n",
			src: "test \"t\" {\n  expect_error = \"so == can't read it at install time\"\n}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := map[string]string{appNorca: job}
			if tt.locals != "" {
				files[localsHCL] = tt.locals
			}

			m := load(t, module(files))

			parsed, diags := eval.ParseTests("test.riggertest.hcl", []byte(tt.src))
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			out := eval.RunTest(t.Context(), m, parsed[0], eval.Config{FileBytes: 1 << 20, Resources: 20, Jobs: eval.GenericJobs})
			if got := strings.Join(out.Failures, "; "); got != tt.failures {
				t.Errorf("failures = %q (%v), want %q", got, out.Diagnostics, tt.failures)
			}
		})
	}
}

func TestParseTests_Errors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		src      string
		expected string
	}{
		{name: "twice", src: "test \"a\" {}\ntest \"a\" {}\n", expected: `The test "a" is in this file twice`},
		{
			name:     "asserts and an expected error",
			src:      "test \"a\" {\n  expect_error = \"x\"\n\n  assert {\n    condition     = true\n    error_message = \"x\"\n  }\n}\n",
			expected: "A test expects an error or asserts over the result, not both",
		},
		{name: "an unknown attribute", src: "test \"a\" {\n  value = {}\n}\n", expected: `An argument named "value" is not expected here`},
		{
			// Review 2026-11-28 R45: it read as no error expected.
			name: "an empty expected error", src: "test \"a\" {\n  expect_error = \"\"\n}\n",
			expected: "expect_error is a text that one of the errors must hold",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := eval.ParseTests("t.riggertest.hcl", []byte(tt.src))
			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}
