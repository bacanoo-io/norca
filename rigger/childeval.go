// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/evalwire"
	"github.com/bacanoo-io/norca/rigger/oplog"
)

// EvaluationProcess is a child process an engine evaluates in
// (rig-integration.md 4.6d): it reads requests from what is written to it
// and answers on what is read from it. Close ends it; Wait then says how it
// ended (killed, out of memory, a stack overflow).
type EvaluationProcess interface {
	io.Reader
	io.Writer
	Close() error
	Wait() error
}

// ProcessStarter starts a child process that serves evaluations
// (ServeEvaluations).
type ProcessStarter func(ctx context.Context) (EvaluationProcess, error)

// WithChildEvaluation has the engine evaluate the stacks and modules it
// plans (PlanStack, PlanInstall), the rules of their variables with them,
// in a child process that start starts (ServeEvaluations): the first plan
// starts it, the plans after it use it, and Close ends it. A
// stack overflow or an allocation past the memory of the child ends the
// child, and the plan fails; the host goes on. The other evaluations of the
// engine (Evaluate, the validations, the tests) stay in its process.
func WithChildEvaluation(start ProcessStarter, opts ...ChildOption) Option {
	return func(e *Engine) error {
		if start == nil {
			return invalid("process starter")
		}

		c := &childEvaluator{start: start}
		for _, opt := range opts {
			if err := opt(c); err != nil {
				return err
			}
		}

		e.child = c

		return nil
	}
}

// ChildOption is an option of WithChildEvaluation.
type ChildOption func(*childEvaluator) error

// WithChildTimeLimit is the time the host's process may take for one call
// (the variables and the stack or module it evaluates): the host ends a
// process that takes longer, and the engine waits for an answer that long,
// plus a transfer time, instead of twice the evaluation limit
// (Limits.Duration).
func WithChildTimeLimit(d time.Duration) ChildOption {
	return func(c *childEvaluator) error {
		if d <= 0 {
			return fmt.Errorf("%w: a child time limit of %s is not positive", ErrInvalidOption, d)
		}

		c.timeLimit = d

		return nil
	}
}

// Close ends the child process of the evaluations, when there is one.
func (e *Engine) Close() error {
	if e.child == nil {
		return nil
	}

	return e.child.close()
}

// transferTime is what the child gets on top of the time of a call
// (Engine.callTime), for the files and the answer; tests shorten it.
var transferTime = 15 * time.Second

// ErrEvaluationProcess is a child process of the evaluations that ended
// before it answered.
var ErrEvaluationProcess = errors.New("the evaluation process ended")

// childEvaluator sends evaluations to a child process, one at a time.
type childEvaluator struct {
	start ProcessStarter
	// timeLimit is the time limit of the host's process for one call; 0
	// takes twice the evaluation limit (Engine.callTime).
	timeLimit time.Duration

	mu   sync.Mutex
	proc EvaluationProcess
}

// call sends one request and reads its answer. A child that does not
// answer within the limit is ended; one that ended is not used again.
func (c *childEvaluator) call(ctx context.Context, limit time.Duration, req *evalwire.Request) (*evalwire.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.proc == nil {
		proc, err := c.start(ctx)
		if err != nil {
			return nil, fmt.Errorf("starting the evaluation process: %w", err)
		}

		c.proc = proc
	}

	proc := c.proc

	ctx, cancel := context.WithTimeout(ctx, limit+transferTime)
	defer cancel()

	// The child is ended when the context ends during the call: the read
	// below returns. stop runs before the deferred cancel, so the end of the
	// call does not end the child the calls after it use.
	stop := context.AfterFunc(ctx, func() { _ = proc.Close() })

	var resp evalwire.Response

	err := evalwire.WriteFrame(proc, req)
	if err == nil {
		err = evalwire.ReadFrame(proc, &resp)
	}

	ended := !stop()

	if err != nil {
		c.proc = nil
		_ = proc.Close()

		why := proc.Wait()
		if ctx.Err() != nil {
			why = fmt.Errorf("no answer within %s: %w", limit+transferTime, ctx.Err())
		}

		if why == nil {
			why = err
		}

		return nil, fmt.Errorf("%w: %w", ErrEvaluationProcess, why)
	}

	if ended {
		// The context ended as the answer came: the answer stands, and the
		// child, which is being ended, is not used again.
		c.proc = nil
		_ = proc.Wait()
	}

	return &resp, nil
}

