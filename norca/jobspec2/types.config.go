// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec2

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/jobspec2/hclutil"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/dynblock"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

const (
	variablesLabel = "variables"
	variableLabel  = "variable"
	localsLabel    = "locals"
	vaultLabel     = "vault"
	taskLabel      = "task"

	inputVariablesAccessor = "var"
	localsAccessor         = "local"
)

type jobConfig struct {
	JobID string `hcl:",label"`
	Job   *api.Job

	ParseConfig *ParseConfig

	Vault *api.Vault  `hcl:"vault,block"`
	Tasks []*api.Task `hcl:"task,block"`

	InputVariables Variables
	LocalVariables Variables

	LocalBlocks []*LocalBlock
}

func newJobConfig(parseConfig *ParseConfig) *jobConfig {
	return &jobConfig{
		ParseConfig: parseConfig,

		InputVariables: Variables{},
		LocalVariables: Variables{},
	}
}

var jobConfigSchema = &hcl.BodySchema{
	Blocks: []hcl.BlockHeaderSchema{
		{Type: variablesLabel},
		{Type: variableLabel, LabelNames: []string{"name"}},
		{Type: localsLabel},
		{Type: "job", LabelNames: []string{"name"}},
	},
}

func (c *jobConfig) decodeBody(body hcl.Body) hcl.Diagnostics {
	content, diags := body.Content(jobConfigSchema)
	if len(diags) != 0 {
		return diags
	}

	diags = append(diags, c.decodeInputVariables(content)...)
	diags = append(diags, c.parseLocalVariables(content)...)
	diags = append(diags, c.collectInputVariableValues(c.ParseConfig.Envs, c.ParseConfig.parsedVarFiles, toVars(c.ParseConfig.ArgVars))...)

	_, moreDiags := c.InputVariables.Values()
	diags = append(diags, moreDiags...)
	_, moreDiags = c.LocalVariables.Values()
	diags = append(diags, moreDiags...)
	diags = append(diags, c.evaluateLocalVariables(c.LocalBlocks)...)

	// Errors at this point are likely syntax errors which can result in
	// invalid state when we try to decode the rest of the job. If we continue
	// we may panic and that will obscure the error, so return early so the
	// user can be told how to fix their jobspec.
	if diags.HasErrors() {
		return diags
	}
	nctx := c.EvalContext()

	diags = append(diags, c.decodeJob(content, nctx)...)
	return diags
}

// decodeInputVariables looks in the found blocks for 'variables' and
// 'variable' blocks. It should be called firsthand so that other blocks can
// use the variables.
func (c *jobConfig) decodeInputVariables(content *hcl.BodyContent) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, block := range content.Blocks {
		switch block.Type {
		case variableLabel:
			moreDiags := c.InputVariables.decodeVariableBlock(block, nil)
			diags = append(diags, moreDiags...)
		case variablesLabel:
			attrs, moreDiags := block.Body.JustAttributes()
			diags = append(diags, moreDiags...)
			for key, attr := range attrs {
				moreDiags = c.InputVariables.decodeVariable(key, attr, nil)
				diags = append(diags, moreDiags...)
			}
		}
	}
	return diags
}

// parseLocalVariables looks in the found blocks for 'locals' blocks. It
// should be called after parsing input variables so that they can be
// referenced.
func (c *jobConfig) parseLocalVariables(content *hcl.BodyContent) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, block := range content.Blocks {
		switch block.Type {
		case localsLabel:
			attrs, moreDiags := block.Body.JustAttributes()
			diags = append(diags, moreDiags...)
			for name, attr := range attrs {
				if _, found := c.LocalVariables[name]; found {
					diags = append(diags, &hcl.Diagnostic{
						Severity: hcl.DiagError,
						Summary:  "Duplicate value in " + localsLabel,
						Detail:   "Duplicate " + name + " definition found.",
						Subject:  attr.NameRange.Ptr(),
						Context:  block.DefRange.Ptr(),
					})
					return diags
				}
				c.LocalBlocks = append(c.LocalBlocks, &LocalBlock{
					Name: name,
					Expr: attr.Expr,
				})
			}
		}
	}

	return diags
}

func (c *jobConfig) decodeTopLevelExtras(content *hcl.BodyContent, ctx *hcl.EvalContext) hcl.Diagnostics {
	var diags hcl.Diagnostics

	var foundVault *hcl.Block
	for _, b := range content.Blocks {
		if b.Type == vaultLabel {
			if foundVault != nil {
				diags = append(diags, duplicateBlock(b, foundVault))
				continue
			}
			foundVault = b

			v := &api.Vault{}
			diags = append(diags, hclDecoder.DecodeBody(b.Body, ctx, v)...)
			c.Vault = v

		} else if b.Type == taskLabel {
			t := &api.Task{}
			diags = append(diags, hclDecoder.DecodeBody(b.Body, ctx, t)...)
			if len(b.Labels) == 1 {
				t.Name = b.Labels[0]
				c.Tasks = append(c.Tasks, t)
			}
		}
	}

	return diags
}

