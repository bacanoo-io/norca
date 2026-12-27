// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/go-multierror"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The ACL roles, auth methods and binding rules of a release. A role and an
// auth method are named by their names, a binding rule by its content
// (structs.ReleaseBindingRuleKey): the endpoints update a role and a
// binding rule by their IDs, which the release looks up when it writes
// them. The OIDC client secret of an auth method is never stored in the
// release: it comes with the request (ReleaseApplyRequest.AuthMethodSecrets)
// or stays the one the method has.

// applyACLRole writes a role through its endpoint: as an update of the role
// of its name when there is one, which keeps its ID and so the links of the
// tokens to it. With index set the write is a check-and-set.
func (op *releaseOp) applyACLRole(desired *structs.ACLRole, index *uint64) (*applyResult, error) {
	srv := op.m.srv
	out := &applyResult{}
	role := desired.Copy()
	role.ID, role.Hash, role.CreateIndex, role.ModifyIndex = "", nil, 0, 0
	existing, err := srv.State().GetACLRoleByName(nil, role.Name)
	if err != nil {
		return out, err
	}
	if existing != nil {
		role.ID = existing.ID
	}
	req := &structs.ACLRolesUpsertRequest{ACLRoles: []*structs.ACLRole{role}, WriteRequest: op.writeRequest("")}
	if index != nil {
		req.ExpectedModifyIndex = map[string]uint64{role.Name: *index}
	}
	var reply structs.ACLRolesUpsertResponse
	err = srv.RPC(structs.ACLUpsertRolesRPCMethod, req, &reply)
	if err == nil && len(reply.ACLRoles) == 1 && reply.ACLRoles[0] != nil {
		out.index = reply.ACLRoles[0].ModifyIndex
	}
	return out, err
}

// applyACLAuthMethod writes an auth method through its endpoint, which
// updates the method of the same name. The method carries its client secret
// already (withAuthMethodSecret).
func (op *releaseOp) applyACLAuthMethod(desired *structs.ACLAuthMethod) (*applyResult, error) {
	srv := op.m.srv
	out := &applyResult{}
	method := desired.Copy()
	method.Hash, method.CreateIndex, method.ModifyIndex = nil, 0, 0
	method.CreateTime, method.ModifyTime = time.Time{}, time.Time{}
	existing, err := srv.State().GetACLAuthMethodByName(nil, method.Name)
	if err != nil {
		return out, err
	}
	if existing != nil {
		method.CreateTime = existing.CreateTime
	}
	var reply structs.ACLAuthMethodUpsertResponse
	err = srv.RPC(structs.ACLUpsertAuthMethodsRPCMethod, &structs.ACLAuthMethodUpsertRequest{
		AuthMethods: []*structs.ACLAuthMethod{method}, WriteRequest: op.writeRequest(""),
	}, &reply)
	if err == nil && len(reply.AuthMethods) == 1 && reply.AuthMethods[0] != nil {
		out.index = reply.AuthMethods[0].ModifyIndex
	}
	return out, err
}

// applyACLBindingRule writes a binding rule through its endpoint: as an
// update of the rule of the same key when there is one, which changes only
// its description, else as a new rule. The rule of the pack is complete: an
// empty description is one that was taken out.
func (op *releaseOp) applyACLBindingRule(desired *structs.ACLBindingRule) (*applyResult, error) {
	srv := op.m.srv
	out := &applyResult{}
	rule := desired.Copy()
	rule.ID, rule.Hash, rule.CreateIndex, rule.ModifyIndex = "", nil, 0, 0
	rule.CreateTime, rule.ModifyTime = time.Time{}, time.Time{}
	existing, err := bindingRuleByKey(srv.State(), structs.ReleaseBindingRuleKey(rule))
	if err != nil {
		return out, err
	}
	if existing != nil {
		rule.ID, rule.CreateTime = existing.ID, existing.CreateTime
	}
	var reply structs.ACLBindingRulesUpsertResponse
	err = srv.RPC(structs.ACLUpsertBindingRulesRPCMethod, &structs.ACLBindingRulesUpsertRequest{
		ACLBindingRules: []*structs.ACLBindingRule{rule}, Replace: true, WriteRequest: op.writeRequest(""),
	}, &reply)
	if err == nil && len(reply.ACLBindingRules) == 1 && reply.ACLBindingRules[0] != nil {
		out.index = reply.ACLBindingRules[0].ModifyIndex
	}
	return out, err
}

// mergeAuthMethod returns the auth method the endpoint stores when desired
// is written over live: the fields desired leaves empty are those of live
// (ACLAuthMethod.Merge, as the endpoint does), and so is the client secret
// of its configuration when it has none. live may be nil.
func mergeAuthMethod(desired, live *structs.ACLAuthMethod) *structs.ACLAuthMethod {
	out := desired.Copy()
	if live == nil {
		return out
	}
	// Merge takes the configuration of live as it is when out has none:
	// give it a copy.
	out.Merge(live.Copy())
	if out.Config != nil && out.Config.OIDCClientSecret == "" && live.Config != nil {
		out.Config.OIDCClientSecret = live.Config.OIDCClientSecret
	}
	return out
}

