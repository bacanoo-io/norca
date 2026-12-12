// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/oplog"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// A configuration package is the stack a federation publishes to every
// region of it. It holds only the configuration of the regions: every
// region installs it alike, so it holds nothing that runs (a job, a hook),
// nothing a region keeps for itself (a secret, a generated value) and
// nothing a region would fetch on its own (a module or a part of a source).

// federationKinds are the kinds of resource a configuration package may
// hold.
var federationKinds = []resource.Kind{
	resource.KindNamespace,
	resource.KindNodePool,
	resource.KindQuota,
	resource.KindACLPolicy,
	resource.KindACLRole,
	resource.KindACLAuthMethod,
	resource.KindACLBindingRule,
	resource.KindAdminNetworkPolicy,
	resource.KindNetworkPolicy,
	resource.KindServiceIntention,
	resource.KindAdmissionPolicy,
	resource.KindObjectKind,
	resource.KindSchedulerConfig,
	resource.KindObject,
}

// FederationKinds returns the kinds of resource a configuration package may
// hold; every other kind, a registered one included, is refused. The slice
// is a copy; the caller may change it.
func FederationKinds() []resource.Kind { return slices.Clone(federationKinds) }

// FederationCheck is what the check of a configuration package takes from
// its host.
type FederationCheck struct {
	Fields host.FederationFieldChecker // nil: no field check
}

// The summaries of the errors of the check of a configuration package.
const (
	summaryFederationKind    = "Kind not allowed in a configuration package"
	summaryFederationHook    = "Hook in a configuration package"
	summaryFederationSecret  = "Secret in a configuration package" //nolint:gosec // G101: a summary of a diagnostic, not a credential
	summaryFederationGen     = "Generated value in a configuration package"
	summaryFederationRemote  = "Remote source in a configuration package"
	summaryFederationField   = "Field not allowed in a configuration package"
	summaryFederationNoStack = "Plan without a stack"
)

// CheckFederationStack checks that a stack, evaluated with values, may be a
// configuration package: its releases render only the kinds of
// FederationKinds, with no hooks and no secret items, the fields the host
// checks (c.Fields) are allowed, the stack has no secrets and uses no
// generated value, and every module and part is of the files of the stack
// (a vendored stack).
//
// The stack is evaluated as PlanStack evaluates it: in the child process
// when the engine has one (WithChildEvaluation), so that a stack of someone
// else does not run in the process of the host; in this process without
// one. Every generated value stands as a fresh random value, and nothing of
// the cluster is read but its version: an engine with a cluster checks the
// required_version of the stack and its parts first, as a plan does; one
// without a cluster can't know the version of the regions and leaves it to
// their plans. A stack that does not evaluate returns the diagnostics of the
// evaluation, and one that does only those of the check, as ValidateStack
// reports the warnings of the evaluation. The releases written with
// enabled = false render nothing and are not checked; a module of a source
// is refused in every release.
func (e *Engine) CheckFederationStack(ctx context.Context, s *Stack, values Values, c FederationCheck) (retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.federation", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.federation", "stack", s.Name())

	diags := e.checkFederationStack(ctx, s, values, c)
	span.End(ctx, diagsErr(diags))

	return diags
}

func (e *Engine) checkFederationStack(ctx context.Context, s *Stack, values Values, c FederationCheck) hcl.Diagnostics {
	if e.cluster != nil {
		if diags := e.checkRequiredVersion(ctx, s.s); diags.HasErrors() {
			return diags
		}
	}

	// The scratch plan takes the values the evaluation generates; none
	// exists before, so every one is fresh.
	scratch := &StackPlan{Stack: s.Name(), Region: s.Region(), namespace: eval.StackNamespace(s.s), generated: map[string]string{}}

	res, diags := e.evaluateStack(ctx, s, values, scratch, nil)
	if diags.HasErrors() {
		return diags
	}

	owner := host.StackOwner(eval.StackNamespace(s.s), s.Name())

	var reqs []namedRequest

	for _, rr := range res.Releases {
		if !rr.Enabled {
			continue
		}

		ref := host.ReleaseRef{Namespace: rr.Namespace, Name: rr.Name}

		req, err := applyRequest(ref, owner, s.Region(), origin(rr.Release), rr.Values, rr.Result, settings(rr.Release))
		if err != nil {
			return errorDiags("Release not checked", fmt.Errorf("release %s: %w", rr.Name, err))
		}

		reqs = append(reqs, namedRequest{name: rr.Name, req: req})
	}

	secrets := make([]string, 0, len(res.Secrets))
	for _, sec := range res.Secrets {
		secrets = append(secrets, sec.Path)
	}

	return checkFederation(s.s, res.Generated, secrets, reqs, c)
}