// duplicateBlock is the error of a block that is there a second time.
func duplicateBlock(b, previous *hcl.Block) *hcl.Diagnostic {
	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  fmt.Sprintf("Duplicate %s block", b.Type),
		Detail: fmt.Sprintf(
			"Only one block of type %q is allowed. Previous definition was at %s.",
			b.Type, previous.DefRange.String(),
		),
		Subject: &b.DefRange,
	}
}

// evaluateLocalVariables evaluates the locals, each one after those that it
// refers to. The order counts also where nothing fails: try(local.a, "x") is "x"
// when local.a is not there yet.
func (c *jobConfig) evaluateLocalVariables(locals []*LocalBlock) hcl.Diagnostics {
	if len(locals) > 0 && c.LocalVariables == nil {
		c.LocalVariables = Variables{}
	}

	// They come out of a map.
	slices.SortFunc(locals, func(a, b *LocalBlock) int {
		x, y := a.Expr.Range(), b.Expr.Range()
		return cmp.Or(cmp.Compare(x.Filename, y.Filename), cmp.Compare(x.Start.Byte, y.Start.Byte))
	})
	pending := make(map[string]*localReferences, len(locals))
	for _, local := range locals {
		pending[local.Name] = newLocalReferences(local)
	}

	for len(locals) > 0 {
		rest, diags := c.evaluateReadyLocals(locals, pending, false)
		if diags.HasErrors() {
			return diags
		}
		if len(rest) == len(locals) {
			// Only a local that takes "local" as a whole can go on now. Which
			// others it needs is known when it has them.
			rest, diags = c.evaluateReadyLocals(locals, pending, true)
			if len(rest) == len(locals) {
				if diags.HasErrors() {
					return diags
				}
				return hcl.Diagnostics{circularLocals(locals[0], pending)}
			}
		}
		locals = rest
	}
	return nil
}

// evaluateReadyLocals evaluates the locals that refer to no pending one, and
// returns the others. Those that take "local" as a whole are only tried with
// whole set.
func (c *jobConfig) evaluateReadyLocals(locals []*LocalBlock, pending map[string]*localReferences, whole bool) ([]*LocalBlock, hcl.Diagnostics) {
	var rest []*LocalBlock
	var diags hcl.Diagnostics
	for _, local := range locals {
		refs := pending[local.Name]
		if refs.nextPending(pending) != "" || refs.whole && !whole {
			rest = append(rest, local)
			continue
		}
		moreDiags := c.evaluateLocalVariable(local)
		diags = append(diags, moreDiags...)
		if moreDiags.HasErrors() {
			rest = append(rest, local)
			continue
		}
		delete(pending, local.Name)
	}
	return rest, diags
}

// localReferences are the references of a local to other ones.
type localReferences struct {
	names []string

	// whole is set when the expression has "local" without a name that is known
	// before it is evaluated, as in local[var.name].
	whole bool
}

func newLocalReferences(local *LocalBlock) *localReferences {
	refs := &localReferences{}
	for _, t := range local.Expr.Variables() {
		if t.RootName() != localsAccessor {
			continue
		}
		name := ""
		if len(t) > 1 {
			switch step := t[1].(type) {
			case hcl.TraverseAttr:
				name = step.Name
			case hcl.TraverseIndex:
				if step.Key.Type() == cty.String {
					name = step.Key.AsString()
				}
			}
		}
		if name == "" {
			refs.whole = true
			continue
		}
		refs.names = append(refs.names, name)
	}
	return refs
}

// nextPending returns the first name that is still pending, or "".
func (r *localReferences) nextPending(pending map[string]*localReferences) string {
	for _, name := range r.names {
		if _, ok := pending[name]; ok {
			return name
		}
	}
	return ""
}

// circularLocals returns the error of locals that wait for each other. Each
// pending local waits for another one, so the way from any of them ends in a
// circle.
func circularLocals(local *LocalBlock, pending map[string]*localReferences) *hcl.Diagnostic {
	var way []string
	name := local.Name
	for !slices.Contains(way, name) {
		way = append(way, name)
		name = pending[name].nextPending(pending)
	}
	way = append(way[slices.Index(way, name):], name)
	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  "Circular reference in " + localsLabel,
		Detail:   localsAccessor + "." + strings.Join(way, " -> "+localsAccessor+"."),
		Subject:  local.Expr.Range().Ptr(),
	}
}

