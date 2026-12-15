// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"log/slog"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/oplog"
)

// StackRender is a stack evaluated without a cluster in a region: what each
// of its releases would install there (RenderStack).
type StackRender struct {
	Stack  string `json:"stack"`
	Region string `json:"region"`
	// RegionFile is the file of the values of the region the stack took,
	// regions/<region>.vars.hcl; empty when it has none.
	RegionFile string `json:"region_file,omitempty"`
	// Releases are in the order of their dependencies, those of the parts
	// and of the plain files included.
	Releases []RenderedRelease `json:"releases"`
	Outputs  []Output          `json:"outputs"`
}

// RenderedRelease is a release of a rendered stack.
type RenderedRelease struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Part is the part the release is of; empty for the stack's own.
	Part string `json:"part,omitempty"`
	// Module and Version are those of the module of the release; empty for
	// the release of plain files.
	Module  string `json:"module,omitempty"`
	Version string `json:"version,omitempty"`
	// Enabled is false for a release that is switched off: it has no
	// resources.
	Enabled   bool       `json:"enabled"`
	Resources []Resource `json:"resources"`
}

// RenderStack evaluates the stack s in a region without a cluster, as the
// servers of the region plan it, with the values of its file of the region
// (and of those of its parts) under values; an empty region is the region
// of the stack. A stack that names its region is evaluated in it. What only
// a cluster knows is not there: a generated value is a fresh random value
// each time, no existing release is read, and the servers' defaults and
// node attributes are not applied.
func (e *Engine) RenderStack(ctx context.Context, s *Stack, region string, values Values) (_ *StackRender, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.render", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.render", "stack", s.Name(), "region", region)

	out, diags := e.renderStack(ctx, s, region, values)
	span.End(ctx, diagsErr(diags))

	return out, diags
}

func (e *Engine) renderStack(ctx context.Context, s *Stack, region string, values Values) (*StackRender, hcl.Diagnostics) {
	if region != "" && region != s.Region() {
		view := *s.s
		view.HostRegion = region
		s = &Stack{s: &view}
	}

	out := &StackRender{Stack: s.Name(), Region: s.Region()}

	file, values, diags := s.withRegionValues(out.Region, values)
	if diags.HasErrors() {
		return nil, diags
	}

	out.RegionFile = file

	vars, moreDiags := e.stackVariables(ctx, s, values)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return nil, diags
	}

	evalCtx, cancel := e.evaluationContext(ctx)
	defer cancel()

	res, moreDiags := eval.EvaluateStack(evalCtx, s.s, vars, func(string, string) (string, bool) { return generate(), false }, e.evalConfig())
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return nil, diags
	}

	out.Releases = make([]RenderedRelease, 0, len(res.Releases))
	for _, rr := range res.Releases {
		out.Releases = append(out.Releases, renderedRelease(rr))
	}

	out.Outputs = make([]Output, 0, len(res.Outputs))
	for _, o := range res.Outputs {
		out.Outputs = append(out.Outputs, Output(o))
	}

	return out, diags
}

// renderedRelease is the evaluated release rr as RenderStack shows it.
func renderedRelease(rr *eval.ReleaseResult) RenderedRelease {
	out := RenderedRelease{Name: rr.Name, Namespace: rr.Namespace, Enabled: rr.Enabled, Resources: []Resource{}}

	if rr.Part != nil {
		out.Part = rr.Part.Name
	}

	if rr.Release != nil && rr.Release.Module != nil && !rr.Release.Plain {
		out.Module, out.Version = rr.Release.Module.Metadata.Name, rr.Release.Module.Metadata.Version
	}

	if rr.Result == nil {
		return out
	}

	for _, r := range rr.Result.Resources {
		out.Resources = append(out.Resources, Resource{Kind: r.Kind, Name: r.Name, Spec: r.Spec, Hook: r.Hook, Secrets: r.Secrets})
	}

	return out
}