// close ends the child.
func (c *childEvaluator) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.proc == nil {
		return nil
	}

	proc := c.proc
	c.proc = nil

	// Closing the requests ends a child that waits for one.
	if err := proc.Close(); err != nil {
		return err
	}

	_ = proc.Wait()

	return nil
}

// wireLimits are the limits of the engine on the wire.
func (e *Engine) wireLimits() evalwire.Limits {
	l := e.limits

	return evalwire.Limits{
		ModuleBytes: l.ModuleBytes, FileBytes: l.FileBytes, Resources: l.Resources,
		Depth: l.Depth, Modules: l.Modules, Duration: l.Duration,
		Steps: l.Steps, StepsSetting: l.Settings.Steps,
	}
}

// limitsOf are the limits of a request.
func limitsOf(l evalwire.Limits) Limits {
	return Limits{
		ModuleBytes: l.ModuleBytes, FileBytes: l.FileBytes, Resources: l.Resources,
		Depth: l.Depth, Modules: l.Modules, Duration: l.Duration,
		Steps: l.Steps, Settings: LimitSettings{Steps: l.StepsSetting},
	}
}

// callTime is what a call of the child may take: the time limit the host
// gave its process (WithChildTimeLimit), or else twice the evaluation limit,
// as the variables are an evaluation of their own before that of the stack
// or the module, each within the time of one (Limits.Duration).
func (e *Engine) callTime() time.Duration {
	if e.child != nil && e.child.timeLimit > 0 {
		return e.child.timeLimit
	}

	return 2 * e.limits.Duration
}

// evaluateStack gives the variables of s their values and evaluates the
// stack and its releases, in this process or in the child. existing are
// the generated values the stack has, by namespace (readAllGenerated); the
// values the evaluation generates now and those it carries over go into
// plan (StackPlan.generatedFrom).
func (e *Engine) evaluateStack(ctx context.Context, s *Stack, values Values, plan *StackPlan, existing map[string]map[string]string) (*eval.StackResult, hcl.Diagnostics) {
	if e.child == nil {
		return e.evaluateStackHere(ctx, s, values, plan, existing)
	}

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelDebug, "stack.evaluate", "stack", s.Name(), "process", "child")

	res, diags := e.evaluateStackInChild(ctx, s, values, plan, existing)
	span.End(ctx, diagsErr(diags))

	return res, diags
}

// evaluateStackHere is evaluateStack in this process.
func (e *Engine) evaluateStackHere(ctx context.Context, s *Stack, values Values, plan *StackPlan, existing map[string]map[string]string) (*eval.StackResult, hcl.Diagnostics) {
	vars, diags := e.stackVariables(ctx, s, values)
	if diags.HasErrors() {
		return nil, diags
	}

	evalCtx, cancel := e.evaluationContext(ctx)
	defer cancel()

	res, moreDiags := eval.EvaluateStack(evalCtx, s.s, vars, plan.generatedFrom(existing), e.evalConfig())

	return res, append(diags, moreDiags...)
}

