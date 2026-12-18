// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// loadVariables loads a module of the variables.hcl given.
func loadVariables(t *testing.T, variables string) (*lang.Module, string) {
	t.Helper()

	m, diags := lang.Load(t.Context(), fstest.MapFS{
		metadataHCL:  {Data: []byte(metadata)},
		variablesHCL: {Data: []byte(variables)},
	}, limits)

	var all strings.Builder
	for _, d := range diags {
		all.WriteString(d.Error() + "\n")
	}

	return m, all.String()
}

// A variable has one validation, one ui and one secret block. A second one
// is an error: read in silence it replaced the first, and a module lost the
// lower bound its author wrote.
func TestLoad_DuplicateVariableBlocks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		variables string
		expected  string
	}{
		{
			name:      "one block of each",
			variables: "variable \"a\" {\n  type = number\n  validation {\n    min = 5\n    max = 10\n  }\n  ui {\n    label = \"A\"\n  }\n  secret {\n    path = \"app\"\n    item = \"a\"\n  }\n}\n",
		},
		{
			name:      "two validation blocks",
			variables: "variable \"a\" {\n  type = number\n  validation {\n    min = 5\n  }\n  validation {\n    max = 10\n  }\n}\n",
			expected:  `Duplicate validation block; The variable "a" has a validation block already at variables.hcl:3,3-13`,
		},
		{
			name:      "two ui blocks",
			variables: "variable \"a\" {\n  ui {\n    label = \"A\"\n  }\n  ui {\n    order = 2\n  }\n}\n",
			expected:  `Duplicate ui block; The variable "a" has a ui block already at variables.hcl:2,3-5`,
		},
		{
			name:      "two secret blocks",
			variables: "variable \"a\" {\n  secret {\n    path = \"app\"\n    item = \"a\"\n  }\n  secret {\n    path = \"other\"\n    item = \"b\"\n  }\n}\n",
			expected:  `Duplicate secret block; The variable "a" has a secret block already at variables.hcl:2,3-9`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := loadVariables(t, tt.variables)

			if tt.expected == "" {
				if diags != "" {
					t.Fatalf("Load() = %s, want no diagnostics", diags)
				}

				return
			}

			if !strings.Contains(diags, tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags, tt.expected)
			}
		})
	}
}

// The error_message of a rule may read var.<name> and call functions; it is
// evaluated with the condition. A message that reads nothing is still
// checked when the module is loaded, and one that reads another root is
// refused: a rule sees only the variables.
func TestLoad_RuleErrorMessage(t *testing.T) {
	t.Parallel()

	const size = "variable \"size\" {\n  type    = number\n  default = 1\n}\n"

	tests := []struct {
		name     string
		message  string
		expected string
	}{
		{name: "a literal", message: `"too big"`},
		{name: "a variable", message: `"size is ${var.size}"`},
		{name: "a function", message: `format("size is %d", var.size)`},
		{name: "a function of literals", message: `upper("too big")`},
		{name: "not a string", message: `["too big"]`, expected: "Invalid value; error_message must be a string."},
		{
			name: "a local", message: `"size is ${local.size}"`,
			expected: "Invalid reference; The error_message of a rule may read only var.<name>: local is not one of them.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			m, diags := loadVariables(t, size+"rule \"small\" {\n  condition     = var.size < 10\n  error_message = "+tt.message+"\n}\n")

			if tt.expected == "" {
				if diags != "" {
					t.Fatalf("Load() = %s, want no diagnostics", diags)
				}

				if len(m.Rules) != 1 || m.Rules[0].ErrorMessage == nil {
					t.Fatalf("rules = %+v, want the rule with its message", m.Rules)
				}

				return
			}

			if !strings.Contains(diags, tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags, tt.expected)
			}
		})
	}
}

// The first block stays the block of the variable when a second is refused.
func TestLoad_DuplicateVariableBlocks_FirstKept(t *testing.T) {
	t.Parallel()

	m, diags := loadVariables(t, "variable \"a\" {\n  type = number\n  validation {\n    min = 5\n  }\n  validation {\n    max = 10\n  }\n  secret {\n    path = \"app\"\n    item = \"a\"\n  }\n  secret {\n    path = \"other\"\n    item = \"b\"\n  }\n}\n")
	if !strings.Contains(diags, "Duplicate validation block") || !strings.Contains(diags, "Duplicate secret block") {
		t.Fatalf("diagnostics = %q, want both duplicates named", diags)
	}

	v, ok := m.Variable("a")
	if !ok {
		t.Fatal("the variable a is not loaded")
	}

	if v.Validation == nil || v.Validation.Min == nil || v.Validation.Max != nil {
		t.Errorf("validation = %+v, want the first block: min and no max", v.Validation)
	}

	if v.Secret == nil || v.Secret.Path != "app" {
		t.Errorf("secret = %+v, want the first block: path app", v.Secret)
	}
}

