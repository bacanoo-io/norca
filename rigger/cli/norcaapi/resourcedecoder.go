// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/helper/resourcespec"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsimple"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// ResourceDecoder decodes object kinds, objects, quotas and external
// services with the parsers of Norca (its module helper/resourcespec): a
// resource of a module is the one the same file makes with norca
// object-kind apply, norca quota apply and norca service apply, the
// columns and webhooks of a kind in their order (design 4.5: each kind
// keeps the format Norca reads for it). A node pool is decoded as norca
// node pool apply decodes its file: a node_pool block into the API type. A
// network policy and an admin network policy are decoded as norca
// network-policy apply reads their files (with -admin for the latter), a
// CSI volume as norca volume register reads its file.
//
// A module names a resource by the label of its block; the file of Norca
// names a kind and an external service by the label, and an object and a
// quota by its name attribute. A name attribute of the block is the name in
// Norca's file, else the label is; a quota without one is named by the
// release mapping (releaseResource), which refuses a copy of for_each or
// count without a name of its own.
//
// The kinds of the other parsers of Norca keep the value of their block,
// mapped onto Norca's API type by the hcl tags and the names of its fields
// (releaseResource), which reads their format the same way: a namespace, an
// ACL policy, a Variable (whose secret items must not be written into a
// text) and an admission policy. So do the ACL roles, auth methods (whose
// client secret must not be written into a text either) and binding rules,
// whose attributes are the fields of their API types in snake case.
type ResourceDecoder struct{}

var _ host.ResourceDecoder = ResourceDecoder{}

// Kinds are object kinds, objects, quotas, node pools, network policies,
// admin network policies, CSI volumes and external services.
func (ResourceDecoder) Kinds() []resource.Kind {
	return []resource.Kind{
		resource.KindQuota, resource.KindNodePool, resource.KindAdminNetworkPolicy, resource.KindNetworkPolicy,
		resource.KindVolume, resource.KindObjectKind, resource.KindExternalService, resource.KindObject,
	}
}

// DecodeResource decodes the block in src.
func (ResourceDecoder) DecodeResource(_ context.Context, kind resource.Kind, name string, src []byte) (json.RawMessage, hcl.Diagnostics) {
	f, diags := hclwrite.ParseConfig(src, name+".hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return nil, diags
	}

	if !slices.Contains(ResourceDecoder{}.Kinds(), kind) {
		return nil, decodeDiag(kind, name, notDecoded(kind))
	}

	blocks := f.Body().Blocks()
	if len(blocks) != 1 {
		return nil, decodeDiag(kind, name, fmt.Errorf("the text holds %d blocks, not one", len(blocks)))
	}

	block := blocks[0]

	label, err := nameOf(block.Body(), name)
	if err != nil {
		return nil, decodeDiag(kind, name, err)
	}

	spec, err := decodeKind(f, kind, block, label, name)
	if err != nil {
		return nil, decodeDiag(kind, name, err)
	}

	data, err := json.Marshal(spec)
	if err != nil {
		return nil, decodeDiag(kind, name, err)
	}

	return data, nil
}

// decodeKind decodes the block of a kind with the parser of Norca for it.
func decodeKind(f *hclwrite.File, kind resource.Kind, block *hclwrite.Block, label, name string) (any, error) {
	switch kind {
	case resource.KindObjectKind:
		return objectKind(f, block, label, name)
	case resource.KindQuota:
		return quota(block)
	case resource.KindExternalService:
		return externalService(block, label, name)
	case resource.KindNodePool:
		return nodePool(block, label, name)
	case resource.KindNetworkPolicy, resource.KindAdminNetworkPolicy:
		return networkPolicy(kind, block, label, name)
	case resource.KindVolume:
		return volume(block)
	case resource.KindObject:
		return object(block, label, name)
	case resource.KindNamespace, resource.KindACLPolicy, resource.KindACLRole, resource.KindACLAuthMethod,
		resource.KindACLBindingRule, resource.KindServiceIntention, resource.KindVariable,
		resource.KindAdmissionPolicy, resource.KindJob, resource.KindSchedulerConfig, resource.KindAutopilotConfig,
		resource.KindKVEntry:
		return nil, notDecoded(kind)
	default:
		return nil, notDecoded(kind)
	}
}

// objectKind decodes an object kind: kind "<Kind>" { group = ..., ... }.
func objectKind(f *hclwrite.File, block *hclwrite.Block, label, name string) (*api.ObjectKind, error) {
	block.Body().RemoveAttribute("name")
	block.SetLabels([]string{label})

	return resourcespec.ParseObjectKindNoFiles(name+".kind.hcl", f.Bytes(), false)
}

// object decodes an object: its attributes and blocks at the top of the
// file.
func object(block *hclwrite.Block, label, name string) (*api.CustomObject, error) {
	out := topLevel(block, false)
	out.Body().SetAttributeValue("name", cty.StringVal(label))

	return resourcespec.ParseCustomObjectNoFiles(name+".object.hcl", out.Bytes(), false)
}

// notDecoded is the error of a kind the decoder does not decode.
func notDecoded(kind resource.Kind) error {
	return fmt.Errorf("a %s is not decoded here", kind)
}

// errTemplateSequence is the error of a text that Norca's quota file can't
// hold as it is.
var errTemplateSequence = errors.New(`a text holds "${" or "%{", which the HCL 1 parser of Norca's quota file ` +
	`would keep with the escape of HCL 2 ("$${", "%%{"): it is not taken`)

