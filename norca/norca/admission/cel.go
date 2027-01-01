// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package admission

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/interpreter"
	"github.com/hashicorp/go-multierror"
)

const (
	// celCostLimit bounds the runtime cost of a single rule evaluation.
	celCostLimit = 1_000_000

	// celEvalTimeout bounds the wall clock time of the evaluation of one
	// policy, of the rules of an object kind and of a migration, and
	// celEvalTimeoutAll that of all policies for one request.
	celEvalTimeout    = 2 * time.Second
	celEvalTimeoutAll = 6 * time.Second

	// VarJob and VarRequest are the variables available to CEL rules.
	VarJob     = "job"
	VarRequest = "request"

	// VarVariable and VarOldVariable are the variables available to CEL
	// rules of Variables writes: the written Variable and the Variable it
	// replaces or deletes (null if there is none). They are null when a job
	// is admitted, and VarJob is null when a Variables write is admitted.
	VarVariable    = "variable"
	VarOldVariable = "oldVariable"

	// VarRelease is the variable available to CEL rules of pack releases:
	// the release with its pack (name, version, registry, digest, signer,
	// signed). It is null when jobs or Variables writes are admitted.
	VarRelease = "release"
)

// Violation is a rule of an admission policy that a job does not satisfy.
type Violation struct {
	// Policy is the name of the admission policy.
	Policy string

	// Action is the action of the policy: deny or warn.
	Action string

	// Rule is the index of the violated rule.
	Rule int

	// Message describes the violation, without values of what was evaluated:
	// it goes into events, and to writers of variables that may not read them.
	Message string

	// evalErr is the error of a rule that failed to evaluate. Its text can
	// quote any value that the rule looked at.
	evalErr error

	// unmet is set for a rule that was evaluated and is not met.
	unmet bool
}

// Error describes the violation to somebody who may see all that was evaluated.
func (v *Violation) Error() string {
	if v.evalErr != nil {
		return fmt.Sprintf("%s: %v", strings.TrimSuffix(v.Message, ": "+failureReason(v.evalErr)), v.evalErr)
	}
	return v.Message
}

// Failed reports whether the rule could not be evaluated, so that nobody knows if
// it is met.
func (v *Violation) Failed() bool { return !v.unmet }

// failureReason says why a rule failed to evaluate, without the values that the
// error can quote.
func failureReason(err error) string {
	if cancelled, ok := errors.AsType[interpreter.EvalCancelledError](err); ok {
		return cancelled.Message
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("it took longer than %v", celEvalTimeout)
	}
	for _, reason := range []string{"no such key", "no such overload", "no such attribute", "no such field",
		"index out of", "divide by zero", "modulus by zero", "integer overflow"} {
		if strings.Contains(err.Error(), reason) {
			return reason
		}
	}
	return "an operation failed on a value"
}

// compiledPolicy caches the programs of the rules of a policy.
type compiledPolicy struct {
	rules    []*structs.AdmissionPolicyRule
	programs []cel.Program
	err      error
}

// isOf reports whether the programs are those of the rules. The modify index of
// a policy does not say it: a restored state can have other rules at the same
// one.
func (c *compiledPolicy) isOf(rules []*structs.AdmissionPolicyRule) bool {
	return slices.EqualFunc(c.rules, rules, func(a, b *structs.AdmissionPolicyRule) bool {
		return a == b || a != nil && b != nil && a.Expression == b.Expression
	})
}

// PolicyEngine compiles and evaluates CEL admission policies. Compiled
// programs are cached per policy, as long as its rules are the same. It is
// safe for concurrent use.
type PolicyEngine struct {
	env *celEnv

	lock  sync.Mutex
	cache map[string]*compiledPolicy
}

// NewPolicyEngine returns a new policy engine.
func NewPolicyEngine() (*PolicyEngine, error) {
	env, err := newCELEnv(
		cel.Variable(VarJob, cel.DynType),
		cel.Variable(VarRequest, cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable(VarVariable, cel.DynType),
		cel.Variable(VarOldVariable, cel.DynType),
		cel.Variable(VarRelease, cel.DynType),
	)
	if err != nil {
		return nil, err
	}
	return &PolicyEngine{
		env:   env,
		cache: make(map[string]*compiledPolicy),
	}, nil
}

// compileRule compiles a single CEL expression into a program. The
// expression must evaluate to a bool.
func (e *PolicyEngine) compileRule(expr string) (cel.Program, error) {
	ast, iss := e.env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, iss.Err()
	}
	out := ast.OutputType()
	if !out.IsExactType(cel.BoolType) && !out.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("expression must evaluate to a bool, not %s", out)
	}
	return e.env.program(ast)
}

// Compile compiles all the rules of the policy and returns an error that
// lists every rule that does not compile.
func (e *PolicyEngine) Compile(policy *structs.AdmissionPolicy) error {
	_, err := e.compile(policy)
	return err
}

func (e *PolicyEngine) compile(policy *structs.AdmissionPolicy) ([]cel.Program, error) {
	var mErr *multierror.Error
	programs := make([]cel.Program, len(policy.Rules))
	for i, rule := range policy.Rules {
		if rule == nil {
			mErr = multierror.Append(mErr, fmt.Errorf("rule %d: missing expression", i))
			continue
		}
		prg, err := e.compileRule(rule.Expression)
		if err != nil {
			mErr = multierror.Append(mErr, fmt.Errorf("rule %d: %v", i, err))
			continue
		}
		programs[i] = prg
	}
	return programs, mErr.ErrorOrNil()
}

