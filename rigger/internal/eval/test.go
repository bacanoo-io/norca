// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/internal/syntax"
)

// Test is a test block of a tests/*.riggertest.hcl file (design 7.4): the
// install, the values, and the assertions over what the module gives, or
// the error it must give instead.
type Test struct {
	Name      string
	Release   string
	Namespace string
	Region    string
	// Values is the object of the values; nil for none.
	Values hcl.Expression
	// ExpectError is a text one of the errors of the evaluation must hold;
	// empty when the evaluation must succeed.
	ExpectError string
	Asserts     []Assert
	DeclRange   hcl.Range
}

// Assert is an assert block of a test.
type Assert struct {
	Condition hcl.Expression

	// ErrorMessage is the message of a failed assertion: an expression
	// evaluated with the condition (Norca).
	ErrorMessage hcl.Expression
}

// testFile is the schema of a test file.
type testFile struct {
	Tests []*testBlock `hcl:"test,block"`
}

type testBlock struct {
	Name        string         `hcl:"name,label"`
	Release     *string        `hcl:"release,optional"`
	Namespace   *string        `hcl:"namespace,optional"`
	Region      *string        `hcl:"region,optional"`
	Values      hcl.Expression `hcl:"values,optional"`
	ExpectError *string        `hcl:"expect_error,optional"`
	Asserts     []*assertBlock `hcl:"assert,block"`
	Body        hcl.Body       `hcl:",body"`
}

type assertBlock struct {
	Condition    hcl.Expression `hcl:"condition"`
	ErrorMessage hcl.Expression `hcl:"error_message"`
}

// ParseTests parses a test file. Its assertions read a runtime value as the
// placeholder it is (checkAsserts).
func ParseTests(filename string, src []byte) ([]*Test, hcl.Diagnostics) {
	file, diags := syntax.ParseTestConfig(src, filename)
	if diags.HasErrors() {
		return nil, diags
	}

	var f testFile
	if diags := gohcl.DecodeBody(file.Body, nil, &f); diags.HasErrors() {
		return nil, diags
	}

	var tests []*Test

	for _, b := range f.Tests {
		// The test is placed at the brace that opens its body.
		var rng hcl.Range
		if syntax, ok := b.Body.(*hclsyntax.Body); ok {
			rng = hcl.Range{Filename: filename, Start: syntax.SrcRange.Start, End: syntax.SrcRange.Start}
		}

		if slices.ContainsFunc(tests, func(t *Test) bool { return t.Name == b.Name }) {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Duplicate test",
				Detail: fmt.Sprintf("The test %q is in this file twice.", b.Name), Subject: rng.Ptr(),
			})

			continue
		}

		t := &Test{
			Name: b.Name, Release: deref(b.Release), Namespace: deref(b.Namespace), Region: deref(b.Region),
			ExpectError: deref(b.ExpectError), DeclRange: rng,
		}

		if !isNullExpr(b.Values) {
			t.Values = b.Values
		}

		for _, a := range b.Asserts {
			t.Asserts = append(t.Asserts, Assert{Condition: a.Condition, ErrorMessage: a.ErrorMessage})
		}

		// RunTest reads "" as no error expected: the test would pass when
		// the module evaluates.
		if b.ExpectError != nil && *b.ExpectError == "" {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Empty expected error",
				Detail:  "expect_error is a text that one of the errors must hold; leave it out to expect none.",
				Subject: rng.Ptr(),
			})
		}

		if t.ExpectError != "" && len(t.Asserts) > 0 {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: "Asserts of a test that expects an error",
				Detail: "A test expects an error or asserts over the result, not both.", Subject: rng.Ptr(),
			})
		}

		tests = append(tests, t)
	}

	return tests, diags
}

// isNullExpr reports whether an optional expression was left out.
func isNullExpr(expr hcl.Expression) bool {
	if expr == nil {
		return true
	}

	v, diags := expr.Value(nil)

	return !diags.HasErrors() && v.IsNull()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}

// Outcome is the result of a test.
type Outcome struct {
	// Failures say why the test failed; none when it passed.
	Failures []string
	// Diagnostics are those of an evaluation that failed unexpectedly, or
	// of an assertion that could not be evaluated.
	Diagnostics hcl.Diagnostics
}