// CheckFederation checks that the stack of the plan may be a configuration
// package, as CheckFederationStack checks it with the values of the plan:
// over the requests of its releases to install, upgrade or keep, its
// secrets and the generated values it uses (those generated before
// included).
func (p *StackPlan) CheckFederation(c FederationCheck) hcl.Diagnostics {
	var reqs []namedRequest

	for i := range p.Releases {
		rp := &p.Releases[i]
		if rp.Action == ActionRemove || rp.Action == ActionDisabled {
			continue
		}

		reqs = append(reqs, namedRequest{name: rp.Release.Name, req: rp.request})
	}

	secrets := make([]string, 0, len(p.Secrets))
	for _, sec := range p.Secrets {
		secrets = append(secrets, sec.Path)
	}

	return checkFederation(p.stack, p.uses, secrets, reqs, c)
}

// namedRequest is the request of a release of a stack, by the name of the
// release (<part>-<release> for one of a part).
type namedRequest struct {
	name string
	req  host.ApplyRequest
}

// checkFederation makes the checks of a configuration package over the
// stack st, the names of the generated values it uses, the paths of its
// secrets and the requests of its releases. A diagnostic of a release has
// the block of the release as its subject; one of a secret its block, and
// one of the generated values the rigger block. Without st (a plan made
// without a stack) its sources can't be checked, and the check fails.
func checkFederation(st *lang.Stack, generated, secrets []string, reqs []namedRequest, c FederationCheck) hcl.Diagnostics {
	if st == nil {
		return planWithoutStack()
	}

	diags := remoteSources(st)
	blocks := releaseBlocks(st)

	for _, nr := range reqs {
		diags = append(diags, checkFederationRequest(nr, blocks[nr.name], c)...)
	}

	for _, path := range secrets {
		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError, Summary: summaryFederationSecret,
			Detail: fmt.Sprintf("The stack creates the secret %s: a configuration package carries no secrets, as every region "+
				"keeps its own in its secret store. Write the secret in each region instead.", path),
			Subject: secretRange(st, path),
		})
	}

	if len(generated) > 0 {
		quoted := make([]string, 0, len(generated))
		for _, name := range generated {
			quoted = append(quoted, strconv.Quote(name))
		}

		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError, Summary: summaryFederationGen,
			Detail: fmt.Sprintf("The stack uses the generated values %s: each region would generate its own, and a "+
				"configuration package is installed alike in every region. Give the value from a secret of the region instead.",
				strings.Join(quoted, ", ")),
			Subject: st.Rigger.Range.Ptr(),
		})
	}

	return diags
}

// planWithoutStack is the error of the check of a plan made without a
// stack: nothing shows that its modules and parts are local.
func planWithoutStack() hcl.Diagnostics {
	return hcl.Diagnostics{{
		Severity: hcl.DiagError, Summary: summaryFederationNoStack,
		Detail: "The plan was not made from a stack, so its modules and parts can't be checked to be local: a configuration " +
			"package is checked on a plan of PlanStack.",
	}}
}

