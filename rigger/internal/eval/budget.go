// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/bacanoo-io/norca/rigger/internal/syntax"
)

// budget bounds the work of one evaluation (design 12.4): the steps it
// takes, and its time, which is looked at with each step. A step is a call
// of a function, an item of the collection a function returns, an item a
// for expression or a splat iterates over (package syntax counts those),
// and for a function that makes a large value of small arguments, each
// item or character of padding it would make (cost). One evaluation is one
// goroutine: a budget is not shared between goroutines.
type budget struct {
	ctx context.Context //nolint:containedctx // lives for one evaluation
	// limit is the most steps; 0 bounds only the time.
	limit int64
	// setting names the setting of the host that sets limit.
	setting string
	used    int64
	// err is why the evaluation is past its bound, once it is.
	err error
	// told is set once err was given to a caller.
	told bool
}

// StepLimit bounds the steps of an evaluation.
type StepLimit struct {
	// Steps is the most steps; 0 bounds only the time.
	Steps int
	// Setting names the setting of the host that sets Steps, for the error
	// of an evaluation past it, such as "rigger.evaluation_max_steps of
	// the server configuration"; empty is left out.
	Setting string
}

// newBudget returns the budget of an evaluation that ends with ctx and
// takes at most the steps of limit.
func newBudget(ctx context.Context, limit StepLimit) *budget {
	return &budget{ctx: ctx, limit: int64(limit.Steps), setting: limit.Setting}
}

// charge takes n more steps. Past the bound it returns why, the first time;
// after that syntax.ErrStopped, so that why is reported once while every
// step after it still stops.
func (b *budget) charge(n int64) error {
	if b.err == nil {
		b.used = addSteps(b.used, n)

		switch {
		case b.limit > 0 && b.used > b.limit:
			b.err = fmt.Errorf("it took more than %d steps, the limit of the engine%s", b.limit, settingOf(b.setting))
		case b.ctx.Err() != nil:
			b.err = b.ctx.Err()
		default:
			return nil
		}
	}

	if b.told {
		return syntax.ErrStopped
	}

	b.told = true

	return b.err
}

// settingOf is the name of a setting in an error: " (the setting <name>)",
// or nothing.
func settingOf(name string) string {
	if name == "" {
		return ""
	}

	return " (the setting " + name + ")"
}

// addSteps adds without overflow: a cost may be as large as an int64.
func addSteps(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}

	return a + b
}

// stopped reports whether the evaluation is to stop where subject is: its
// time is up, it was cancelled, or it took its steps. It returns the
// diagnostic of why, unless diags hold it already: a step that went past
// the bound reported it, and a try() may have caught that report.
func (b *budget) stopped(diags hcl.Diagnostics, subject *hcl.Range) (hcl.Diagnostics, bool) {
	err := b.err
	if err == nil {
		err = b.ctx.Err()
	}

	if err == nil {
		return nil, false
	}

	detail := "The evaluation was stopped: " + err.Error() + "."

	for _, d := range diags {
		if strings.Contains(d.Detail, err.Error()) {
			return nil, true
		}
	}

	return hcl.Diagnostics{{Severity: hcl.DiagError, Summary: syntax.SummaryStopped, Detail: detail, Subject: subject}}, true
}

// within is the error of the evaluation once it is past its bound, at its
// end: what diags do not hold yet.
func (b *budget) within(diags hcl.Diagnostics) hcl.Diagnostics {
	more, _ := b.stopped(diags, nil)

	return more
}

// stepFunction is the function package syntax calls to count the items of
// a for expression or a splat.
func (b *budget) stepFunction() function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "steps", Type: cty.Number}},
		Type:   function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			n, _ := args[0].AsBigFloat().Int64() // a count of items fits

			return cty.True, b.charge(n)
		},
	})
}

// counted returns funcs, each counting its steps against b, and the step
// function of package syntax.
func (b *budget) counted(funcs map[string]function.Function) map[string]function.Function {
	out := make(map[string]function.Function, len(funcs)+1)

	for name, f := range funcs {
		out[name] = b.countedFunction(f, costs[name])
	}

	out[syntax.StepFunction] = b.stepFunction()

	return out
}