// Passed reports whether the test passed.
func (o Outcome) Passed() bool {
	return len(o.Failures) == 0
}

// RunTest evaluates m with the values of t and checks its assertions.
func RunTest(ctx context.Context, m *lang.Module, t *Test, cfg Config) Outcome {
	facts := Facts{
		Release: or(t.Release, m.Metadata.Name), Namespace: or(t.Namespace, "default"), Region: or(t.Region, "global"),
		ModuleName: m.Metadata.Name, ModuleVersion: m.Metadata.Version,
	}

	b := newBudget(ctx, cfg.Steps)
	vars, res, diags := testEvaluate(b, m, t, facts, cfg)

	if t.ExpectError != "" {
		switch {
		case !diags.HasErrors():
			return Outcome{Failures: []string{fmt.Sprintf("expected an error containing %q; the module evaluated", t.ExpectError)}}
		case !holds(diags, t.ExpectError):
			return Outcome{
				Failures:    []string{fmt.Sprintf("expected an error containing %q; got other errors", t.ExpectError)},
				Diagnostics: diags,
			}
		default:
			return Outcome{}
		}
	}

	if diags.HasErrors() {
		return Outcome{Failures: []string{"the module did not evaluate"}, Diagnostics: diags}
	}

	return checkAsserts(b, m, t, vars, facts, res, cfg)
}

// holds reports whether one of the errors of diags holds text, in its place,
// its summary or its detail as they are shown. Each error is looked at: the
// text of several diagnostics together shows the first one only, and which
// one is first is not always the same.
func holds(diags hcl.Diagnostics, text string) bool {
	return slices.ContainsFunc(diags, func(d *hcl.Diagnostic) bool {
		return d.Severity == hcl.DiagError && strings.Contains(d.Error(), text)
	})
}

// testEvaluate gives the variables their values and evaluates the module,
// within b.
func testEvaluate(b *budget, m *lang.Module, t *Test, facts Facts, cfg Config) (cty.Value, *Result, hcl.Diagnostics) {
	inputs, diags := testInputs(b, t)
	if diags.HasErrors() {
		return cty.NilVal, nil, diags
	}

	inputs, diags = WithRegionValues(m, facts.Region, inputs)
	if diags.HasErrors() {
		return cty.NilVal, nil, diags
	}

	vars, diags := variables(b, m, inputs)
	if diags.HasErrors() {
		return cty.NilVal, nil, diags
	}

	cfg.Test = true
	res, diags := evaluate(b, m, vars, facts, cfg)

	return vars, res, diags
}

// testInputs evaluates the values of a test: an object, by variable.
func testInputs(b *budget, t *Test) (map[string]Input, hcl.Diagnostics) {
	if t.Values == nil {
		return nil, nil
	}

	v, diags := t.Values.Value(&hcl.EvalContext{Functions: b.functions()})
	if diags = append(diags, b.within(diags)...); diags.HasErrors() {
		return nil, diags
	}

	if v.IsNull() || !v.IsWhollyKnown() || (!v.Type().IsObjectType() && !v.Type().IsMapType()) {
		return nil, hcl.Diagnostics{{
			Severity: hcl.DiagError, Summary: "Invalid values",
			Detail: "The values of a test are an object: one attribute per variable.", Subject: t.Values.Range().Ptr(),
		}}
	}

	inputs := map[string]Input{}
	rng := t.Values.Range()

	for name, value := range v.AsValueMap() {
		inputs[name] = Input{Value: value, Range: &rng}
	}

	return inputs, nil
}