// quota decodes a quota: its attributes and blocks at the top of the file,
// as norca quota apply reads it. Its name is that of its name attribute;
// without one, the release mapping names it (releaseResource).
func quota(block *hclwrite.Block) (*api.QuotaSpec, error) {
	src := topLevel(block, true).Bytes()

	// The parser of the quota file is of HCL 1, which has no escapes of
	// templates: "$${" would stay "$${", so the text would not be the
	// value of the module.
	if bytes.Contains(src, []byte("$${")) || bytes.Contains(src, []byte("%%{")) {
		return nil, errTemplateSequence
	}

	return resourcespec.ParseQuota(src)
}

// externalService decodes an external service: the block as an
// external_service block of norca service apply, named by label.
func externalService(block *hclwrite.Block, label, name string) (*api.ExternalServiceItem, error) {
	block.Body().RemoveAttribute("name")
	block.SetType("external_service")
	block.SetLabels([]string{label})

	out := hclwrite.NewEmptyFile()
	out.Body().AppendBlock(block)

	return resourcespec.ParseExternalService(name+".external.hcl", out.Bytes())
}

// nodePool decodes a node pool: the block as norca node pool apply reads
// it, a node_pool block named by its label, which is label. Without a name
// attribute the pool is named by the release mapping (releaseResource), as a
// quota is: the copies of for_each or count have no name of their own to
// give.
func nodePool(block *hclwrite.Block, label, name string) (*api.NodePool, error) {
	named := block.Body().GetAttribute("name") != nil

	block.Body().RemoveAttribute("name")
	block.SetType("node_pool")
	block.SetLabels([]string{label})

	out := hclwrite.NewEmptyFile()
	out.Body().AppendBlock(block)

	var spec struct {
		NodePool *api.NodePool `hcl:"node_pool,block"`
	}
	if err := hclsimple.Decode(name+".pool.hcl", out.Bytes(), nil, &spec); err != nil {
		return nil, err
	}

	if !named {
		spec.NodePool.Name = ""
	}

	return spec.NodePool, nil
}

// networkPolicy decodes a network policy or an admin network policy: the
// attributes and blocks of the block at the top of the file, as norca
// network-policy apply reads them, named by the name attribute or else by
// label. Without a name attribute the release mapping names it
// (releaseResource), so that the copies of for_each or count, which have no
// name of their own to give, are refused.
func networkPolicy(kind resource.Kind, block *hclwrite.Block, label, name string) (any, error) {
	named := block.Body().GetAttribute("name") != nil
	if !named {
		block.Body().SetAttributeValue("name", cty.StringVal(label))
	}

	src := topLevel(block, true).Bytes()

	if kind == resource.KindAdminNetworkPolicy {
		policy, err := resourcespec.ParseAdminNetworkPolicy(name+".admin-network.hcl", src, false)
		if err == nil && !named {
			policy.Name = ""
		}

		return policy, err
	}

	policy, err := resourcespec.ParseNetworkPolicy(name+".network.hcl", src, false)
	if err == nil && !named {
		policy.Name = ""
	}

	return policy, err
}

// volume decodes a CSI volume: the attributes and blocks of the block at the
// top of the file, as norca volume register reads them. Its ID is that of
// its id attribute; without one, the release mapping names it
// (releaseResource), as a quota. Its secrets are taken out by the
// evaluation before the block is written as text, and a text that holds
// some anyway is refused: they are never decoded into the spec.
func volume(block *hclwrite.Block) (*api.CSIVolume, error) {
	src := topLevel(block, true).Bytes()

	// The parser of the volume file is of HCL 1, as the one of the quota
	// file.
	if bytes.Contains(src, []byte("$${")) || bytes.Contains(src, []byte("%%{")) {
		return nil, errTemplateSequence
	}

	vol, err := resourcespec.ParseCSIVolume(src)
	if err != nil {
		return nil, err
	}

	if len(vol.Secrets) > 0 {
		return nil, errors.New("the secrets of a volume are not written into its text")
	}

	return vol, nil
}

// topLevel writes the attributes and blocks of block at the top of a new
// file, its name attribute only with withName.
func topLevel(block *hclwrite.Block, withName bool) *hclwrite.File {
	out := hclwrite.NewEmptyFile()

	for n, a := range block.Body().Attributes() {
		if n != "name" || withName {
			out.Body().SetAttributeRaw(n, a.Expr().BuildTokens(nil))
		}
	}

	for _, b := range block.Body().Blocks() {
		out.Body().AppendBlock(b)
	}

	return out
}

// nameOf is the string of the name attribute of body, else name.
func nameOf(body *hclwrite.Body, name string) (string, error) {
	a := body.GetAttribute("name")
	if a == nil {
		return name, nil
	}

	expr, diags := hclsyntax.ParseExpression(a.Expr().BuildTokens(nil).Bytes(), "name", hcl.InitialPos)
	if diags.HasErrors() {
		return "", diags
	}

	v, diags := expr.Value(nil)
	if diags.HasErrors() {
		return "", diags
	}

	if v.Type() != cty.String || v.IsNull() {
		return "", errors.New("name is not a string")
	}

	return v.AsString(), nil
}

func decodeDiag(kind resource.Kind, name string, err error) hcl.Diagnostics {
	return hcl.Diagnostics{{
		Severity: hcl.DiagError, Summary: "Invalid " + string(kind),
		Detail: fmt.Sprintf("The %s %s is not one Norca takes: %s.", kind, name, err),
	}}
}