// withAuthMethodSecret returns the auth method to write: with the client
// secret of the request (secrets, by the name of the method), else with the
// one the live method has (before), as an update without a secret keeps it.
func withAuthMethodSecret(res *structs.ReleaseResource, before *liveResource, secrets map[string]string) *structs.ReleaseResource {
	var live *structs.ACLAuthMethod
	if before.exists() {
		live = before.res.ACLAuthMethod
	}
	secret, provided := secrets[res.ACLAuthMethod.Name]
	if !provided {
		if live == nil || live.Config == nil || live.Config.OIDCClientSecret == "" {
			return res
		}
		secret = live.Config.OIDCClientSecret
	}
	out := res.Copy()
	method := out.ACLAuthMethod
	switch {
	case method.Config != nil:
	case live != nil && live.Config != nil:
		// A method without a configuration keeps the one it has.
		method.Config = live.Config.Copy()
	default:
		method.Config = &structs.ACLAuthMethodConfig{}
	}
	method.Config.OIDCClientSecret = secret
	return out
}

// takeAuthMethodSecret takes the client secret out of the auth method of a
// resource that a request carries in the method itself, so that it is never
// stored: it becomes the secret of the request for the method, unless the
// request has one for it already.
func takeAuthMethodSecret(res *structs.ReleaseResource, secrets map[string]string) {
	c := res.ACLAuthMethod.Config
	if c == nil || c.OIDCClientSecret == "" {
		return
	}
	if _, ok := secrets[res.ACLAuthMethod.Name]; !ok {
		secrets[res.ACLAuthMethod.Name] = c.OIDCClientSecret
	}
	c.OIDCClientSecret = ""
}

// authMethodSecretsByName indexes the client secrets of a request by the
// name of their auth method, and refuses one for an auth method that is not
// a resource of the request.
func authMethodSecretsByName(secrets []*structs.ReleaseAuthMethodSecret, resources []*structs.ReleaseResource) (map[string]string, error) {
	methods := map[string]bool{}
	for _, res := range resources {
		if res != nil && res.Type == structs.ReleaseResourceACLAuthMethod && res.ACLAuthMethod != nil {
			methods[res.ACLAuthMethod.Name] = true
		}
	}
	out := map[string]string{}
	for _, s := range secrets {
		if s == nil {
			continue
		}
		if s.Name == "" {
			return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "a client secret without the name of its auth method")
		}
		if !methods[s.Name] {
			return nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
				"a client secret for %q, which is not an auth method of the module", s.Name)
		}
		out[s.Name] = s.OIDCClientSecret
	}
	return out, nil
}

// resourceCheckError returns, as one line, why the endpoint of an ACL
// policy, role, auth method or binding rule, of a node pool, a network
// policy, an admin network policy, a service intention, the scheduler or the
// autopilot configuration or a CSI volume would refuse res for what it
// checks without the state; "" when it would not, and for the other types.
// An auth method and an operator configuration are checked as they would be
// stored over live, a volume as volumeCheckError checks it. A node pool is checked as NodePool.UpsertNodePools checks it,
// scheduler configuration included, which this build of the servers does
// not take.
func (op *releaseOp) resourceCheckError(res *structs.ReleaseResource, live *liveResource) string {
	var err error
	switch res.Type {
	case structs.ReleaseResourceNodePool:
		if err = res.NodePool.Validate(); err == nil {
			err = (&NodePool{srv: op.m.srv}).validateLicense(res.NodePool)
		}
	case structs.ReleaseResourceACLPolicy:
		err = res.ACLPolicy.Validate()
	case structs.ReleaseResourceACLRole:
		err = res.ACLRole.Validate()
	case structs.ReleaseResourceACLAuthMethod:
		method := res.ACLAuthMethod
		if live.exists() {
			method = mergeAuthMethod(method, live.res.ACLAuthMethod)
		}
		cfg := op.m.srv.config
		err = method.Validate(cfg.ACLTokenMinExpirationTTL, cfg.ACLTokenMaxExpirationTTL)
	case structs.ReleaseResourceACLBindingRule:
		err = res.ACLBindingRule.Validate()
	case structs.ReleaseResourceNetworkPolicy, structs.ReleaseResourceAdminNetworkPolicy,
		structs.ReleaseResourceServiceIntention:
		err = networkResourceError(res)
	case structs.ReleaseResourceSchedulerConfig, structs.ReleaseResourceAutopilotConfig:
		err = operatorConfigCheckError(res, live)
	case structs.ReleaseResourceVolume:
		err = op.volumeCheckError(res.Volume, live)
	}
	if err == nil {
		return ""
	}
	// One line for a plan: the errors of the list joined.
	var mErr *multierror.Error
	if errors.As(err, &mErr) {
		texts := make([]string, 0, len(mErr.Errors))
		for _, e := range mErr.Errors {
			texts = append(texts, e.Error())
		}
		return strings.Join(texts, "; ")
	}
	return err.Error()
}