// evaluateStackInChild is evaluateStack in the child.
func (e *Engine) evaluateStackInChild(ctx context.Context, s *Stack, values Values, plan *StackPlan, existing map[string]map[string]string) (*eval.StackResult, hcl.Diagnostics) {
	tree, err := evalwire.CollectStack(s.s)
	if err != nil {
		return nil, errorDiags("Stack not sent to the evaluation", err)
	}

	in, err := evalwire.EncodeInputs(inputs(values))
	if err != nil {
		return nil, errorDiags("Values not sent to the evaluation", err)
	}

	resp, err := e.child.call(ctx, e.callTime(), &evalwire.Request{
		Limits: e.wireLimits(),
		Stack:  &evalwire.StackRequest{Tree: tree, Values: in, Existing: existing, HostRegion: s.s.HostRegion},
	})
	if err != nil {
		return nil, errorDiags("Evaluation failed", err)
	}

	diags := evalwire.DecodeDiagnostics(resp.Diagnostics)
	if diags.HasErrors() || resp.Stack == nil {
		return nil, diags
	}

	res, err := resp.Stack.Decode(s.s)
	if err != nil {
		return nil, append(diags, errorDiags("Evaluation not read", err)...)
	}

	maps.Copy(plan.generated, resp.Stack.Generated)
	plan.carry = append(plan.carry, resp.Stack.Carry...)

	return res, diags
}

// evaluateModule gives the variables of m their values and evaluates it for
// an install, in this process or in the child; it returns the object of the
// variables too.
func (e *Engine) evaluateModule(ctx context.Context, m *Module, values Values, facts eval.Facts) (cty.Value, *eval.Result, hcl.Diagnostics) {
	if e.child == nil {
		vars, diags := e.variables(ctx, m, values)
		if diags.HasErrors() {
			return cty.NilVal, nil, diags
		}

		evalCtx, cancel := e.evaluationContext(ctx)
		defer cancel()

		res, moreDiags := eval.Evaluate(evalCtx, m.mod, vars, facts, e.evalConfig())

		return vars, res, append(diags, moreDiags...)
	}

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelDebug, "module.evaluate", "module", m.mod.Metadata.Name, "process", "child")

	vars, res, diags := e.evaluateModuleInChild(ctx, m, values, facts)
	span.End(ctx, diagsErr(diags))

	return vars, res, diags
}

// evaluateModuleInChild is evaluateModule in the child.
func (e *Engine) evaluateModuleInChild(ctx context.Context, m *Module, values Values, facts eval.Facts) (cty.Value, *eval.Result, hcl.Diagnostics) {
	tree, err := evalwire.CollectModule(m.mod)
	if err != nil {
		return cty.NilVal, nil, errorDiags("Module not sent to the evaluation", err)
	}

	in, err := evalwire.EncodeInputs(inputs(values))
	if err != nil {
		return cty.NilVal, nil, errorDiags("Values not sent to the evaluation", err)
	}

	resp, err := e.child.call(ctx, e.callTime(), &evalwire.Request{
		Limits: e.wireLimits(),
		Module: &evalwire.ModuleRequest{Tree: tree, Values: in, Facts: evalwire.EncodeFacts(facts)},
	})
	if err != nil {
		return cty.NilVal, nil, errorDiags("Evaluation failed", err)
	}

	diags := evalwire.DecodeDiagnostics(resp.Diagnostics)
	if diags.HasErrors() || resp.Module == nil {
		return cty.NilVal, nil, diags
	}

	vars, err := resp.Module.Vars.Decode()
	if err != nil {
		return cty.NilVal, nil, append(diags, errorDiags("Evaluation not read", err)...)
	}

	res, err := resp.Module.Result.Decode()
	if err != nil {
		return cty.NilVal, nil, append(diags, errorDiags("Evaluation not read", err)...)
	}

	return vars, res, diags
}

// ServeEvaluations is the child side of WithChildEvaluation: it answers
// the requests read from r on w, one at a time, until r ends, with an
// engine of opts: the host gives its child the options of its evaluations,
// its job and resource decoders, its resource checker and its kinds, so that
// the child refuses what the host refuses; the limits, those of the steps
// and the time too, come with each request. A panic of an evaluation
// becomes the error of its answer, as in an engine; a stack overflow or an
// allocation past the memory ends the process, which is the point.
func ServeEvaluations(ctx context.Context, r io.Reader, w io.Writer, opts ...Option) error {
	e, err := New(opts...)
	if err != nil {
		return err
	}

	for {
		var req evalwire.Request
		if err := evalwire.ReadFrame(r, &req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return fmt.Errorf("reading a request: %w", err)
		}

		resp := e.serve(ctx, &req)

		if err := evalwire.WriteFrame(w, resp); err != nil {
			return fmt.Errorf("writing an answer: %w", err)
		}
	}
}

