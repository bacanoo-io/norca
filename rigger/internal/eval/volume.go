// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"

	"github.com/bacanoo-io/norca/rigger/host"
)

// The secrets of a CSI volume (design 5) are always secrets of the release,
// sensitive in the module or not, as the client secret of an auth method:
// the evaluation takes them out of the volume, before its block is written
// as text for the decoder of the host, into the secrets of the resource,
// which the host sends next to the volume and the release never stores.

// volumeSecretsName is the block (or the object attribute) of a volume that
// holds its secrets.
const volumeSecretsName = "secrets"

// volumeSecrets returns block without its secrets, and the secrets: the
// attributes of its secrets block, or the elements of its secrets object.
// A null secret is one not given. A dynamic secrets block is refused: its
// values would be evaluated with the rest of the block.
func volumeSecrets(block *hcl.Block, ctx *hcl.EvalContext) (*hcl.Block, map[string]host.Sensitive, hcl.Diagnostics) {
	body, ok := block.Body.(*hclsyntax.Body)
	if !ok {
		return nil, nil, unsupportedSyntax()
	}

	out := *body
	out.Attributes = maps.Clone(body.Attributes)
	out.Blocks = nil

	var c secretCollector

	found := false

	if attr, ok := body.Attributes[volumeSecretsName]; ok {
		delete(out.Attributes, volumeSecretsName)

		found = true

		c.fromAttribute(attr, ctx)
	}

	for _, b := range body.Blocks {
		switch {
		case b.Type == volumeSecretsName && found:
			c.diags = append(c.diags, secretsDiag("The secrets of a volume are written once.", b.DefRange()))
		case b.Type == volumeSecretsName:
			found = true

			c.fromBlock(b, ctx)
		case b.Type == blockDynamic && len(b.Labels) == 1 && b.Labels[0] == volumeSecretsName:
			c.diags = append(c.diags, secretsDiag("The secrets of a volume are a block or an object, not a dynamic block.", b.DefRange()))
		default:
			out.Blocks = append(out.Blocks, b)
		}
	}

	nb := *block
	nb.Body = &out

	return &nb, c.secrets, c.diags
}

// secretCollector collects the secrets of a volume and why some are
// refused.
type secretCollector struct {
	secrets map[string]host.Sensitive
	diags   hcl.Diagnostics
}

// add adds the secret name of the value v.
func (c *secretCollector) add(name string, v cty.Value, rng hcl.Range) {
	s, ok, diag := volumeSecret(name, v, rng)

	switch {
	case diag != nil:
		c.diags = append(c.diags, diag)
	case !ok:
	case c.secrets == nil:
		c.secrets = map[string]host.Sensitive{name: s}
	default:
		c.secrets[name] = s
	}
}

// addAll adds the elements of the value of a secrets object, by name.
func (c *secretCollector) addAll(v cty.Value, rng hcl.Range) {
	elems := secretElements(v, rng, &c.diags)
	for _, name := range slices.Sorted(maps.Keys(elems)) {
		c.add(name, elems[name], rng)
	}
}

// fromAttribute adds the secrets of a secrets attribute, an object.
func (c *secretCollector) fromAttribute(attr *hclsyntax.Attribute, ctx *hcl.EvalContext) {
	v, diags := attr.Expr.Value(ctx)
	c.diags = append(c.diags, diags...)

	if !diags.HasErrors() {
		c.addAll(v, attr.Expr.Range())
	}
}

// fromBlock adds the secrets of a secrets block: its attributes.
func (c *secretCollector) fromBlock(b *hclsyntax.Block, ctx *hcl.EvalContext) {
	if len(b.Body.Blocks) > 0 || len(b.Labels) > 0 {
		c.diags = append(c.diags, secretsDiag("The secrets block of a volume holds attributes only.", b.DefRange()))

		return
	}

	for _, name := range slices.Sorted(maps.Keys(b.Body.Attributes)) {
		a := b.Body.Attributes[name]

		v, diags := a.Expr.Value(ctx)
		c.diags = append(c.diags, diags...)

		if !diags.HasErrors() {
			c.add(name, v, a.Expr.Range())
		}
	}
}

// secretElements returns the elements of the value of a secrets attribute:
// an object or a map known at install time.
func secretElements(v cty.Value, rng hcl.Range, diags *hcl.Diagnostics) map[string]cty.Value {
	v, _ = v.Unmark()

	switch {
	case v.IsNull():
		return nil
	case !v.IsKnown() || !v.Type().IsObjectType() && !v.Type().IsMapType():
		*diags = append(*diags, secretsDiag("The secrets of a volume are an object known at install time.", rng))

		return nil
	}

	return v.AsValueMap()
}

// volumeSecret returns a secret of a volume: a string known at install
// time, which no runtime value is. ok is false for a null value, a secret
// not given.
func volumeSecret(name string, v cty.Value, rng hcl.Range) (s host.Sensitive, ok bool, diag *hcl.Diagnostic) {
	v, _ = v.UnmarkDeep()

	switch {
	case v.IsNull():
		return host.Sensitive{}, false, nil
	case holdsReference(v):
		return host.Sensitive{}, false, secretsDiag(fmt.Sprintf(
			"The secret %s of a volume takes a runtime value: a secret of a volume is known at install time.", name), rng)
	}

	str, err := convert.Convert(v, cty.String)
	if err != nil || !str.IsKnown() || str.IsNull() {
		return host.Sensitive{}, false, secretsDiag(fmt.Sprintf(
			"The secret %s of a volume is a string known at install time.", name), rng)
	}

	return host.NewSensitive(str.AsString()), true, nil
}

// volumeSecretsOfValue takes the secrets out of the value of a volume, for
// an engine without the decoder of the host: the object of its secrets
// block (or the one block a dynamic block makes), or its secrets object.
func volumeSecretsOfValue(v cty.Value, rng hcl.Range) (cty.Value, map[string]host.Sensitive, hcl.Diagnostics) {
	if !v.Type().IsObjectType() || !v.Type().HasAttribute(volumeSecretsName) {
		return v, nil, nil
	}

	raw, _ := v.GetAttr(volumeSecretsName).Unmark()
	if raw.IsKnown() && !raw.IsNull() && raw.Type().IsTupleType() && raw.LengthInt() == 1 {
		raw, _ = raw.Index(cty.NumberIntVal(0)).Unmark()
	}

	var c secretCollector

	c.addAll(raw, rng)

	top := v.AsValueMap()
	delete(top, volumeSecretsName)

	return cty.ObjectVal(top), c.secrets, c.diags
}

func secretsDiag(detail string, rng hcl.Range) *hcl.Diagnostic {
	return &hcl.Diagnostic{Severity: hcl.DiagError, Summary: "Invalid volume secrets", Detail: detail, Subject: rng.Ptr()}
}
