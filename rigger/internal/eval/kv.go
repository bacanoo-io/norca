// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"encoding/base64"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// A key of the built-in Consul KV of Norca (design 5): the block
// kv_entry "<key>" of a <name>.kv.hcl file. Its label is the key, which
// holds slashes and dots no file name has; a copy of for_each or count
// names its key with the key attribute. The value is a text (value) or any
// bytes in base64 (value_base64); the evaluation turns both into
// value_base64, which the host decodes. The value is stored in the key and
// in the revisions of the release, so a kv_entry takes no sensitive value.

// The attributes of a kv_entry block.
const (
	kvKeyName         = "key"
	kvValueName       = "value"
	kvValueBase64Name = "value_base64"
	kvFlagsName       = "flags"
	kvCreateOnlyName  = "create_only"
	kvNamespaceName   = "namespace"
	kvPathName        = "path"
	kvBackendName     = "backend"
)

// kvAttributes are the attributes a kv_entry takes.
var kvAttributes = []string{
	kvBackendName, kvCreateOnlyName, kvFlagsName, kvKeyName, kvNamespaceName, kvPathName, kvValueName, kvValueBase64Name,
}

// kvTypedAttributes are the attributes of a kv_entry that are known values
// of one type.
var kvTypedAttributes = map[string]cty.Type{
	kvNamespaceName: cty.String, kvPathName: cty.String, kvBackendName: cty.String, kvCreateOnlyName: cty.Bool,
}

// kvEntryValue checks the value of a kv_entry block and returns it with its
// key (the key attribute, else the label of the block) and its value in
// value_base64.
func kvEntryValue(r *lang.Resource, v cty.Value, ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	rng := r.Block.DefRange

	// The sensitive values are reported already (sensitiveInResource).
	if v.ContainsMarked() || !v.Type().IsObjectType() {
		return v, nil
	}

	attrs := v.AsValueMap()
	if attrs == nil {
		attrs = map[string]cty.Value{}
	}

	var diags hcl.Diagnostics

	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		if !slices.Contains(kvAttributes, name) {
			diags = append(diags, kvDiag(fmt.Sprintf("A kv_entry takes the attributes %s; %s is not one of them.",
				strings.Join(kvAttributes, ", "), name), rng))
		}
	}

	key, moreDiags := kvEntryKey(r, attrs, ctx)
	diags = append(diags, moreDiags...)

	value, moreDiags := kvEntryBytes(attrs, rng)
	diags = append(diags, moreDiags...)

	diags = append(diags, kvConvertTyped(attrs, rng)...)

	if a, ok := attrs[kvFlagsName]; ok {
		if diag := kvFlags(a, rng); diag != nil {
			diags = append(diags, diag)
		}
	}

	if diags.HasErrors() {
		return v, diags
	}

	delete(attrs, kvValueName)
	attrs[kvKeyName] = cty.StringVal(key)
	attrs[kvValueBase64Name] = cty.StringVal(base64.StdEncoding.EncodeToString(value))

	return cty.ObjectVal(attrs), diags
}

// kvConvertTyped converts the typed attributes of attrs in place, each to
// its type, and reports one that is not a value of it known at install
// time.
func kvConvertTyped(attrs map[string]cty.Value, rng hcl.Range) hcl.Diagnostics {
	var diags hcl.Diagnostics

	for _, name := range slices.Sorted(maps.Keys(kvTypedAttributes)) {
		a, ok := attrs[name]
		if !ok {
			continue
		}

		want := kvTypedAttributes[name]

		c, err := convert.Convert(a, want)
		if err != nil || !c.IsWhollyKnown() || holdsReference(a) {
			diags = append(diags, kvDiag(fmt.Sprintf("The %s of a kv_entry is a %s known at install time.",
				name, want.FriendlyName()), rng))

			continue
		}

		attrs[name] = c
	}

	return diags
}

// kvEntryKey returns the key of a kv_entry: its key attribute, else the
// label of its block. A copy of for_each or count writes its key: the label
// is the same for all copies.
func kvEntryKey(r *lang.Resource, attrs map[string]cty.Value, ctx *hcl.EvalContext) (string, hcl.Diagnostics) {
	rng := r.Block.DefRange

	a, ok := attrs[kvKeyName]
	if !ok {
		_, each := ctx.Variables[eachRoot]
		_, count := ctx.Variables[metaCount]

		if each || count {
			return "", hcl.Diagnostics{kvDiag("A copy of for_each or count writes its key: the label of the block is the same for all copies.", rng)}
		}

		if len(r.Block.Labels) != 1 || r.Block.Labels[0] == "" {
			return "", hcl.Diagnostics{kvDiag("A kv_entry is labelled with its key.", rng)}
		}

		return r.Block.Labels[0], nil
	}

	s, err := convert.Convert(a, cty.String)
	if err != nil || !s.IsWhollyKnown() || s.IsNull() || holdsReference(a) || s.AsString() == "" {
		return "", hcl.Diagnostics{kvDiag("The key of a kv_entry is a text known at install time.", rng)}
	}

	return s.AsString(), nil
}

// kvEntryBytes returns the value of a kv_entry: its value (a text) or its
// value_base64 (any bytes), exactly one of them. A diagnostic never holds
// the value.
func kvEntryBytes(attrs map[string]cty.Value, rng hcl.Range) ([]byte, hcl.Diagnostics) {
	text, hasText := attrs[kvValueName]
	encoded, hasEncoded := attrs[kvValueBase64Name]

	switch {
	case hasText && hasEncoded:
		return nil, hcl.Diagnostics{kvDiag("A kv_entry takes value or value_base64, not both.", rng)}
	case !hasText && !hasEncoded:
		return nil, hcl.Diagnostics{kvDiag("A kv_entry needs value (a text) or value_base64 (any bytes in base64).", rng)}
	}

	name, a := kvValueName, text
	if hasEncoded {
		name, a = kvValueBase64Name, encoded
	}

	s, err := convert.Convert(a, cty.String)
	if err != nil || !s.IsWhollyKnown() || s.IsNull() || holdsReference(a) {
		return nil, hcl.Diagnostics{kvDiag(fmt.Sprintf("The %s of a kv_entry is a text known at install time.", name), rng)}
	}

	if !hasEncoded {
		return []byte(s.AsString()), nil
	}

	value, err := base64.StdEncoding.DecodeString(s.AsString())
	if err != nil {
		return nil, hcl.Diagnostics{kvDiag("The value_base64 of a kv_entry is not standard base64.", rng)}
	}

	return value, nil
}

// kvFlags checks the flags of a kv_entry: a whole number from 0 to 2^64-1.
func kvFlags(a cty.Value, rng hcl.Range) *hcl.Diagnostic {
	n, err := convert.Convert(a, cty.Number)
	if err != nil || !n.IsWhollyKnown() || n.IsNull() || holdsReference(a) {
		return kvDiag("The flags of a kv_entry are a number known at install time.", rng)
	}

	f := n.AsBigFloat()

	i, acc := f.Int(nil)
	if acc != big.Exact || !i.IsUint64() {
		return kvDiag("The flags of a kv_entry are a whole number from 0 to 18446744073709551615.", rng)
	}

	return nil
}

func kvDiag(detail string, rng hcl.Range) *hcl.Diagnostic {
	return &hcl.Diagnostic{Severity: hcl.DiagError, Summary: "Invalid kv_entry", Detail: detail, Subject: rng.Ptr()}
}
