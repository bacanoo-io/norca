// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package admission

import (
	"fmt"
	"math/bits"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/bacanoo-io/norca/norca/helper/regexpsize"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/functions"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/ext"
	"github.com/google/cel-go/interpreter"
)

// CEL adds the cost of a call after it was made, and looks at the end of the
// time between the steps of a comprehension. So one call could take any time and
// any memory. The functions whose work can grow beyond the size of their
// arguments are therefore looked at before each call: one that alone would pass
// the cost limit is not made, and neither is one after the end of the time.

// celEnv is the environment of all expressions that the servers evaluate.
type celEnv struct {
	*cel.Env

	// calls are the implementations of the limited functions, by the ID of the
	// overload and by the name of the function.
	calls map[string]functions.FunctionOp
}

// newCELEnv returns an environment with the functions that all expressions
// have, and with the given options.
func newCELEnv(opts ...cel.EnvOption) (*celEnv, error) {
	env, err := cel.NewEnv(append([]cel.EnvOption{
		cel.CrossTypeNumericComparisons(true),
		cel.DefaultUTCTimeZone(true),
		ext.Strings(),
		ext.Sets(),
		ext.Lists(),
	}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL environment: %w", err)
	}

	e := &celEnv{Env: env, calls: map[string]functions.FunctionOp{}}
	for name, fn := range env.Functions() {
		if _, ok := limitedCalls[name]; !ok {
			continue
		}
		overloads, err := fn.Bindings()
		if err != nil {
			return nil, fmt.Errorf("failed to create CEL environment: %w", err)
		}
		for _, o := range overloads {
			e.calls[o.Operator] = callOf(o)
		}
	}
	// The interpreter makes these itself.
	e.calls[operators.Equals] = func(args ...ref.Val) ref.Val { return types.Equal(args[0], args[1]) }
	e.calls[operators.NotEquals] = func(args ...ref.Val) ref.Val {
		return types.Bool(types.Equal(args[0], args[1]) != types.True)
	}
	return e, nil
}

func callOf(o *functions.Overload) functions.FunctionOp {
	return func(args ...ref.Val) ref.Val {
		switch {
		case len(args) == 1 && o.Unary != nil:
			return o.Unary(args[0])
		case len(args) == 2 && o.Binary != nil:
			return o.Binary(args[0], args[1])
		case o.Function != nil:
			return o.Function(args...)
		}
		return types.NoSuchOverloadErr()
	}
}

// program returns the program of an expression, with all limits.
func (e *celEnv) program(ast *cel.Ast) (cel.Program, error) {
	return e.Program(ast,
		cel.EvalOptions(cel.OptOptimize),
		cel.CostLimit(celCostLimit),
		cel.CostTracking(builtSize{}),
		cel.InterruptCheckFrequency(1),
		cel.CustomDecoratorV2(e.limit),
	)
}

// limit puts the check of the work before the calls that need it.
func (e *celEnv) limit(i interpreter.InterpretableV2) (interpreter.InterpretableV2, error) {
	call, ok := i.(interpreter.InterpretableCall)
	if !ok {
		return i, nil
	}
	name := call.Function()
	limited, ok := limitedCalls[name]
	if !ok {
		return i, nil
	}
	if name == operatorMatches {
		return limitMatches(call)
	}
	op := e.calls[call.OverloadID()]
	if op == nil {
		op = e.calls[name]
	}
	if op == nil {
		return nil, fmt.Errorf("%s: no implementation", displayName(name))
	}
	return newLimitedCall(call, call.Args(), func(args ...ref.Val) ref.Val {
		if limited.work(args) > celCostLimit {
			tooMuchWork(name)
		}
		return op(args...)
	}), nil
}

// limitedCall is a call that is not made once the time is over.
type limitedCall struct {
	interpreter.InterpretableCall
}

func newLimitedCall(call interpreter.InterpretableCall, args []interpreter.InterpretableV2, op functions.FunctionOp) *limitedCall {
	return &limitedCall{interpreter.NewCall(call.ID(), call.Function(), call.OverloadID(), args, op)}
}

func (c *limitedCall) Exec(frame *interpreter.ExecutionFrame) ref.Val {
	if frame.CheckInterrupt() {
		return types.WrapErr(interpreter.InterruptError{})
	}
	return c.InterpretableCall.Exec(frame)
}

const operatorMatches = "matches"

// limitMatches is matches() with a limit for the size of the pattern. A constant
// pattern is compiled once.
func limitMatches(call interpreter.InterpretableCall) (interpreter.InterpretableV2, error) {
	type pattern struct {
		*regexp.Regexp
		size int64
	}
	compile := func(expr string) (*pattern, error) {
		size, classes, err := regexpsize.Of(expr)
		if err != nil {
			return nil, err
		}
		if regexpsize.CompileWork(size, classes) > celCostLimit {
			return nil, fmt.Errorf("matches: the pattern is too large")
		}
		re, err := regexp.Compile(expr)
		return &pattern{re, size}, err
	}

	args := append([]interpreter.InterpretableV2{}, call.Args()...)
	var constant *pattern
	if c, ok := args[1].(interpreter.InterpretableConst); ok {
		if expr, ok := c.Value().(types.String); ok {
			var err error
			if constant, err = compile(string(expr)); err != nil {
				return nil, err
			}
			// CEL would put its own call without a limit in place of this
			// one if it saw that the pattern is constant.
			args[1] = struct{ interpreter.InterpretableV2 }{args[1]}
		}
	}
	return newLimitedCall(call, args, func(args ...ref.Val) ref.Val {
		text, ok1 := args[0].(types.String)
		expr, ok2 := args[1].(types.String)
		if !ok1 || !ok2 {
			return types.MaybeNoSuchOverloadErr(args[0])
		}
		p := constant
		if p == nil {
			var err error
			if p, err = compile(string(expr)); err != nil {
				return types.WrapErr(err)
			}
		}
		if regexpsize.MatchWork(p.size, len(text)) > celCostLimit {
			tooMuchWork(operatorMatches)
		}
		return types.Bool(p.MatchString(string(text)))
	}), nil
}

func displayName(function string) string {
	switch function {
	case operators.Equals:
		return "=="
	case operators.NotEquals:
		return "!="
	case operators.In:
		return "in"
	case operators.Add:
		return "+"
	case sortByFunction:
		return "sortBy"
	}
	return function
}

// tooMuchWork ends the evaluation in the way CEL does at the cost limit, so that
// the error can't be hidden by an || behind it.
func tooMuchWork(function string) {
	panic(interpreter.EvalCancelledError{
		Cause: interpreter.CostLimitExceeded,
		Message: fmt.Sprintf("%s: too much work for one call (cost limit %d); use smaller lists, maps or strings",
			displayName(function), celCostLimit),
	})
}

const sortByFunction = "@sortByAssociatedKeys"

// limitedCalls are the functions whose work or result can be far larger than
// their arguments, or that go through all of a value, which can hold the same
// part many times.
//
// work returns the work of a call in units of the cost of CEL. It never asks for
// more than CEL itself does for plain values, so a rule that had passed the cost
// limit still does.
var limitedCalls = map[string]struct {
	work func(args []ref.Val) int64

	// builds is set when the size of the result has to count for the cost, see
	// builtSize.
	builds bool
}{
	operators.Equals:    {work: equalityWork},
	operators.NotEquals: {work: equalityWork},
	operators.In: {work: func(args []ref.Val) int64 {
		list, ok := args[1].(traits.Lister)
		if !ok {
			return 1
		}
		return pairsWork(size(list), size(list), weigh(args[0], bytesCompared, maxWeight), list)
	}},
	operators.Add: {work: func(args []ref.Val) int64 {
		return int64(textLen(args[0])+textLen(args[1])) / 10
	}},
	operatorMatches: {}, // see limitMatches

	"sets.contains":   {work: setsWork},
	"sets.intersects": {work: setsWork},
	"sets.equivalent": {work: func(args []ref.Val) int64 { return 2 * setsWork(args) }},

	"lists.range": {builds: true, work: func(args []ref.Val) int64 {
		n, _ := args[0].(types.Int)
		return int64(n)
	}},
	"distinct": {builds: true, work: func(args []ref.Val) int64 {
		list, ok := args[0].(traits.Lister)
		if !ok {
			return 1
		}
		// Each is compared with those before it.
		n := size(list)
		if n > celCostLimit {
			return n
		}
		return max(n, pairsWork(n*n/2, n/2, maxWeight, list))
	}},
	"sort":         {builds: true, work: sortWork},
	sortByFunction: {builds: true, work: sortWork},
	"reverse":      {builds: true, work: func(args []ref.Val) int64 { return size(args[0]) }},
	"slice": {builds: true, work: func(args []ref.Val) int64 {
		start, _ := args[1].(types.Int)
		end, _ := args[2].(types.Int)
		return min(size(args[0]), int64(end)-int64(start))
	}},
	"flatten": {builds: true, work: func(args []ref.Val) int64 {
		depth := types.Int(1)
		if len(args) > 1 {
			depth, _ = args[1].(types.Int)
		}
		w := weigher{left: celCostLimit + 1, depth: int64(depth)}
		w.lists(args[0])
		return celCostLimit + 1 - w.left
	}},

	"split": {builds: true, work: func(args []ref.Val) int64 {
		text, _ := args[0].(types.String)
		sep, _ := args[1].(types.String)
		return pieces(string(text), string(sep), args[2:])
	}},
	"replace": {work: func(args []ref.Val) int64 {
		text, _ := args[0].(types.String)
		from, _ := args[1].(types.String)
		to, _ := args[2].(types.String)
		return (int64(len(text)) + pieces(string(text), string(from), args[3:])*int64(max(len(to)-len(from), 0))) / bytesBuilt
	}},
	"join": {work: func(args []ref.Val) int64 {
		n := size(args[0])
		if n > celCostLimit {
			return n
		}
		separators := int64(0)
		if len(args) > 1 {
			separators = n * int64(textLen(args[1]))
		}
		return max(n, (separators+weigh(args[0], 1, celCostLimit*bytesBuilt))/bytesBuilt)
	}},
	"format": {work: func(args []ref.Val) int64 {
		return int64(textLen(args[0]))/bytesBuilt + weigh(args[1], bytesBuilt, celCostLimit+1)
	}},
	"indexOf":     {work: searchWork},
	"lastIndexOf": {work: searchWork},

	"merge": {builds: true, work: func(args []ref.Val) int64 { return size(args[0]) + size(args[1]) }},
	"omit":  {builds: true, work: func(args []ref.Val) int64 { return size(args[0]) + size(args[1]) }},
}

const (
	// maxWeight is how far the values of an argument are counted: enough to
	// be over the limit, see pairsWork.
	maxWeight = 16 * (celCostLimit + 1)

	// bytesCompared is the length of a string that is compared in the time of
	// one plain value, and bytesBuilt what may be built for one unit of cost.
	bytesCompared = 256
	bytesBuilt    = 4
)

// size returns the number of entries of a list or map, or 1.
func size(v ref.Val) int64 {
	switch t := v.(type) {
	case traits.Lister:
		n, _ := t.Size().(types.Int)
		return int64(n)
	case traits.Mapper:
		n, _ := t.Size().(types.Int)
		return int64(n)
	}
	return 1
}

func textLen(v ref.Val) int {
	switch t := v.(type) {
	case types.String:
		return len(t)
	case types.Bytes:
		return len(t)
	}
	return 0
}

// pieces returns how often sep is found in text, plus one, at most limit times.
func pieces(text, sep string, limit []ref.Val) int64 {
	n := int64(utf8.RuneCountInString(text)) + 1
	if sep != "" {
		n = int64(strings.Count(text, sep)) + 1
	}
	if len(limit) > 0 {
		if l, ok := limit[0].(types.Int); ok && l >= 0 {
			n = min(n, int64(l))
		}
	}
	return n
}

func searchWork(args []ref.Val) int64 {
	return int64(textLen(args[0])) * int64(textLen(args[1])) / 16
}

func setsWork(args []ref.Val) int64 {
	a, b := size(args[0]), size(args[1])
	if a == 0 || b == 0 {
		return 1
	}
	if a > celCostLimit/b {
		return celCostLimit + 1
	}
	// The weight of all of b for each of a is enough for any pair of them.
	return pairsWork(a*b, a, maxWeight, args[1])
}

func sortWork(args []ref.Val) int64 {
	keys := args[len(args)-1]
	return weigh(keys, bytesCompared, celCostLimit) * int64(bits.Len64(uint64(size(keys)))) / 4
}

// pairsWork returns the work of comparing entries with those of a list: pairs
// comparisons, in which each entry of the list is taken times times. A comparison
// takes no longer than the smaller side, so weight, that of all other sides
// together, is an upper limit too.
func pairsWork(pairs, times, weight int64, list ref.Val) int64 {
	if pairs > celCostLimit {
		return pairs
	}
	if weight <= 1 {
		return pairs
	}
	all := weigh(list, bytesCompared, maxWeight/max(times, 1)+1)
	return max(pairs, all*times/16)
}

// equalityWork returns the work of comparing two values once.
func equalityWork(args []ref.Val) int64 {
	w := weigher{left: 4 * celCostLimit}
	w.pair(args[0], args[1])
	return (4*celCostLimit-w.left)/4 + 1
}

// weigh returns the number of values in v, with an extra one for each perValue
// bytes of a string. It stops at limit.
func weigh(v ref.Val, perValue int, limit int64) int64 {
	w := weigher{left: limit, perValue: perValue}
	w.value(v)
	return limit - max(w.left, 0)
}

// weigher counts values down from left.
type weigher struct {
	left     int64
	perValue int
	depth    int64
}

func (w *weigher) value(v ref.Val) {
	w.left--
	switch t := v.(type) {
	case types.String, types.Bytes:
		w.left -= int64(textLen(t) / w.perValue)
	case traits.Mapper:
		for it := t.Iterator(); w.left > 0 && it.HasNext() == types.True; {
			key := it.Next()
			w.left -= int64(textLen(key) / w.perValue)
			w.value(t.Get(key))
		}
	case traits.Lister:
		for it := t.Iterator(); w.left > 0 && it.HasNext() == types.True; {
			w.value(it.Next())
		}
	}
}

// pair counts the values that a comparison of a with b looks at.
func (w *weigher) pair(a, b ref.Val) {
	w.left--
	switch a := a.(type) {
	case types.String, types.Bytes:
		if textLen(a) == textLen(b) {
			w.left -= int64(textLen(a) / bytesCompared)
		}
	case traits.Mapper:
		if b, ok := b.(traits.Mapper); ok && size(a) == size(b) {
			for it := a.Iterator(); w.left > 0 && it.HasNext() == types.True; {
				key := it.Next()
				other, found := b.Find(key)
				if !found {
					return
				}
				w.pair(a.Get(key), other)
			}
		}
	case traits.Lister:
		if b, ok := b.(traits.Lister); ok && size(a) == size(b) {
			for i := types.Int(0); w.left > 0 && int64(i) < size(a); i++ {
				w.pair(a.Get(i), b.Get(i))
			}
		}
	}
}

// lists counts the entries of a list, with those of the lists in it.
func (w *weigher) lists(v ref.Val) {
	list, ok := v.(traits.Lister)
	if !ok {
		return
	}
	for it := list.Iterator(); w.left > 0 && it.HasNext() == types.True; {
		w.left--
		if e := it.Next(); w.depth > 0 {
			w.depth--
			w.lists(e)
			w.depth++
		}
	}
}

// builtSize adds the size of what a call built to the cost, where CEL does not
// know the cost: for the functions of Norca, and when the type of an argument is
// only known at run time. Without it, many results would take memory for the cost
// of one each.
type builtSize struct{}

func (builtSize) CallCost(function, overloadID string, _ []ref.Val, result ref.Val) *uint64 {
	cost := uint64(1)
	switch {
	case limitedCalls[function].builds:
		cost += uint64(size(result))
	case overloadID == "" && textLen(result) > 0:
		cost += uint64(textLen(result)) / 10
	default:
		return nil
	}
	return &cost
}