// show_if is a condition written as a string (design 6.2), which the install
// form evaluates. Another value was read in silence and dropped, so the
// field was always shown: the built-in redis module wrote the form of the
// packs, { field = ..., equals = ... }. A condition that is no string, or
// that is not an expression, is a warning when the module loads: the module
// still loads, as versions with such a hint are published.
func TestLoad_ShowIf(t *testing.T) {
	t.Parallel()

	variable := func(showIf string) string {
		return "variable \"on\" {\n  type    = bool\n  default = false\n}\n\nvariable \"size\" {\n  type    = number\n  default = 1\n\n  ui {\n    show_if = " + showIf + "\n  }\n}\n"
	}

	tests := []struct {
		name     string
		showIf   string
		expected string
	}{
		{name: "a variable", showIf: `"on"`},
		{name: "a comparison", showIf: `"var.size == 2"`},
		{name: "any expression", showIf: `"length(var.size) > 0"`},
		{
			name: "the form of the packs", showIf: `{ field = "on", equals = true }`,
			expected: `Invalid show_if; show_if is a condition written as a string, such as "on" or "mode == \"cluster\"", not an object`,
		},
		{
			name: "a bool", showIf: `true`,
			expected: `Invalid show_if; show_if is a condition written as a string, such as "on" or "mode == \"cluster\"", not a bool`,
		},
		{name: "not an expression", showIf: `"on ==="`, expected: "Invalid show_if; The condition is not an expression:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := loadVariables(t, variable(tt.showIf))

			if tt.expected == "" {
				if diags != "" {
					t.Errorf("show_if = %s: %s", tt.showIf, diags)
				}

				return
			}

			if _, all := lang.Load(t.Context(), fstest.MapFS{
				metadataHCL:  {Data: []byte(metadata)},
				variablesHCL: {Data: []byte(variable(tt.showIf))},
			}, limits); all.HasErrors() {
				t.Errorf("show_if = %s: an error (%s); an invalid hint is a warning", tt.showIf, all.Error())
			}

			if !strings.Contains(diags, tt.expected) {
				t.Errorf("show_if = %s: diagnostics %q, want %q", tt.showIf, diags, tt.expected)
			}
		})
	}
}

// A widget the install form does not know was read in silence: the form
// showed the field its type gives. Another widget is a warning, as a
// show_if is: the module still loads.
func TestLoad_Widget(t *testing.T) {
	t.Parallel()

	variable := func(widget string) string {
		return "variable \"path\" {\n  type    = string\n  default = \"\"\n\n  ui {\n    widget = " + widget + "\n  }\n}\n"
	}

	for _, w := range lang.Widgets {
		t.Run(w, func(t *testing.T) {
			t.Parallel()

			if _, diags := loadVariables(t, variable(`"`+w+`"`)); diags != "" {
				t.Errorf("widget = %s: %s", w, diags)
			}
		})
	}

	tests := []struct {
		name     string
		widget   string
		expected string
	}{
		{name: "an unknown widget", widget: `"password"`, expected: `Unknown widget; "password" is not a widget: text, number,`},
		{name: "not a string", widget: `true`, expected: "Unknown widget; widget is a string."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := loadVariables(t, variable(tt.widget))

			if _, all := lang.Load(t.Context(), fstest.MapFS{
				metadataHCL:  {Data: []byte(metadata)},
				variablesHCL: {Data: []byte(variable(tt.widget))},
			}, limits); all.HasErrors() {
				t.Errorf("widget = %s: an error (%s); an unknown widget is a warning", tt.widget, all.Error())
			}

			if !strings.Contains(diags, tt.expected) {
				t.Errorf("widget = %s: diagnostics %q, want %q", tt.widget, diags, tt.expected)
			}
		})
	}
}

// type = service_ref is the type of a service reference (design
// service-lookups 7.2): the object of service_ref().
func TestLoad_VariableTypeServiceRef(t *testing.T) {
	t.Parallel()

	m, diags := loadVariables(t, "variable \"redis\" {\n  type = service_ref\n}\n")
	if diags != "" {
		t.Fatal(diags)
	}

	v := m.Variables[0]
	if !v.Type.Equals(lang.ServiceRefType) || v.TypeText != "service_ref" {
		t.Errorf("type = %#v (%s), want service_ref", v.Type, v.TypeText)
	}

	if _, diags := loadVariables(t, "variable \"redis\" {\n  type = list(service_ref)\n}\n"); diags == "" {
		t.Error("list(service_ref) is accepted")
	}
}