// programs returns the cached programs of the policy, compiling it if it
// changed since it was cached.
func (e *PolicyEngine) programs(policy *structs.AdmissionPolicy) ([]cel.Program, error) {
	e.lock.Lock()
	cached, ok := e.cache[policy.Name]
	e.lock.Unlock()
	if ok && cached.isOf(policy.Rules) {
		return cached.programs, cached.err
	}

	programs, err := e.compile(policy)
	e.lock.Lock()
	e.cache[policy.Name] = &compiledPolicy{
		rules:    policy.Rules,
		programs: programs,
		err:      err,
	}
	e.lock.Unlock()
	return programs, err
}

// Prune removes cached programs of policies that no longer exist.
func (e *PolicyEngine) Prune(existing map[string]struct{}) {
	e.lock.Lock()
	defer e.lock.Unlock()
	for name := range e.cache {
		if _, ok := existing[name]; !ok {
			delete(e.cache, name)
		}
	}
}

// Evaluate evaluates the given policies against the job and the request
// variables and returns every violation. A rule that fails to evaluate
// (e.g. accesses a missing field without has()) counts as violated, so a
// broken deny rule fails closed.
func (e *PolicyEngine) Evaluate(ctx context.Context, policies []*structs.AdmissionPolicy, job any, request map[string]any) []*Violation {
	return e.evaluate(ctx, policies, map[string]any{
		VarJob:         job,
		VarRequest:     request,
		VarVariable:    nil,
		VarOldVariable: nil,
		VarRelease:     nil,
	})
}

// EvaluateVariable evaluates the given policies against a Variables write
// and returns every violation, like Evaluate. variable and oldVariable are
// usually built with VariableInput.Value; a nil oldVariable is null in
// CEL.
func (e *PolicyEngine) EvaluateVariable(ctx context.Context, policies []*structs.AdmissionPolicy,
	variable, oldVariable map[string]any, request map[string]any) []*Violation {

	vars := map[string]any{
		VarJob:         nil,
		VarRequest:     request,
		VarVariable:    variable,
		VarOldVariable: nil,
		VarRelease:     nil,
	}
	if oldVariable != nil {
		vars[VarOldVariable] = oldVariable
	}
	return e.evaluate(ctx, policies, vars)
}

// EvaluateRelease evaluates the CEL rules of the given policies against a
// pack release and returns every violation, like Evaluate.
func (e *PolicyEngine) EvaluateRelease(ctx context.Context, policies []*structs.AdmissionPolicy,
	release map[string]any, request map[string]any) []*Violation {

	return e.evaluate(ctx, policies, map[string]any{
		VarJob:         nil,
		VarRequest:     request,
		VarVariable:    nil,
		VarOldVariable: nil,
		VarRelease:     release,
	})
}

func (e *PolicyEngine) evaluate(ctx context.Context, policies []*structs.AdmissionPolicy, vars map[string]any) []*Violation {
	if len(policies) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, celEvalTimeoutAll)
	defer cancel()

	var violations []*Violation
	var slowest string
	var longest time.Duration
	for _, policy := range policies {
		start := time.Now()
		violations = append(violations, e.evaluatePolicy(ctx, policy, vars, slowest)...)
		if took := time.Since(start); took > longest {
			slowest, longest = policy.Name, took
		}
	}
	return violations
}

// evaluatePolicy evaluates the rules of one policy. slowest is the policy that
// took the longest so far, for the message when the time of all is over.
func (e *PolicyEngine) evaluatePolicy(ctx context.Context, policy *structs.AdmissionPolicy, vars map[string]any, slowest string) []*Violation {
	over := ctx.Err() != nil
	ctx, cancel := context.WithTimeout(ctx, celEvalTimeout)
	defer cancel()

	programs, compileErr := e.programs(policy)
	var violations []*Violation
	for i, rule := range policy.Rules {
		violation := func(msg string, evalErr error) {
			violations = append(violations, &Violation{
				Policy:  policy.Name,
				Action:  policy.Action,
				Rule:    i,
				Message: fmt.Sprintf("admission policy %q%s", policy.Name, msg),
				evalErr: evalErr,
			})
		}

		prg := programs[i]
		if prg == nil {
			violation(fmt.Sprintf(" rule %d does not compile: %v", i, compileErr), nil)
			continue
		}
		if over {
			violation(fmt.Sprintf(" rule %d was not evaluated: all policies together took longer than %v, policy %q the longest",
				i, celEvalTimeoutAll, slowest), nil)
			continue
		}

		out, _, err := prg.ContextEval(ctx, vars)
		if err != nil {
			violation(fmt.Sprintf(" rule %d failed to evaluate: %s", i, failureReason(err)), err)
			continue
		}
		ok, isBool := out.Value().(bool)
		if !isBool {
			violation(fmt.Sprintf(" rule %d did not evaluate to a bool", i), nil)
			continue
		}
		if ok {
			continue
		}

		msg := rule.Message
		if msg == "" {
			msg = fmt.Sprintf("rule %d failed: %s", i, rule.Expression)
		}
		violation(": "+msg, nil)
		violations[len(violations)-1].unmet = true
	}
	return violations
}