// checkFederationRequest checks the resources of the request of a release
// of a configuration package; block is the block of the release.
func checkFederationRequest(nr namedRequest, block *hcl.Block, c FederationCheck) hcl.Diagnostics {
	var diags hcl.Diagnostics

	subject := blockRange(block)

	for _, r := range nr.req.Resources {
		if r.Hook != nil {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: summaryFederationHook,
				Detail: fmt.Sprintf("The job %s of the release %s is a hook: a configuration package runs nothing in the regions.",
					r.Name, nr.name),
				Subject: subject,
			})
		}

		if !slices.Contains(federationKinds, r.Kind) {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: summaryFederationKind,
				Detail: fmt.Sprintf("The release %s renders the %s %s: a configuration package holds only the kinds %s.",
					nr.name, r.Kind, r.Name, kindList()),
				Subject: subject,
			})

			continue
		}

		if c.Fields == nil {
			continue
		}

		if err := c.Fields.CheckFederationFields(r); err != nil {
			diags = append(diags, &hcl.Diagnostic{
				Severity: hcl.DiagError, Summary: summaryFederationField,
				Detail:  fmt.Sprintf("The %s %s of the release %s: %s.", r.Kind, r.Name, nr.name, strings.TrimSuffix(err.Error(), ".")),
				Subject: subject,
			})
		}
	}

	if len(nr.req.Secrets) > 0 {
		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError, Summary: summaryFederationSecret,
			Detail: fmt.Sprintf("The release %s renders secret items of %s: a configuration package carries no secrets, as every "+
				"region keeps its own in its secret store. Give the value from a secret of the region instead.",
				nr.name, strings.Join(slices.Sorted(maps.Keys(nr.req.Secrets)), ", ")),
			Subject: subject,
		})
	}

	return diags
}

// kindList is the list of federationKinds, for a diagnostic.
func kindList() string {
	out := make([]string, 0, len(federationKinds))
	for _, k := range federationKinds {
		out = append(out, string(k))
	}

	return strings.Join(out, ", ")
}

// remoteSources refuses the releases and parts of st whose module or stack
// is of a source, and the releases of a source of its local parts: a region
// would fetch them, perhaps of another content than the publisher saw.
// Without st nothing shows the sources are local: that is an error too.
func remoteSources(st *lang.Stack) hcl.Diagnostics {
	if st == nil {
		return planWithoutStack()
	}

	var diags hcl.Diagnostics

	remote := func(what, name, src string, block *hcl.Block) {
		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError, Summary: summaryFederationRemote,
			Detail: fmt.Sprintf("The %s %s is of the source %s: a configuration package carries every module and part it "+
				"installs, so that every region installs the same. Publish the stack vendored, as norca-federation publish vendors it.",
				what, name, src),
			Subject: blockRange(block),
		})
	}

	for _, r := range st.Releases {
		if r.Address != nil {
			remote("module", r.Name, r.Source, r.Block)
		}
	}

	for _, p := range st.Parts {
		if p.Address != nil {
			remote("part", p.Name, p.Source, p.Block)

			continue
		}

		if p.Stack == nil {
			continue
		}

		for _, r := range p.Stack.Releases {
			if r.Address != nil {
				remote("module", p.Name+"-"+r.Name, r.Source, r.Block)
			}
		}
	}

	return diags
}

// releaseBlocks are the module blocks of the releases of st and of its
// parts, by the name of the release (<part>-<release> for one of a part).
func releaseBlocks(st *lang.Stack) map[string]*hcl.Block {
	out := map[string]*hcl.Block{}
	if st == nil {
		return out
	}

	for _, r := range st.Releases {
		out[r.Name] = r.Block
	}

	for _, p := range st.Parts {
		if p.Stack == nil {
			continue
		}

		for _, r := range p.Stack.Releases {
			out[p.Name+"-"+r.Name] = r.Block
		}
	}

	return out
}

// secretRange is the range of the secret block of a path of st or of a
// part of it; the rigger block of st when none has that path, nil without
// st.
func secretRange(st *lang.Stack, path string) *hcl.Range {
	if st == nil {
		return nil
	}

	blocks := slices.Clone(st.Secrets)
	for _, p := range st.Parts {
		if p.Stack != nil {
			blocks = append(blocks, p.Stack.Secrets...)
		}
	}

	for _, b := range blocks {
		if len(b.Labels) == 1 && b.Labels[0] == path {
			return b.DefRange.Ptr()
		}
	}

	return st.Rigger.Range.Ptr()
}

// blockRange is the range of the definition of a block; nil without one.
func blockRange(b *hcl.Block) *hcl.Range {
	if b == nil {
		return nil
	}

	return b.DefRange.Ptr()
}