// checkAsserts evaluates the assertions of a test. They read what the
// module rendered, where a runtime value is a placeholder, a known string:
// unlike the module, they compare one and pass it to any function
// (assertFunctions).
func checkAsserts(b *budget, m *lang.Module, t *Test, vars cty.Value, facts Facts, res *Result, cfg Config) Outcome {
	ctx := &hcl.EvalContext{
		Variables: map[string]cty.Value{
			varRoot:    asLiterals(vars),
			riggerRoot: facts.value(),
			"resource": asLiterals(resourceObject(res.Resources)),
			"output":   asLiterals(res.OutputValues),
		},
		Functions: withServiceRef(assertFunctions(m.FS, cfg.FileBytes, b), b, facts.Namespace, facts.Region),
	}

	var out Outcome

	for _, a := range t.Asserts {
		v, diags := a.Condition.Value(ctx)
		if diags.HasErrors() {
			out.Failures = append(out.Failures, fmt.Sprintf("%s: the condition could not be evaluated", a.Condition.Range()))
			out.Diagnostics = append(out.Diagnostics, diags...)

			continue
		}

		v, _ = v.Unmark()

		switch {
		case v.IsNull() || !v.IsKnown() || v.Type() != cty.Bool:
			out.Failures = append(out.Failures, fmt.Sprintf("%s: the condition is not true or false", a.Condition.Range()))
		case v.False():
			out.Failures = append(out.Failures, fmt.Sprintf("%s: %s", a.Condition.Range(), errorMessage(a.ErrorMessage, ctx)))
		}
	}

	if more := b.within(out.Diagnostics); len(more) > 0 {
		out.Failures = append(out.Failures, "the assertions were not all evaluated")
		out.Diagnostics = append(out.Diagnostics, more...)
	}

	return out
}

// resourceObject returns the object resource.* of a test: by block type
// (job, policy, variable, ...), then by name. A resource with count is a
// list, one with for_each an object by key. Every block type is there, so
// that length() and keys() read a type without resources.
func resourceObject(rs []Resource) cty.Value {
	byBlock := map[string]map[string][]Resource{}
	for _, b := range lang.ResourceBlocks() {
		byBlock[b] = map[string][]Resource{}
	}

	for _, r := range rs {
		if byBlock[r.Block] == nil {
			byBlock[r.Block] = map[string][]Resource{}
		}

		byBlock[r.Block][r.Base] = append(byBlock[r.Block][r.Base], r)
	}

	blocks := map[string]cty.Value{}

	for block, bases := range byBlock {
		values := map[string]cty.Value{}
		for base, group := range bases {
			values[base] = instancesValue(group)
		}

		blocks[block] = cty.ObjectVal(values)
	}

	return cty.ObjectVal(blocks)
}

// instancesValue returns the value of the copies of one resource.
func instancesValue(group []Resource) cty.Value {
	first := group[0]

	switch {
	case first.Key == cty.NilVal:
		return first.Value
	case first.Key.Type() == cty.Number:
		values := make([]cty.Value, len(group))

		for _, r := range group {
			i, _ := r.Key.AsBigFloat().Int64()
			values[i] = r.Value
		}

		return cty.TupleVal(values)
	default:
		values := map[string]cty.Value{}
		for _, r := range group {
			values[r.Key.AsString()] = r.Value
		}

		return cty.ObjectVal(values)
	}
}

// asLiterals gives lists and sets as tuples and maps as objects, the types
// of the literals an assertion compares with: ["a", "b"] is a tuple, and
// a list of the same strings is not equal to it.
//
// The walk is its own, top down: cty.Transform puts the changed items back
// into a collection of their old kind, and a list takes items of one type
// only, which the tuples of lists of different lengths are not.
func asLiterals(v cty.Value) cty.Value {
	inner, marks := v.Unmark()
	if inner.IsNull() || !inner.IsKnown() {
		return v
	}

	ty := inner.Type()

	switch {
	case ty.IsListType() || ty.IsSetType() || ty.IsTupleType():
		items := make([]cty.Value, 0, inner.LengthInt())

		for it := inner.ElementIterator(); it.Next(); {
			_, item := it.Element()
			items = append(items, asLiterals(item))
		}

		return cty.TupleVal(items).WithMarks(marks)
	case ty.IsMapType() || ty.IsObjectType():
		attrs := make(map[string]cty.Value, inner.LengthInt())

		for it := inner.ElementIterator(); it.Next(); {
			name, item := it.Element()
			attrs[name.AsString()] = asLiterals(item)
		}

		return cty.ObjectVal(attrs).WithMarks(marks)
	default:
		return v
	}
}

func or(s, def string) string {
	if s == "" {
		return def
	}

	return s
}
