// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The network policies, admin network policies and service intentions of a
// release. They are stored in the region they are written to, as their
// endpoints do. A network policy is named by its namespace and name, an
// admin network policy by its name, and an intention, which has no name, by
// its key (structs.ReleaseIntentionName): its action and description change
// in place, a new key is a new intention.

// applyNetworkPolicy writes a network policy through its endpoint, with
// check-and-set when index is set (its endpoint has one).
func (op *releaseOp) applyNetworkPolicy(desired *structs.NetworkPolicy, index *uint64) (*applyResult, error) {
	out := &applyResult{}
	p := desired.Copy()
	p.CreateIndex, p.ModifyIndex = 0, 0
	req := &structs.NetworkPolicyUpsertRequest{
		NetworkPolicies: []*structs.NetworkPolicy{p}, WriteRequest: op.writeRequest(p.Namespace),
	}
	if index != nil {
		req.ExpectedModifyIndex = map[string]uint64{structs.NetworkPolicyIndexKey(p.Namespace, p.Name): *index}
	}
	var generic structs.GenericResponse
	err := op.m.srv.RPC("NetworkPolicy.UpsertNetworkPolicies", req, &generic)
	out.index = generic.Index
	return out, err
}

// applyAdminNetworkPolicy writes an admin network policy through its
// endpoint.
func (op *releaseOp) applyAdminNetworkPolicy(desired *structs.AdminNetworkPolicy) (*applyResult, error) {
	out := &applyResult{}
	p := desired.Copy()
	p.CreateIndex, p.ModifyIndex = 0, 0
	var generic structs.GenericResponse
	err := op.m.srv.RPC("NetworkPolicy.UpsertAdminNetworkPolicies", &structs.AdminNetworkPolicyUpsertRequest{
		AdminNetworkPolicies: []*structs.AdminNetworkPolicy{p}, WriteRequest: op.writeRequest(""),
	}, &generic)
	out.index = generic.Index
	return out, err
}

// applyServiceIntention writes an intention through its endpoint, which
// replaces the intention of the same key.
func (op *releaseOp) applyServiceIntention(desired *structs.ServiceIntention) (*applyResult, error) {
	out := &applyResult{}
	i := desired.Copy()
	i.CreateIndex, i.ModifyIndex = 0, 0
	var generic structs.GenericResponse
	err := op.m.srv.RPC("ServiceIntention.Upsert", &structs.ServiceIntentionUpsertRequest{
		Intentions: []*structs.ServiceIntention{i}, WriteRequest: op.writeRequest(i.Namespace),
	}, &generic)
	out.index = generic.Index
	return out, err
}

// intentionKey returns the key of the intention of a reference: its
// namespace and its name, "<source namespace>/<source>/<destination>".
// Namespaces and service names hold no "/".
func intentionKey(ref *structs.ReleaseResourceRef) (*structs.ServiceIntention, error) {
	parts := strings.Split(ref.Name, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, fmt.Errorf("invalid service intention reference %q", ref.Name)
	}
	return &structs.ServiceIntention{
		Namespace: ref.Namespace, SourceNamespace: parts[0], Source: parts[1], Destination: parts[2],
	}, nil
}

// networkContent returns what the user controls of a network policy, an
// admin network policy or an intention as it is stored: canonicalized as
// its endpoint does, without indexes, and with empty lists and maps left out
// (withoutEmpty), as a value that may be stored either way.
func networkContent(res *structs.ReleaseResource) any {
	var v any
	switch res.Type {
	case structs.ReleaseResourceNetworkPolicy:
		p := res.NetworkPolicy.Copy()
		p.Canonicalize()
		p.CreateIndex, p.ModifyIndex = 0, 0
		v = p
	case structs.ReleaseResourceAdminNetworkPolicy:
		p := res.AdminNetworkPolicy.Copy()
		p.Canonicalize()
		p.CreateIndex, p.ModifyIndex = 0, 0
		v = p
	case structs.ReleaseResourceServiceIntention:
		i := res.ServiceIntention.Copy()
		i.Canonicalize()
		i.CreateIndex, i.ModifyIndex = 0, 0
		v = i
	}
	data, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		return v
	}
	return withoutEmpty(generic)
}

// withoutEmpty returns v, a value decoded from JSON, without the nulls,
// empty lists and empty objects of its objects.
func withoutEmpty(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			item = withoutEmpty(item)
			switch y := item.(type) {
			case nil:
				continue
			case []any:
				if len(y) == 0 {
					continue
				}
			case map[string]any:
				if len(y) == 0 {
					continue
				}
			}
			out[k] = item
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = withoutEmpty(item)
		}
		return out
	default:
		return v
	}
}

// allowNetworkResource reports whether aclObj has what the endpoint of a
// network policy, an admin network policy or an intention checks: to write
// it with write, else to read it. ok is false for the other types.
func allowNetworkResource(aclObj *acl.ACL, res *structs.ReleaseResource, write bool) (allowed, ok bool) {
	switch res.Type {
	case structs.ReleaseResourceNetworkPolicy:
		ns := res.NetworkPolicy.Namespace
		if write {
			return aclObj.AllowNetworkPolicyWrite(ns), true
		}
		return aclObj.AllowNetworkPolicyRead(ns), true
	case structs.ReleaseResourceAdminNetworkPolicy:
		return allowNetworkPolicyOperator(aclObj, write), true
	case structs.ReleaseResourceServiceIntention:
		ns := res.ServiceIntention.Namespace
		if write {
			return aclObj.AllowNsOp(ns, acl.NamespaceCapabilityWriteIntention), true
		}
		return aclObj.AllowNsOp(ns, acl.NamespaceCapabilityReadJob), true
	}
	return false, false
}

// networkResourceError returns why the endpoint of a network policy, an
// admin network policy or an intention would refuse res for what it checks
// without the state (nil for the other types): the kind canonicalized and
// validated.
func networkResourceError(res *structs.ReleaseResource) error {
	switch res.Type {
	case structs.ReleaseResourceNetworkPolicy:
		p := res.NetworkPolicy.Copy()
		p.Canonicalize()
		return p.Validate()
	case structs.ReleaseResourceAdminNetworkPolicy:
		p := res.AdminNetworkPolicy.Copy()
		p.Canonicalize()
		return p.Validate()
	case structs.ReleaseResourceServiceIntention:
		i := res.ServiceIntention.Copy()
		i.Canonicalize()
		return i.Validate()
	}
	return nil
}