// serve answers one request.
func (e *Engine) serve(ctx context.Context, req *evalwire.Request) (resp *evalwire.Response) {
	resp = &evalwire.Response{}

	var diags hcl.Diagnostics

	defer func() {
		e.recoverDiags(ctx, "child.evaluate", &diags)
		resp.Diagnostics = evalwire.EncodeDiagnostics(diags)
	}()

	limits := limitsOf(req.Limits)
	if err := limits.validate(); err != nil {
		diags = errorDiags("Invalid limits", err)

		return resp
	}

	e.limits = limits

	switch {
	case req.Stack != nil:
		resp.Stack, diags = e.serveStack(ctx, req.Stack)
	case req.Module != nil:
		resp.Module, diags = e.serveModule(ctx, req.Module)
	default:
		diags = errorDiags("Empty request", errors.New("the request names no stack and no module"))
	}

	return resp
}

// serveStack loads and evaluates a stack in the child.
func (e *Engine) serveStack(ctx context.Context, req *evalwire.StackRequest) (*evalwire.StackResponse, hcl.Diagnostics) {
	s, diags := req.Tree.Load(ctx, e.langLimits())
	if diags.HasErrors() {
		return nil, diags
	}

	// The region of the host's engine, not the child's, is that of a stack
	// that names none.
	s.HostRegion = req.HostRegion

	in, err := evalwire.DecodeInputs(req.Values)
	if err != nil {
		return nil, append(diags, errorDiags("Values not read", err)...)
	}

	values := make(Values, len(in))
	for name, v := range in {
		values[name] = Value{Value: v.Value, Range: v.Range}
	}

	// The plan takes the generated values as a plan in the host does
	// (StackPlan.generatedFrom); they go back with the answer.
	plan := &StackPlan{namespace: eval.StackNamespace(s), generated: map[string]string{}}

	res, moreDiags := e.evaluateStackHere(ctx, &Stack{s: s}, values, plan, req.Existing)
	diags = append(diags, moreDiags...)

	if moreDiags.HasErrors() {
		return nil, diags
	}

	out, err := evalwire.EncodeStackResult(res)
	if err != nil {
		return nil, append(diags, errorDiags("Evaluation not sent", err)...)
	}

	out.Generated, out.Carry = plan.generated, plan.carry

	return out, diags
}

// serveModule loads and evaluates a module in the child.
func (e *Engine) serveModule(ctx context.Context, req *evalwire.ModuleRequest) (*evalwire.ModuleResponse, hcl.Diagnostics) {
	mod, diags := req.Tree.Load(ctx, e.langLimits())
	if diags.HasErrors() {
		return nil, diags
	}

	in, err := evalwire.DecodeInputs(req.Values)
	if err != nil {
		return nil, append(diags, errorDiags("Values not read", err)...)
	}

	values := make(Values, len(in))
	for name, v := range in {
		values[name] = Value{Value: v.Value, Range: v.Range}
	}

	vars, res, moreDiags := e.evaluateModule(ctx, &Module{mod: mod, fsys: mod.FS}, values, req.Facts.Decode())
	diags = append(diags, moreDiags...)

	if moreDiags.HasErrors() {
		return nil, diags
	}

	w, err := evalwire.EncodeValue(vars)
	if err != nil {
		return nil, append(diags, errorDiags("Evaluation not sent", err)...)
	}

	result, err := evalwire.EncodeResult(res)
	if err != nil {
		return nil, append(diags, errorDiags("Evaluation not sent", err)...)
	}

	return &evalwire.ModuleResponse{Vars: w, Result: result}, diags
}