func (c *jobConfig) evaluateLocalVariable(local *LocalBlock) hcl.Diagnostics {
	var diags hcl.Diagnostics

	value, moreDiags := local.Expr.Value(c.EvalContext())
	diags = append(diags, moreDiags...)
	if moreDiags.HasErrors() {
		return diags
	}
	c.LocalVariables[local.Name] = &Variable{
		Name: local.Name,
		Values: []VariableAssignment{{
			Value: value,
			Expr:  local.Expr,
			From:  "default",
		}},
		Type: value.Type(),
	}

	return diags
}

func (c *jobConfig) decodeJob(content *hcl.BodyContent, ctx *hcl.EvalContext) hcl.Diagnostics {
	var diags hcl.Diagnostics

	c.Job = &api.Job{}

	var found *hcl.Block
	for _, b := range content.Blocks {
		if b.Type != "job" {
			continue
		}

		body := hclutil.BlocksAsAttrs(b.Body)
		body = dynblock.Expand(body, ctx)

		if found != nil {
			diags = append(diags, duplicateBlock(b, found))
			continue
		}
		found = b

		c.JobID = b.Labels[0]

		metaAttr, body, mdiags := decodeAsAttribute(body, ctx, "meta")
		diags = append(diags, mdiags...)

		extra, remain, mdiags := body.PartialContent(&hcl.BodySchema{
			Blocks: []hcl.BlockHeaderSchema{
				{Type: "vault"},
				{Type: "task", LabelNames: []string{"name"}},
			},
		})

		diags = append(diags, mdiags...)
		diags = append(diags, c.decodeTopLevelExtras(extra, ctx)...)
		diags = append(diags, hclDecoder.DecodeBody(remain, ctx, c.Job)...)

		if metaAttr != nil {
			c.Job.Meta = metaAttr
		}
	}

	if found == nil {
		diags = append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Missing job block",
			Detail:   "A job block is required",
		})
	}

	return diags

}

func (c *jobConfig) EvalContext() *hcl.EvalContext {
	vars, _ := c.InputVariables.Values()
	locals, _ := c.LocalVariables.Values()
	return &hcl.EvalContext{
		Functions: Functions(c.ParseConfig.BaseDir, c.ParseConfig.AllowFS),
		Variables: map[string]cty.Value{
			inputVariablesAccessor: cty.ObjectVal(vars),
			localsAccessor:         cty.ObjectVal(locals),
		},
		UndefinedVariable: c.runtimeReference,
	}
}

// runtimeReference gives a reference that the job file does not define back as
// its text in "${...}": it is resolved on the node.
func (c *jobConfig) runtimeReference(t hcl.Traversal) (cty.Value, hcl.Diagnostics) {
	body := c.ParseConfig.Body
	if isJSON(body) {
		// The positions are those of the string after its escapes are
		// resolved, not of the file.
		return cty.StringVal("${" + traversalText(t) + "}"), nil
	}

	rng := t.SourceRange()
	start, end := rng.Start.Byte, rng.End.Byte

	// A reference with nothing but spaces beside it in its "${...}" keeps them.
	before := bytes.TrimRight(body[:start], " ")
	after := bytes.TrimLeft(body[end:], " ")
	opening, closing := "${", "}"
	if bytes.HasSuffix(before, []byte(opening)) {
		opening = string(body[len(before)-len(opening) : start])
		if bytes.HasPrefix(after, []byte(closing)) {
			closing = string(body[end : len(body)-len(after)+len(closing)])
		}
	}

	return cty.StringVal(opening + string(body[start:end]) + closing), nil
}

// traversalText returns the text of a reference without the spaces in it.
func traversalText(t hcl.Traversal) string {
	var b strings.Builder
	for _, step := range t {
		switch step := step.(type) {
		case hcl.TraverseRoot:
			b.WriteString(step.Name)
		case hcl.TraverseAttr:
			b.WriteString("." + step.Name)
		case hcl.TraverseIndex:
			key := string(hclwrite.TokensForValue(step.Key).Bytes())
			// An index is written a.0 or a[0], which are not the same to
			// the node. The first has nothing but the dot before the number.
			if step.SrcRange.End.Byte-step.SrcRange.Start.Byte == len(".")+len(key) {
				b.WriteString("." + key)
			} else {
				b.WriteString("[" + key + "]")
			}
		}
	}
	return b.String()
}

func toVars(vars []string) map[string]string {
	attrs := make(map[string]string, len(vars))
	for _, arg := range vars {
		parts := strings.SplitN(arg, "=", 2)
		if len(parts) == 2 {
			attrs[parts[0]] = parts[1]
		}
	}

	return attrs
}