// countedFunction returns f, which takes a step for its call and one for
// each item of the collection it returns; with a cost, it takes the cost of
// its arguments before the call instead.
func (b *budget) countedFunction(f function.Function, cost func(args []cty.Value) int64) function.Function {
	spec := wrapperSpec(f)
	spec.Type = f.ReturnTypeForValues

	spec.Impl = func(args []cty.Value, retType cty.Type) (cty.Value, error) {
		before := int64(1)
		if cost != nil {
			before = addSteps(before, cost(args))
		}

		if err := b.charge(before); err != nil {
			return stoppedCall(retType, err)
		}

		v, err := f.Call(args)
		if err != nil || cost != nil {
			return v, err
		}

		if err := b.charge(syntax.Items(v)); err != nil {
			return stoppedCall(retType, err)
		}

		return v, nil
	}

	return function.New(spec)
}

// stoppedCall is the result of a call past the bound: the error the first
// time, a value not known after it.
func stoppedCall(retType cty.Type, err error) (cty.Value, error) {
	if errors.Is(err, syntax.ErrStopped) {
		return cty.UnknownVal(retType), nil
	}

	return cty.NilVal, err
}

// costs are the steps of the functions that make a large value of small
// arguments, before they make it: each item or character of padding they
// would make. The others take a step for each item they return, after the
// call: what they return is no larger than what they are given.
var costs = map[string]func(args []cty.Value) int64{
	"setproduct": setProductCost,
	"format":     formatCost,
	"formatlist": formatListCost,
	"indent":     indentCost,
}

// setProductCost is the number of the items of setproduct: the product of
// the numbers of items of its arguments.
func setProductCost(args []cty.Value) int64 {
	product := int64(1)
	for _, a := range args {
		product = mulSteps(product, syntax.Items(a))
	}

	return product
}

// formatCost is the padding and the precision the verbs of the format of
// format may write: the numbers written in them, which no step limits
// otherwise (%999999999s pads a string to a gigabyte).
func formatCost(args []cty.Value) int64 {
	s, ok := knownString(args, 0)
	if !ok {
		return 0
	}

	var total int64

	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}

		// The flags, width, precision and argument index, up to the verb.
		var n int64

		for i++; i < len(s) && !isLetter(s[i]) && s[i] != '%'; i++ {
			if c := s[i]; c >= '0' && c <= '9' {
				n = addSteps(mulSteps(n, 10), int64(c-'0'))

				continue
			}

			total, n = addSteps(total, n), 0
		}

		total = addSteps(total, n)
	}

	return total
}

// formatListCost is the cost of the format of formatlist for each item of
// its longest list.
func formatListCost(args []cty.Value) int64 {
	longest := int64(1)
	for _, a := range args[min(1, len(args)):] {
		longest = max(longest, syntax.Items(a))
	}

	return mulSteps(formatCost(args), longest)
}

// indentCost is the padding indent writes: its spaces after each line
// break of its string.
func indentCost(args []cty.Value) int64 {
	s, ok := knownString(args, 1)
	if !ok || len(args) < 1 {
		return 0
	}

	spaces, _ := args[0].Unmark()
	if spaces.IsNull() || !spaces.IsKnown() || spaces.Type() != cty.Number {
		return 0
	}

	n, _ := spaces.AsBigFloat().Int64() // past an int64 it is the largest

	return mulSteps(max(n, 0), int64(strings.Count(s, "\n")))
}

// knownString is the argument i, if it is a known string.
func knownString(args []cty.Value, i int) (string, bool) {
	if i >= len(args) {
		return "", false
	}

	v, _ := args[i].Unmark()
	if v.IsNull() || !v.IsKnown() || v.Type() != cty.String {
		return "", false
	}

	return v.AsString(), true
}

func isLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// mulSteps multiplies without overflow, for counts that are not negative.
func mulSteps(a, b int64) int64 {
	if a != 0 && b > math.MaxInt64/a {
		return math.MaxInt64
	}

	return a * b
}
